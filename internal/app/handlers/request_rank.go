package handlers

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// parseRank reads a rank written as a digit or as one of the older level words. Other
// values are ignored rather than rejected: some backends use a "priority" field with a
// meaning of their own, and those requests must keep working.
func parseRank(value string) (int, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "low":
		return 2, true
	case "normal":
		return 5, true
	case "high":
		return 8, true
	}
	if len(value) == 1 && value[0] >= '0' && value[0] <= '9' {
		return int(value[0] - '0'), true
	}
	return 0, false
}

// resolveRank takes the first usable rank from the body, then the headers in order,
// then the default. body is nil when it was not read.
func resolveRank(header http.Header, body []byte, cfg *config.RankRoutingConfig) int {
	if cfg.BodyField != "" && bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("{")) {
		field := gjson.GetBytes(body, gjson.Escape(cfg.BodyField))
		if field.Type == gjson.String || field.Type == gjson.Number {
			if rank, ok := parseRank(field.String()); ok {
				return rank
			}
		}
	}
	for _, name := range cfg.Headers {
		if rank, ok := parseRank(header.Get(name)); ok {
			return rank
		}
	}
	return cfg.DefaultRank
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
func (a *Application) injectRankFromBody(ctx context.Context, w http.ResponseWriter, r *http.Request, pr *proxyRequest) (context.Context, *http.Request) {
	var body []byte
	cfg := &a.Config.Proxy.RankRouting
	if (cfg.Enabled || rankCap(ctx) != nil) && cfg.BodyField != "" {
		body = a.bufferBody(r)
	}
	if capped := a.capRank(ctx, r, body); len(capped) > 0 && &capped[0] != &body[0] {
		r.Body = core.NewBufferedBody(capped, r.Body)
		r.ContentLength = int64(len(capped))
		body = capped
	}
	return a.injectRank(ctx, w, r, pr, body)
}

// injectRank puts the request's rank into the context for the balancer. The response
// header is set here, before an endpoint is chosen, so rejections and errors carry it.
func (a *Application) injectRank(ctx context.Context, w http.ResponseWriter, r *http.Request, pr *proxyRequest, body []byte) (context.Context, *http.Request) {
	cfg := &a.Config.Proxy.RankRouting
	if !cfg.Enabled {
		return ctx, r
	}
	rank := resolveRank(r.Header, body, cfg)
	if limit := rankCap(ctx); limit != nil {
		rank = min(rank, *limit)
	}
	pr.rank = &domain.RequestRank{Rank: rank, Band: rankBand(rank, cfg)}
	w.Header().Set(constants.HeaderXOllaRank, strconv.Itoa(rank))
	ctx = constants.WithRequestRank(ctx, *pr.rank)
	return ctx, r.WithContext(ctx)
}

func rankCap(ctx context.Context) *int {
	if client := domain.ClientFrom(ctx); client != nil {
		return client.MaxRank
	}
	return nil
}

// capRank lowers every rank the request claims to the client's max_rank, because
// backends read the same headers and field. Each claim is lowered on its own: a backend
// may read a different one from Olla. It returns body itself when nothing in it changed.
//
// A request that claims nothing would run at the backend's default. When that is above
// the cap, the configured headers are added. This works whether or not rank routing is on.
func (a *Application) capRank(ctx context.Context, r *http.Request, body []byte) []byte {
	limit := rankCap(ctx)
	if limit == nil {
		return body
	}
	cfg := &a.Config.Proxy.RankRouting
	for _, name := range cfg.Headers {
		capHeaderRank(r.Header, name, cfg.DefaultRank, *limit)
	}
	return capBodyRank(body, cfg.BodyField, *limit)
}

func capHeaderRank(header http.Header, name string, defaultRank, limit int) {
	values := header.Values(name)
	for i, value := range values {
		rank, ok := parseRank(value)
		if ok && rank > limit {
			values[i] = cappedRank(value, limit)
		}
	}
	// Readers take the first value, so an unusable one there also means the default.
	if _, ok := parseRank(header.Get(name)); !ok && defaultRank > limit {
		header.Set(name, rankWord(limit))
	}
}

// cappedRank keeps the claim's own form, because a backend may know only one.
func cappedRank(claim string, limit int) string {
	if len(strings.TrimSpace(claim)) == 1 {
		return strconv.Itoa(limit)
	}
	return rankWord(limit)
}

// rankWord is the highest level word within limit, or the lowest there is.
func rankWord(limit int) string {
	switch {
	case limit >= 8:
		return "high"
	case limit >= 5:
		return "normal"
	default:
		return "low"
	}
}

// capBodyRank rewrites the rank field in place and leaves every other byte alone. It
// covers repeats of the field, since parsers disagree on which one counts. Invalid JSON
// is not skipped, because some backends accept what Go does not, such as NaN.
func capBodyRank(body []byte, field string, limit int) []byte {
	if field == "" {
		return body
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return body
	}
	var out []byte
	done := 0
	root.ForEach(func(key, value gjson.Result) bool {
		if key.String() != field || (value.Type != gjson.String && value.Type != gjson.Number) {
			return true
		}
		end := value.Index + len(value.Raw)
		rank, ok := parseRank(value.String())
		if !ok || rank <= limit || value.Index <= done || end > len(body) {
			return true
		}
		replacement := cappedRank(value.String(), limit)
		if value.Type == gjson.String {
			replacement = strconv.Quote(replacement)
		}
		out = append(append(out, body[done:value.Index]...), replacement...)
		done = end
		return true
	})
	if done == 0 {
		return body
	}
	return append(out, body[done:]...)
}

func appendRankFields(fields []any, pr *proxyRequest) []any {
	if pr.rank == nil {
		return fields
	}
	return append(fields, "rank", pr.rank.Rank, "rank_band", string(pr.rank.Band))
}

func appendClientField(fields []any, pr *proxyRequest) []any {
	if pr.client == "" {
		return fields
	}
	return append(fields, "client", pr.client)
}
