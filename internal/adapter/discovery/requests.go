package discovery

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

const requestsPath = "/requests"

// RequestSink receives what hosts say about the requests that they were sent.
type RequestSink interface {
	// ExpectsNews reports whether there is a request of ours that endpoint may know more of.
	ExpectsNews(endpoint string) bool
	NoteHostRequests(endpoint string, report domain.HostRequests)
}

// ReportRequests sets who wants to know about running and ended requests. Call it before
// Start.
func (p *LoadedModelsPoller) ReportRequests(sink RequestSink) {
	p.requests = sink
}

// pollRequests reads what a Saguaro says about its requests, as long as some are ours. An
// older one has no such list and is left alone for a while. Whatever goes wrong here, only
// the statistics know less.
func (p *LoadedModelsPoller) pollRequests(ctx context.Context, endpoint *domain.Endpoint) {
	if p.requests == nil || !p.requests.ExpectsNews(endpoint.Name) {
		return
	}
	key := endpoint.URLString
	if until, ok := p.noRequests.Load(key); ok {
		if again, isTime := until.(time.Time); isTime && time.Now().Before(again) {
			return
		}
	}
	url := strings.TrimSuffix(util.ResolveURLPath(key, "/"), "/") + requestsPath
	if rev, ok := p.requestRevs.Load(key); ok {
		if after, isRev := rev.(int64); isRev {
			url += "?after=" + strconv.FormatInt(after, 10)
		}
	}
	got, err := p.getURL(ctx, endpoint, url)
	if err != nil || got.status >= http.StatusInternalServerError {
		return // the next poll asks again
	}
	var answer struct {
		domain.HostRequests
		Rev optional[int64] `json:"rev"`
	}
	if got.status == http.StatusOK {
		err = json.Unmarshal(got.body, &answer)
	}
	if got.status != http.StatusOK || err != nil {
		p.logger.Debug("Endpoint has no usable list of requests", "endpoint", endpoint.Name, "status", got.status, "error", err)
		p.noRequests.Store(key, time.Now().Add(capacityRetry))
		return
	}
	p.noRequests.Delete(key)
	if answer.Rev.value != nil {
		p.requestRevs.Store(key, *answer.Rev.value)
	} else {
		p.requestRevs.Delete(key)
	}
	p.requests.NoteHostRequests(endpoint.Name, answer.HostRequests)
}
