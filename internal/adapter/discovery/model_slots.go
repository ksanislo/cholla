package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// runningModel is one entry of llama-swap's GET /running.
type runningModel struct {
	Model string `json:"model"`
	State string `json:"state"`
	// Proxy is where llama-swap sends the model's requests. The port changes with every load.
	Proxy string `json:"proxy"`
}

// slotReport is what a backend's slots say: how many are busy, how many there are, and the
// context each one has.
type slotReport struct {
	idleSince time.Time          // zero if not known
	use       *domain.ContextUse // nil if not known
	paused    string             // why it takes no requests, if it does not
	coming    string             // the model being loaded while paused
	traits    domain.ModelTraits
	context   int64
	busy      int64
	total     int64 // that are to be used
	all       int64 // that exist
	queued    int64
	waiting   int64 // begun or not, but in no slot
	// counted is set when busy is an answer rather than a default.
	counted bool
	// unproven is set when context is only the most that may be asked for.
	unproven bool
}

func parseSlots(body []byte) (slotReport, error) {
	var slots []struct {
		Context    int64 `json:"n_ctx"`
		Processing bool  `json:"is_processing"`
	}
	if err := json.Unmarshal(body, &slots); err != nil {
		return slotReport{}, fmt.Errorf("invalid slots: %w", err)
	}
	if slots == nil {
		return slotReport{}, errors.New("no slots listed")
	}
	report := slotReport{total: int64(len(slots)), all: int64(len(slots)), counted: true}
	for _, slot := range slots {
		if slot.Processing {
			report.busy++
		}
		// A request may land in any slot, so the smallest one counts.
		if slot.Context > 0 && (report.context == 0 || slot.Context < report.context) {
			report.context = slot.Context
		}
	}
	return report, nil
}

// newModelSlotsClient makes the client for addresses that a backend gave. It follows no
// redirect and uses no proxy, so it goes to the address that was checked and nowhere else.
func newModelSlotsClient() *http.Client {
	return &http.Client{
		Timeout:       loadedModelsTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: loadedModelsTimeout}).DialContext,
			MaxIdleConnsPerHost: 1,
			IdleConnTimeout:     DefaultIdleConnTimeout,
		},
	}
}

// modelServerURL checks the address of a model behind llama-swap. The
// address comes from the backend, so it is only believed when it stays on the backend's own
// machine. Loopback is that machine only if llama-swap runs on this one.
func modelServerURL(endpoint *domain.Endpoint, proxy string, isLocal func(host string) bool) (string, error) {
	u, err := url.Parse(proxy)
	if err != nil {
		return "", errors.New("model address could not be parsed")
	}
	if u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("model address must be a plain http URL")
	}
	host, own := u.Hostname(), endpoint.URL.Hostname()
	switch {
	case isLoopback(host):
		if !isLoopback(own) && !isLocal(own) {
			return "", errors.New("model address is on loopback of another machine, model_slots needs llama-swap on this one")
		}
	case !strings.EqualFold(host, own):
		return "", errors.New("model address is on a different host")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

// isThisMachine reports whether host is an address of one of this machine's interfaces. A
// name does not count: what it stands for may change.
func isThisMachine(host string) bool {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if prefix, parseErr := netip.ParsePrefix(a.String()); parseErr == nil && prefix.Addr() == addr.Unmap() {
			return true
		}
	}
	return false
}

// pollModelSlots asks each ready model behind a llama-swap for its slots. It never goes
// through llama-swap itself, where such a request would load a model that has just gone.
// state gets the requests that did not come from here, and the context sizes. A model whose
// slots cannot be read counts for nothing.
func (p *LoadedModelsPoller) pollModelSlots(ctx context.Context, endpoint *domain.Endpoint, running []runningModel, asOf time.Time, state *domain.BackendState) {
	ctx, cancel := context.WithTimeout(ctx, loadedModelsTimeout)
	defer cancel()

	own := p.ownRequests(endpoint.URLString)
	reports := make([]slotReport, len(running))
	errs := make([]error, len(running))
	var wg sync.WaitGroup
	for i, model := range running {
		if model.State != stateReady {
			continue
		}
		wg.Go(func() { reports[i], errs[i] = p.fetchModelSlots(ctx, endpoint, model) })
	}
	wg.Wait()

	var busy int64
	var used []string
	state.Contexts, state.Slots = make(map[string]int64, len(running)), make(map[string]int64, len(running))
	if len(reports) == 1 {
		// With several models it is not known which one a pause or the memory belongs to.
		state.ContextUse = reports[0].use
		if reports[0].paused != capacityFailed {
			// A failed one is replaced by the next request for another model.
			state.Paused, state.Coming = reports[0].paused, reports[0].coming
		}
	}
	for i := range reports {
		report := &reports[i]
		if report.total > 0 {
			state.Slots[strings.ToLower(running[i].Model)] = report.total
		}
		state.ContextsUnproven = state.ContextsUnproven || report.unproven
		if report.context > 0 {
			state.Contexts[strings.ToLower(running[i].Model)] = report.context
		}
		if report.busy > 0 {
			busy += report.busy + report.waiting
			used = append(used, running[i].Model)
		}
	}
	p.logModelSlots(endpoint, errors.Join(errs...))
	own = max(own, p.ownRequests(endpoint.URLString))
	state.Others = max(0, busy-own)
	// One that is starting has requests waiting for it that no slot shows.
	state.OthersKnown = errors.Join(errs...) == nil &&
		!slices.ContainsFunc(running, func(m runningModel) bool { return m.State != stateReady })
	if busy > 0 {
		endpoint.Availability.NoteActive(asOf)
	}
	if state.Others > 0 {
		// Somebody who does not go through this Olla is working with one of these, and will
		// want it again after a pause. Which one is not known when there are several.
		p.sink.NoteUse(endpoint.URLString, used)
	}
}

// logModelSlots logs a failure when it starts, not at every poll.
func (p *LoadedModelsPoller) logModelSlots(endpoint *domain.Endpoint, err error) {
	var now string
	if err != nil {
		now = err.Error()
	}
	if before, _ := p.slotFailures.Swap(endpoint.URLString, now); before != now && err != nil {
		if was, _ := before.(string); was != "" {
			return // still failing, with another text
		}
		p.logger.Warn("Cannot read the slots of a model, not counting requests from elsewhere",
			"endpoint", endpoint.Name, "error", err)
	}
}

// fetchModelSlots asks a model's own server, for its capacity if it has that.
func (p *LoadedModelsPoller) fetchModelSlots(ctx context.Context, endpoint *domain.Endpoint, model runningModel) (slotReport, error) {
	address, err := modelServerURL(endpoint, model.Proxy, isThisMachine)
	if err != nil {
		return slotReport{}, err
	}
	asOf := time.Now()
	// By the model's name, because its port changes with every load.
	capacity, err := p.readCapacity(endpoint.URLString+" "+model.Model, func() (*pollReply, error) {
		return p.getFromModel(ctx, address+capacityPath)
	})
	if err != nil {
		return slotReport{}, err
	}
	if capacity != nil {
		return capacity.report(asOf), nil
	}
	reply, err := p.getFromModel(ctx, address+"/slots")
	if err != nil {
		return slotReport{}, err
	}
	if reply.status != http.StatusOK {
		return slotReport{}, fmt.Errorf("slots answered %d", reply.status)
	}
	return parseSlots(reply.body)
}

func (p *LoadedModelsPoller) getFromModel(ctx context.Context, address string) (*pollReply, error) {
	// Without the endpoint's credential: it is meant for llama-swap, not for this address.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := p.slotsClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLoadedModelsBody))
	if err != nil {
		return nil, err
	}
	return &pollReply{header: resp.Header, body: body, status: resp.StatusCode}, nil
}

func validateModelSlots(cfg *config.EndpointConfig) error {
	switch {
	case !cfg.ModelSlots:
		return nil
	case cfg.Peer || cfg.LoadedModelsFormat == domain.LoadedModelsSaguaro || cfg.LoadedModelsURL == "":
		return errors.New("model_slots needs the loaded_models_url of a llama-swap")
	case cfg.SlotsURL != "":
		return errors.New("set either model_slots or slots_url, both would count requests twice")
	}
	return nil
}
