package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

// What the level words "low" and "normal" stand for, as in Saguaro.
const (
	lowRank    = 1
	normalRank = 5
)

// parseRank reads a rank written as a digit or as one of the older level words. Other
// values are ignored rather than rejected: some backends use a "priority" field with a
// meaning of their own, and those requests must keep working.
func parseRank(value string) (int, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "low":
		return lowRank, true
	case "normal":
		return normalRank, true
	case "high":
		return domain.HighRank, true
	}
	if len(value) == 1 && value[0] >= '0' && value[0] <= '9' {
		return int(value[0] - '0'), true
	}
	return 0, false
}

// parseRankNumber reads a rank from where only whole numbers are meant.
func parseRankNumber(value string) (int, bool) {
	if value = strings.TrimSpace(value); len(value) == 1 {
		return parseRank(value)
	}
	return 0, false
}

// bodyValue returns a top-level field's text, or "" when there is no usable one.
func bodyValue(body []byte, name string) string {
	if name == "" || !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) {
		return ""
	}
	if field := gjson.GetBytes(body, gjson.Escape(name)); field.Type == gjson.String || field.Type == gjson.Number {
		return field.String()
	}
	return ""
}

// resolveRank takes the first usable rank: the rank field and header, then the body
// field, then the headers in order, then the default, for which claimed is false. body is
// nil when it was not read.
func resolveRank(header http.Header, body []byte, cfg *config.RankRoutingConfig) (rank int, claimed bool) {
	if rank, ok := parseRankNumber(bodyValue(body, cfg.RankField)); ok {
		return rank, true
	}
	if cfg.RankHeader != "" {
		if rank, ok := parseRankNumber(header.Get(cfg.RankHeader)); ok {
			return rank, true
		}
	}
	if rank, ok := parseRank(bodyValue(body, cfg.BodyField)); ok {
		return rank, true
	}
	for _, name := range cfg.Headers {
		if rank, ok := parseRank(header.Get(name)); ok {
			return rank, true
		}
	}
	return cfg.DefaultRank, false
}

func rankBand(rank int, cfg *config.RankRoutingConfig) domain.RankBand {
	switch {
	case rank <= cfg.LowMax:
		return domain.RankBandLow
	case rank <= cfg.NormalMax:
		return domain.RankBandNormal
	default:
		return domain.RankBandHigh
	}
}

// injectRankFromBody is injectRank for routes that have not read the body yet. It must
// run after the sticky key is injected: that step may wrap the body again, which would
// hide this buffer from the retry handler and cost a second copy.
//
// ok is false when the request was refused, and answered, because its client's cap cannot
// be applied to it.
func (a *Application) injectRankFromBody(ctx context.Context, w http.ResponseWriter, r *http.Request, pr *proxyRequest) (_ context.Context, _ *http.Request, ok bool) {
	var body []byte
	cfg := a.config(ctx).RankSources()
	reads := a.passesRank(ctx) && (cfg.BodyField != "" || cfg.RankField != "")
	if reads || (rankCap(ctx) != nil && len(a.config(ctx).RankFields()) > 0) {
		body = a.bufferBody(r)
	}
	capped, err := a.capRank(ctx, r, body)
	if err != nil {
		status := unreadableRankStatus(err)
		a.logRequestRejected(pr, status, err.Error())
		security.MarkUnserved(w, r)
		writeAPIError(w, pr.targetPath, status, "", err.Error())
		return ctx, r, false
	}
	if len(capped) > 0 && &capped[0] != &body[0] {
		r.Body = core.NewBufferedBody(capped, r.Body)
		r.ContentLength = int64(len(capped))
		body = capped
	}
	ctx, r = a.injectRank(ctx, w, r, pr, body)
	return ctx, r, true
}

// passesRank reports whether anything after this step looks at a request's rank.
func (a *Application) passesRank(ctx context.Context) bool {
	cfg := a.config(ctx)
	return cfg.UsesRank() || cfg.SendsRank() || cfg.FixesRank()
}

// injectRank puts the request's rank into the context for the balancer. The response
// header is set here, before an endpoint is chosen, so rejections and errors carry it.
func (a *Application) injectRank(ctx context.Context, w http.ResponseWriter, r *http.Request, pr *proxyRequest, body []byte) (context.Context, *http.Request) {
	cfg := a.config(ctx).RankSources()
	if !a.passesRank(ctx) {
		return ctx, r
	}
	var rank domain.RequestRank
	rank.Rank, rank.Claimed = resolveRank(r.Header, body, &cfg)
	if task := a.taskOf(r, pr); task != nil && task.Rank != nil {
		rank = domain.RequestRank{Rank: *task.Rank, Claimed: true, ByTask: true}
	}
	if limit := rankCap(ctx); limit != nil && rank.Rank > *limit {
		rank.Rank, rank.Claimed = *limit, true
	}
	rank.Headers, rank.Fields = rankNames(&cfg)
	if !a.config(ctx).UsesRank() {
		// Nothing here depends on it, but the endpoint is told.
		ctx = constants.WithRequestRank(ctx, rank)
		return ctx, r.WithContext(ctx)
	}
	pr.rank = &rank
	if cfg.Enabled {
		// Only the band changes how endpoints are chosen.
		pr.rank.Band = rankBand(rank.Rank, &cfg)
		w.Header().Set(constants.HeaderXOllaRank, strconv.Itoa(rank.Rank))
	}
	ctx = constants.WithRequestRank(ctx, *pr.rank)
	return ctx, r.WithContext(ctx)
}

// rankNames are the headers and body fields that cfg reads a rank from.
func rankNames(cfg *config.RankRoutingConfig) (headers, fields []string) {
	unset := func(name string) bool { return name == "" }
	headers = slices.DeleteFunc(append([]string{cfg.RankHeader}, cfg.Headers...), unset)
	return headers, slices.DeleteFunc([]string{cfg.RankField, cfg.BodyField}, unset)
}

func rankCap(ctx context.Context) *int {
	if client := domain.ClientFrom(ctx); client != nil {
		return client.MaxRank
	}
	return nil
}

var (
	errRankBodyEncoded = errors.New("this API key's request body must not be compressed")
	errRankBodyNotJSON = errors.New("this API key's request body must be a JSON object")
)

func unreadableRankStatus(err error) int {
	if errors.Is(err, errRankBodyEncoded) {
		return http.StatusUnsupportedMediaType
	}
	return http.StatusBadRequest
}

// capRank lowers every rank the request claims to the client's max_rank, because
// backends read the same headers and field. Each claim is lowered on its own: a backend
// may read a different one from Olla. It returns body itself when nothing in it changed.
//
// A request that claims nothing would run at the backend's default. When that is above
// the cap, the cap is added to it. This works whether or not rank routing is on.
//
// Every name is held to the same cap, since a host may know only one of them. Those that the
// config does not mention are only lowered, never added.
//
// A body that cannot be checked is an error, whatever its Content-Type says, because
// backends commonly parse JSON without looking at that.
func (a *Application) capRank(ctx context.Context, r *http.Request, body []byte) ([]byte, error) {
	limit := rankCap(ctx)
	if limit == nil {
		return body, nil
	}
	cfg := a.config(ctx).RankSources()
	if cfg.RankHeader != "" {
		dropHeaderVariants(r.Header, cfg.RankHeader)
		rank, claimed := resolveRank(r.Header, body, &cfg)
		// A request that says nothing has the host's own default, which the usual cap is not for.
		if claimed || r.Header.Get(cfg.RankHeader) != "" || !domain.ClientFrom(ctx).UsualMaxRank {
			r.Header.Set(cfg.RankHeader, strconv.Itoa(min(rank, *limit)))
		}
	}
	for _, name := range cfg.Headers {
		capHeaderRank(r.Header, name, cfg.DefaultRank, *limit)
	}
	for _, name := range constants.RankHeaders {
		capHeaderRank(r.Header, name, 0, *limit)
	}
	fields := a.config(ctx).RankFields()
	if len(fields) == 0 || len(body) == 0 {
		return body, nil
	}
	if err := checkable(r.Header, body); err != nil {
		if domain.ClientFrom(ctx).UsualMaxRank {
			return body, nil // such as an upload, which nobody has meant to forbid
		}
		return nil, err
	}
	claimed := false
	for _, field := range fields {
		var found bool
		body, found = capBodyRank(body, field, *limit)
		claimed = claimed || (found && field == cfg.BodyField)
	}
	if cfg.BodyField != "" && !claimed && cfg.DefaultRank > *limit && len(cfg.Headers) == 0 {
		body = addBodyRank(body, cfg.BodyField, *limit)
	}
	return body, nil
}

// checkable reports why the ranks in body cannot be found with certainty, if that is so.
func checkable(header http.Header, body []byte) error {
	if util.BodyEncoding(header) != "" {
		return errRankBodyEncoded
	}
	// Strictly JSON, so that every parser finds the same fields in it.
	if !bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) || !utf8.Valid(body) || !util.ValidJSON(body) {
		return errRankBodyNotJSON
	}
	return nil
}

// dropHeaderVariants removes X_Name, which CGI-style servers read as X-Name.
func dropHeaderVariants(header http.Header, name string) {
	for other := range header {
		if strings.Contains(other, "_") && strings.EqualFold(strings.ReplaceAll(other, "_", "-"), name) {
			delete(header, other)
		}
	}
}

func capHeaderRank(header http.Header, name string, defaultRank, limit int) {
	dropHeaderVariants(header, name)
	values := header.Values(name)
	for i, value := range values {
		if strings.TrimSpace(value) != "" && aboveCap(value, limit) {
			values[i] = cappedRank(value, limit)
		}
	}
	// Readers take the first value, so an unusable one there also means the default.
	if _, ok := parseRank(header.Get(name)); !ok && defaultRank > limit {
		header.Set(name, rankWord(limit))
	}
}

// aboveCap reports whether a claim could be read as more than limit. That includes any
// value Olla does not know: a backend may read "9.0" or "+9" as 9.
func aboveCap(claim string, limit int) bool {
	rank, ok := parseRank(claim)
	return !ok || rank > limit
}

// cappedRank keeps the claim's own form, because a backend may know only one.
func cappedRank(claim string, limit int) string {
	if strings.ContainsAny(claim, "0123456789") {
		return strconv.Itoa(limit)
	}
	return rankWord(limit)
}

// rankWord is the highest level word within limit, or the lowest there is.
func rankWord(limit int) string {
	switch {
	case limit >= domain.HighRank:
		return "high"
	case limit >= normalRank:
		return "normal"
	default:
		return "low"
	}
}

// capBodyRank rewrites the rank field in place and leaves every other byte alone. It
// covers repeats of the field and other capitalisations, since parsers disagree on which
// one counts. claimed is false when there is no such field with a value. body must be a
// valid JSON object.
func capBodyRank(body []byte, field string, limit int) (capped []byte, claimed bool) {
	var out []byte
	done := 0
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		if !strings.EqualFold(key.String(), field) || value.Type == gjson.Null {
			return true
		}
		// Only the exact name is one every backend reads.
		claimed = claimed || key.String() == field

		var replacement string
		switch value.Type {
		case gjson.String:
			if !aboveCap(value.Str, limit) {
				return true
			}
			replacement = strconv.Quote(cappedRank(value.Str, limit))
		case gjson.Number:
			if !aboveCap(value.String(), limit) {
				return true
			}
			replacement = strconv.Itoa(limit)
		default:
			replacement = strconv.Itoa(limit)
		}
		out = append(append(out, body[done:value.Index]...), replacement...)
		done = value.Index + len(value.Raw)
		return true
	})
	if done == 0 {
		return body, claimed
	}
	return append(out, body[done:]...), claimed
}

// addBodyRank puts the field first in a JSON object.
func addBodyRank(body []byte, field string, limit int) []byte {
	start := bytes.IndexByte(body, '{') + 1
	rest := body[start:]
	name, err := json.Marshal(field)
	if err != nil {
		return body
	}
	out := make([]byte, 0, len(body)+len(name)+3)
	out = append(append(out, body[:start]...), name...)
	out = append(out, ':')
	out = strconv.AppendInt(out, int64(limit), 10)
	if !bytes.HasPrefix(bytes.TrimLeft(rest, " \t\r\n"), []byte("}")) {
		out = append(out, ',')
	}
	return append(out, rest...)
}

func appendRankFields(fields []any, pr *proxyRequest) []any {
	if pr.rank == nil {
		return fields
	}
	fields = append(fields, "rank", pr.rank.Rank)
	if pr.rank.Band != "" {
		fields = append(fields, "rank_band", string(pr.rank.Band))
	}
	return fields
}

func appendClientField(fields []any, pr *proxyRequest) []any {
	if pr.client == "" {
		return fields
	}
	return append(fields, "client", pr.client)
}
