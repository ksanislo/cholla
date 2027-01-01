package constants

import (
	"context"
	"slices"
	"strings"

	"github.com/thushan/olla/internal/core/domain"
)

// RankHeaders and RankFields are all the names under which a Saguaro or another Olla may be
// told how important a request is, whatever the config reads itself.
var (
	RankHeaders = []string{HeaderXSaguaroRank, HeaderXSaguaroPriority, HeaderXPriorityRank}
	RankFields  = []string{"rank", "priority"}
)

// SameHeader reports whether two names are one header to a server that reads X_Name as
// X-Name, as CGI-style ones do.
func SameHeader(x, y string) bool {
	return strings.EqualFold(strings.ReplaceAll(x, "_", "-"), strings.ReplaceAll(y, "_", "-"))
}

// defaultHostRank is what a Saguaro assumes when it is told no rank, or one that it cannot read.
const defaultHostRank = 5

// FixedRank returns the rank that the config gives endpoint in a header of its own, if it does.
// That one counts there, whatever a request says.
func FixedRank(ctx context.Context, endpoint *domain.Endpoint) (rank int, fixed bool) {
	if len(endpoint.Headers) == 0 {
		return 0, false
	}
	request, _ := GetRequestRank(ctx)
	for _, name := range slices.Concat(RankHeaders, request.Headers) {
		for own, value := range endpoint.Headers {
			if !SameHeader(own, name) {
				continue
			}
			value = strings.ToLower(strings.TrimSpace(value))
			if named, ok := map[string]int{"low": 0, "normal": defaultHostRank, "high": domain.HighRank}[value]; ok {
				return named, true
			}
			if len(value) == 1 && value[0] >= '0' && value[0] <= '9' {
				return int(value[0] - '0'), true
			}
			return defaultHostRank, true
		}
	}
	return 0, false
}

// ToldRank returns the rank that endpoint is told with the request, if any.
func ToldRank(ctx context.Context, endpoint *domain.Endpoint) (rank int, told bool) {
	if fixed, ok := FixedRank(ctx, endpoint); ok {
		return fixed, true
	}
	request, _ := GetRequestRank(ctx)
	return request.Sent(), request.Claimed
}
