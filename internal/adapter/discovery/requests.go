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
	// NoteForeignRequests takes in the requests of others that endpoint says have ended,
	// for the overview's numbers. Only rows that are new since the last look belong here.
	NoteForeignRequests(endpoint string, rows []domain.HostRequest)
}

// ReportRequests sets who wants to know about running and ended requests. Call it before
// Start.
func (p *LoadedModelsPoller) ReportRequests(sink RequestSink) {
	p.requests = sink
}

// pollRequests reads what a Saguaro says about its requests, as long as some are ours, others have
// places there that they would leave to a more important one, or its model stays for as long as
// others use it. An older one has no such list and is left alone for a while: then listed is
// false, the statistics know less, and nobody goes ahead of the others.
func (p *LoadedModelsPoller) pollRequests(ctx context.Context, endpoint *domain.Endpoint) (listed bool) {
	others := endpoint.Availability.Others() > 0 && endpoint.Availability.RanksRunning()
	if !others {
		endpoint.Availability.SetOtherRanks(nil)
	}
	watched := p.sink.WatchesOthers(endpoint.URLString)
	if p.requests == nil || !others && !watched && !p.requests.ExpectsNews(endpoint.Name) {
		return false
	}
	asOf := time.Now()
	key := endpoint.URLString
	if until, ok := p.noRequests.Load(key); ok {
		if again, isTime := until.(time.Time); isTime && time.Now().Before(again) {
			return false
		}
	}
	url := strings.TrimSuffix(util.ResolveURLPath(key, "/"), "/") + requestsPath
	_, asked := p.requestRevs.Load(key)
	if rev, ok := p.requestRevs.Load(key); ok {
		if after, isRev := rev.(int64); isRev {
			url += "?after=" + strconv.FormatInt(after, 10)
		}
	}
	got, err := p.getURL(ctx, endpoint, url)
	if err != nil || got.status >= http.StatusInternalServerError {
		return false // the next poll asks again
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
		return false
	}
	p.noRequests.Delete(key)
	if answer.Rev.value != nil {
		p.requestRevs.Store(key, *answer.Rev.value)
	} else {
		p.requestRevs.Delete(key)
	}
	if watched {
		p.noteRows(key, &answer.HostRequests, asked)
	}
	if others {
		// Ours are looked up after the answer, so that none that began in between is missing.
		own := p.requests.OwnRequests(endpoint.Name)
		endpoint.Availability.SetOtherRanks(domain.OthersIn(answer.Live, func(id string) bool { _, ok := own[id]; return ok }, asOf))
	}
	if asked {
		// Only the rows that are new since the last look, so that each is counted once; the
		// ones of ours carry the mark of this process and are counted where they end.
		p.requests.NoteForeignRequests(endpoint.Name, answer.Ended)
	}
	for _, lowered := range p.requests.NoteHostRequests(endpoint.Name, answer.HostRequests) {
		p.logger.Warn("The endpoint gives requests a lower rank than they ask for, so they go ahead of fewer others there. Set \"max_priority\": 9 for the key in its settings",
			"endpoint", endpoint.Name, "client", lowered.Client, "sent_rank", lowered.Sent, "used_rank", lowered.Used)
	}
	return true
}

// noteRows says which model others use, or have used since the last time, which is now as far as
// that matters. Without an earlier time nobody knows how old those are that have ended.
func (p *LoadedModelsPoller) noteRows(url string, rows *domain.HostRequests, asked bool) {
	note := func(rows []domain.HostRequest) {
		for i := range rows {
			if row := &rows[i]; row.Model != "" && !domain.IsOwnAttempt(row.ID) {
				p.sink.NoteOthers(url, row.Model, time.Now())
			}
		}
	}
	note(rows.Live)
	if asked {
		note(rows.Ended)
	}
}
