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
	// NoteHostRequests returns our requests that turned out to have a lower rank there.
	NoteHostRequests(endpoint string, report domain.HostRequests) []domain.LoweredRank
	// OwnRequests returns the IDs under which endpoint may list requests of ours.
	OwnRequests(endpoint string) map[string]struct{}
}

// ReportRequests sets who wants to know about running and ended requests. Call it before
// Start.
func (p *LoadedModelsPoller) ReportRequests(sink RequestSink) {
	p.requests = sink
}

// pollRequests reads what a Saguaro says about its requests, as long as some are ours, or
// others have places there that they would leave to a more important one. An older one has no
// such list and is left alone for a while. Without the list the statistics know less, and
// nobody goes ahead of the others.
func (p *LoadedModelsPoller) pollRequests(ctx context.Context, endpoint *domain.Endpoint) {
	others := endpoint.Availability.Others() > 0 && endpoint.Availability.RanksRunning()
	if !others {
		endpoint.Availability.SetOtherRanks(nil)
	}
	if p.requests == nil || !others && !p.requests.ExpectsNews(endpoint.Name) {
		return
	}
	asOf := time.Now()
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
	if others {
		// Ours are looked up after the answer, so that none that began in between is missing.
		own := p.requests.OwnRequests(endpoint.Name)
		endpoint.Availability.SetOtherRanks(domain.OthersIn(answer.Live, func(id string) bool { _, ok := own[id]; return ok }, asOf))
	}
	for _, lowered := range p.requests.NoteHostRequests(endpoint.Name, answer.HostRequests) {
		p.logger.Warn("Host gives requests a lower rank than they ask for, so they go ahead of fewer others there. Set \"max_priority\": 9 for the key in the host's settings",
			"endpoint", endpoint.Name, "client", lowered.Client, "sent_rank", lowered.Sent, "used_rank", lowered.Used)
	}
}
