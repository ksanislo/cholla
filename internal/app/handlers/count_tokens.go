package handlers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/adapter/factory"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/util"
)

const (
	countPath = "/v1/messages/count_tokens"

	// countTimeout is short, because an estimate is there at once.
	countTimeout = 3 * time.Second

	// countRetry is how long a host that cannot count is not asked again.
	countRetry = 10 * time.Minute

	// countPause is the same for one that did not answer. Clients count before every turn, and
	// each count would wait for it again.
	countPause = time.Minute

	maxCountReply = 4 << 10
)

// tokenCounts asks hosts that have a model loaded how many tokens a request is.
type tokenCounts struct {
	client *http.Client
	// without holds until when each endpoint is not asked, by URL.
	without sync.Map
	once    sync.Once
}

func (c *tokenCounts) httpClient() *http.Client {
	c.once.Do(func() {
		c.client = factory.NewBackendHTTPClient(factory.BackendClientOptions{
			Timeout: countTimeout, MaxIdleConns: 8, MaxIdleConnsPerHost: 2, IdleConnTimeout: time.Minute,
		})
	})
	return c.client
}

func (c *tokenCounts) unable(endpoint *domain.Endpoint) bool {
	until, _ := c.without.Load(endpoint.URLString)
	again, ok := until.(time.Time)
	return ok && time.Now().Before(again)
}

// noAnswer notes that endpoint did not answer the count of r. It says nothing about the
// endpoint when the client has left.
func (c *tokenCounts) noAnswer(r *http.Request, endpoint *domain.Endpoint) {
	if r.Context().Err() == nil {
		c.without.Store(endpoint.URLString, time.Now().Add(countPause))
	}
}

// writeHostCount answers with a host's own count, or returns false if none can say.
func (a *Application) writeHostCount(w http.ResponseWriter, r *http.Request) bool {
	count, counted := a.countOnHost(r)
	if !counted {
		return false
	}
	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	if err := json.NewEncoder(w).Encode(map[string]int64{"input_tokens": count}); err != nil {
		a.logger.Error("Failed to write token count response", "error", err)
	}
	return true
}

// countOnHost returns the count of a host that has the request's model loaded. ok is false
// if none can say, and then an estimate has to do.
func (a *Application) countOnHost(r *http.Request) (count int64, ok bool) {
	if a.repository == nil || a.modelRegistry == nil {
		return 0, false
	}
	endpoints, err := a.repository.GetRoutable(r.Context())
	if err != nil {
		return 0, false
	}
	endpoints = slices.DeleteFunc(slices.Clone(usableEndpoints(r.Context(), endpoints)), func(e *domain.Endpoint) bool {
		return !e.IsSaguaro() || a.counts.unable(e)
	})
	if len(endpoints) == 0 {
		return 0, false
	}
	body := a.bufferBody(r)
	name := gjson.GetBytes(body, "model").String()
	if name == "" || !util.ValidJSON(body) {
		return 0, false
	}
	slices.SortStableFunc(endpoints, func(x, y *domain.Endpoint) int { return cmp.Compare(y.Priority, x.Priority) })
	models := a.modelsFor(r.Context(), name)
	candidates := registry.ModelCandidates(r.Context(), models, a.modelRegistry, a.logger)
	for _, model := range models {
		for _, endpoint := range endpoints {
			if slices.Contains(candidates[endpoint.URLString], model) && endpoint.Availability.IsLoaded(model) {
				// One question is enough: a client counts before every turn.
				return a.askCount(r, endpoint, core.WithoutRank(core.WithModel(body, model)))
			}
		}
	}
	return 0, false
}

// modelsFor lists the models that may answer for name, the most suitable first.
func (a *Application) modelsFor(ctx context.Context, name string) []string {
	named := a.naming(ctx)
	if task := named.wildcardTask(ctx, name); task != "" && !a.knowsName(ctx, named, name) {
		name = task
	}
	if _, isClass := config.CutQualityClass(name); isClass {
		return nil
	}
	if rule := named.levelRuleFor(ctx, name); rule != nil {
		return rule.Models
	}
	if rule := named.betterRuleFor(ctx, name); rule != nil && a.knowsName(ctx, named, name) {
		return rule.Models
	}
	return named.modelsNamed(name)
}

func (a *Application) askCount(r *http.Request, endpoint *domain.Endpoint, body []byte) (count int64, ok bool) {
	ctx, cancel := context.WithTimeout(r.Context(), countTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, util.ResolveURLPath(endpoint.URLString, countPath), bytes.NewReader(body))
	if err != nil {
		return 0, false
	}
	core.CopyHeaders(req, r, endpoint)
	if core.StillAllowed(ctx, endpoint) != nil {
		return 0, false
	}
	req.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
	// The answer is read here, so its encoding is left to the transport.
	req.Header.Del("Accept-Encoding")
	resp, err := a.counts.httpClient().Do(req)
	if err != nil {
		a.counts.noAnswer(r, endpoint)
		return 0, false
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxCountReply))
	if err != nil {
		a.counts.noAnswer(r, endpoint)
		return 0, false
	}
	if resp.StatusCode == http.StatusNotFound && gjson.GetBytes(reply, "error.code").String() != "model_not_found" {
		a.counts.without.Store(endpoint.URLString, time.Now().Add(countRetry))
		return 0, false
	}
	var counted struct {
		InputTokens *int64 `json:"input_tokens"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(reply, &counted) != nil || counted.InputTokens == nil || *counted.InputTokens < 0 {
		return 0, false
	}
	return *counted.InputTokens, true
}
