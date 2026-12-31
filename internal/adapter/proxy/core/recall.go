package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/thushan/olla/internal/adapter/factory"
	"github.com/thushan/olla/internal/core/domain"
)

const (
	// recallLongest is how long a peer may take to say whether it gives a request back. A place
	// here stays empty meanwhile.
	recallLongest = 2 * time.Second

	maxRecallAnswer = 4 << 10
)

func newRecallClient() *http.Client {
	return factory.NewBackendHTTPClient(factory.BackendClientOptions{
		Timeout:             recallLongest,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	})
}

// answerRecalls asks the peer for the request back whenever place says so, until ctx ends. That
// only ends the wait there. Whether the request was started is known from its own answer, which
// ExecuteWithRetry waits for as ever.
func (h *RetryHandler) answerRecalls(ctx context.Context, r *http.Request, place *domain.Place) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-place.Recall:
		}
		place.Recalling()
		outcome := h.recall(ctx, r, place)
		if ctx.Err() != nil {
			return
		}
		h.logger.Debug("Asked a peer for a waiting request back, there is a place here",
			"endpoint", place.Endpoint.Name, "given_back", outcome == domain.RecallGivenBack, "failed", outcome == domain.RecallFailed)
		place.Recalled(outcome)
	}
}

func (h *RetryHandler) recall(ctx context.Context, r *http.Request, place *domain.Place) domain.RecallOutcome {
	address, err := url.Parse(place.Endpoint.LoadedModelsURLString) // where it said that it can do this
	if err != nil || place.Line == nil {
		return domain.RecallFailed
	}
	query := address.Query()
	query.Set(domain.FleetRecall, place.Line.ID)
	address.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address.String(), http.NoBody)
	if err != nil {
		return domain.RecallFailed
	}
	// With the key of the request's own client, or it would be another's there. If it has been
	// replaced since, the new one: the peer goes by whose it is.
	setOwnHeaders(ctx, req.Header, place.Endpoint)
	SetEndpointAuth(ctx, req.Header, r.Header, place.Endpoint)
	if StillAllowed(ctx, place.Endpoint) != nil {
		return domain.RecallFailed
	}
	resp, err := h.recalls.Do(req)
	if err != nil {
		return domain.RecallFailed
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return domain.RecallRefused
	}
	var said domain.FleetRecalled
	if err = json.NewDecoder(io.LimitReader(resp.Body, maxRecallAnswer)).Decode(&said); err != nil ||
		resp.StatusCode != http.StatusOK || said.GivenBack == nil {
		return domain.RecallFailed
	}
	if *said.GivenBack {
		return domain.RecallGivenBack
	}
	return domain.RecallNotWaiting
}
