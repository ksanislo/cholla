package handlers

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"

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
	if cfg := &a.Config.Proxy.RankRouting; cfg.Enabled && cfg.BodyField != "" {
		body = a.bufferBody(r)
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
	pr.rank = &domain.RequestRank{Rank: rank, Band: rankBand(rank, cfg)}
	w.Header().Set(constants.HeaderXOllaRank, strconv.Itoa(rank))
	ctx = constants.WithRequestRank(ctx, *pr.rank)
	return ctx, r.WithContext(ctx)
}

func appendRankFields(fields []any, pr *proxyRequest) []any {
	if pr.rank == nil {
		return fields
	}
	return append(fields, "rank", pr.rank.Rank, "rank_band", string(pr.rank.Band))
}
