package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/thushan/olla/internal/adapter/factory"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/logger"
)

const (
	// LoadedModelsPollInterval trades freshness against load on the backend. The
	// answer is a small in-memory listing, so a short interval is cheap.
	LoadedModelsPollInterval = 2 * time.Second

	// loadedModelsTimeout stays under the interval so polls cannot pile up.
	loadedModelsTimeout = 1500 * time.Millisecond

	maxLoadedModelsBody = 1 << 20

	// quietMisses is how many polls in a row may time out before that is worth a warning.
	// What the host said last stays in use for about as long, so a busy one that is slow to
	// answer now and then changes nothing.
	quietMisses = 4
)

// LoadedModelsSink receives what each endpoint reports.
type LoadedModelsSink interface {
	// SetLoaded takes what occupies the endpoint. Those of them that are starting cannot answer yet.
	SetLoaded(endpointURL string, models []string, asOf time.Time, starting ...string)
	// SetFleet returns whether requests are on their way that the report may not count.
	SetFleet(endpointURL string, report *domain.FleetReport, asOf time.Time) (unsettled bool)
	// FleetStale says that a peer no longer tells of changes by itself.
	FleetStale(endpointURL string)
	Forget(endpointURL string)
	// NoteUse records that somebody who does not go through this Olla is using models.
	NoteUse(endpointURL string, models []string)
	// WatchesOthers reports whether it matters now what others do with the model there. NoteOthers
	// says that they used model at that time, or whatever is loaded if model is empty, and NoteIdle
	// since when nobody has used the endpoint, this Olla included.
	WatchesOthers(endpointURL string) bool
	NoteOthers(endpointURL, model string, at time.Time)
	NoteIdle(endpointURL string, since time.Time)
}

// LoadedModelsPoller asks endpoints with a loaded_models_url which models they
// currently hold in memory, and watches what pauses endpoints.
type LoadedModelsPoller struct {
	repo   domain.EndpointRepository
	sink   LoadedModelsSink
	logger logger.StyledLogger
	// requests is who wants to know about requests, or nil. requestRevs remembers how far
	// each host's list was read, and noRequests until when a host without one is not asked.
	requests RequestSink
	client   *http.Client
	// waitClient is for peers that answer when there is something new.
	waitClient *http.Client
	// watches are the peers that are asked like that, by URL. Only the poll loop touches it.
	watches map[string]*peerWatch
	// patience is how long each peer may take, by URL. Only the poll loop touches the map.
	patience map[string]*watchPatience
	// looked is when each peer that can serve nothing was last asked about its hosts, by URL.
	// Only the poll loop touches it.
	looked map[string]time.Time
	// slotsClient carries no credentials, for addresses that a backend gave.
	slotsClient *http.Client
	cancel      context.CancelFunc
	done        chan struct{}
	// ownRequests counts what this Olla has running on an endpoint, to tell its own
	// requests from other people's in a backend's report.
	ownRequests func(endpointURL string) int64
	// paused is why each endpoint was last seen paused, so a change logs once. Only the
	// poll loop touches it.
	paused map[string]string
	// failing counts how often each endpoint failed in a row, and warned remembers for
	// which an outage was logged. Only the poll loop touches them.
	failing map[string]int
	warned  map[string]bool
	// answered remembers which endpoints have ever answered. Only the poll loop touches it.
	answered map[string]bool
	// known are the endpoints of the last round, by URL. Only the poll loop touches it.
	known map[string]*domain.Endpoint
	// kick starts the next round at once.
	kick chan struct{}
	// newly are endpoints that have just come up, which are asked beside the rounds: one of those
	// may be waiting for a slow host.
	newly chan *domain.Endpoint
	// revisions remembers which report of a peer was read last, by endpoint URL.
	revisions sync.Map
	// aliases remembers the names of a Saguaro's model by endpoint URL.
	aliases sync.Map
	// quants remembers the format of a Saguaro's model from /health, by endpoint URL.
	quants sync.Map
	// served remembers the models of each server that is polled by its slots alone.
	served sync.Map
	// slotFailures remembers why a model's slots could not be read, by endpoint URL.
	slotFailures sync.Map
	// noCapacity holds until when each backend is not asked for its capacity.
	noCapacity sync.Map
	// chatRevs remembers which of a backend's chat lists was read last, by endpoint URL.
	chatRevs    sync.Map
	requestRevs sync.Map
	noRequests  sync.Map
	// cards remembers which endpoints share their cards with other programs, by URL.
	cards sync.Map
	// looking counts the questions to peers that can serve nothing.
	looking sync.WaitGroup
	stop    sync.Once
}

// NewLoadedModelsPoller creates a poller; call Start to run it. sink is nil when the
// balancer does not weigh loaded models.
func NewLoadedModelsPoller(repo domain.EndpointRepository, sink LoadedModelsSink, log logger.StyledLogger) *LoadedModelsPoller {
	if sink == nil {
		sink = noSink{}
	}
	return &LoadedModelsPoller{
		repo:   repo,
		sink:   sink,
		logger: log,
		client: factory.NewBackendHTTPClient(factory.BackendClientOptions{
			Timeout:             loadedModelsTimeout,
			MaxIdleConns:        DefaultMaxIdleConnections,
			MaxIdleConnsPerHost: 1,
			IdleConnTimeout:     DefaultIdleConnTimeout,
		}),
		waitClient: factory.NewBackendHTTPClient(factory.BackendClientOptions{
			MaxIdleConns:        DefaultMaxIdleConnections,
			MaxIdleConnsPerHost: 1,
			IdleConnTimeout:     DefaultIdleConnTimeout,
		}),
		watches:     make(map[string]*peerWatch),
		patience:    make(map[string]*watchPatience),
		looked:      make(map[string]time.Time),
		slotsClient: newModelSlotsClient(),
		failing:     make(map[string]int),
		warned:      make(map[string]bool),
		answered:    make(map[string]bool),
		paused:      make(map[string]string),
		known:       make(map[string]*domain.Endpoint),
		kick:        make(chan struct{}, 1),
		newly:       make(chan *domain.Endpoint, 16),
		ownRequests: func(string) int64 { return 0 },
	}
}

type noSink struct{}

func (noSink) SetLoaded(string, []string, time.Time, ...string)     {}
func (noSink) SetFleet(string, *domain.FleetReport, time.Time) bool { return false }
func (noSink) FleetStale(string)                                    {}
func (noSink) Forget(string)                                        {}
func (noSink) NoteUse(string, []string)                             {}
func (noSink) WatchesOthers(string) bool                            { return false }
func (noSink) NoteOthers(string, string, time.Time)                 {}
func (noSink) NoteIdle(string, time.Time)                           {}

// CountOwnRequests sets how to look up what this Olla has running on an endpoint. Call it
// before Start.
func (p *LoadedModelsPoller) CountOwnRequests(count func(endpointURL string) int64) {
	p.ownRequests = count
}

// Start polls in the background until Stop. It must be called at most once.
func (p *LoadedModelsPoller) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan struct{})
	comers := make(chan struct{})
	go func() {
		defer close(comers)
		p.askNewly(ctx)
	}()
	go func() {
		defer close(p.done)
		defer func() { <-comers }()
		ticker := time.NewTicker(LoadedModelsPollInterval)
		defer ticker.Stop()
		for {
			p.pollAll(ctx)
			p.logPauses(ctx)
			select {
			case <-ctx.Done():
				p.endWatches()
				p.looking.Wait()
				return
			case <-ticker.C:
			case <-p.kick:
			}
		}
	}()
}

// AskSoon has an endpoint that has just come up asked at once. It does not wait for that.
func (p *LoadedModelsPoller) AskSoon(endpoint *domain.Endpoint) {
	select {
	case p.newly <- endpoint:
	default: // the next round is soon enough
	}
}

func (p *LoadedModelsPoller) askNewly(ctx context.Context) {
	var asking sync.WaitGroup
	defer asking.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case endpoint := <-p.newly:
			// What peers say is read in order, by the rounds alone.
			if endpoint.LoadedModelsFormat == domain.LoadedModelsSaguaro && !endpoint.Peer && !endpoint.Availability.Removed() {
				asking.Go(func() { _ = p.poll(ctx, endpoint) }) // the rounds log what fails
			}
		}
	}
}

// MembersChanged makes the poller look at once at which endpoints there are.
func (p *LoadedModelsPoller) MembersChanged() {
	select {
	case p.kick <- struct{}{}:
	default: // it will
	}
}

// followMembers ends what concerns endpoints that have been removed since the last round. An
// open request to a peer goes on with the credentials and the address that it began with, so
// it ends too when those have changed.
func (p *LoadedModelsPoller) followMembers(endpoints []*domain.Endpoint) {
	present := make(map[string]*domain.Endpoint, len(endpoints))
	for _, endpoint := range endpoints {
		present[endpoint.URLString] = endpoint
	}
	for url, before := range p.known {
		now := present[url]
		switch {
		case now == nil || now.Availability != before.Availability || !now.ReportsLoaded():
			p.endWatch(url)
			p.forget(url)
		case credentialsDiffer(before, now) || before.LoadedModelsURLString != now.LoadedModelsURLString:
			p.endWatch(url)
			p.noCapacity.Delete(url) // it may only have refused the key
			p.noRequests.Delete(url)
		}
	}
	p.known = present
}

// forget drops all that is remembered about the endpoint with this URL.
func (p *LoadedModelsPoller) forget(url string) {
	p.sink.Forget(url)
	delete(p.patience, url)
	delete(p.looked, url)
	delete(p.paused, url)
	delete(p.failing, url)
	delete(p.warned, url)
	delete(p.answered, url)
	for _, remembered := range []*sync.Map{
		&p.revisions, &p.aliases, &p.quants, &p.served, &p.slotFailures, &p.noCapacity, &p.chatRevs, &p.requestRevs, &p.noRequests, &p.cards,
	} {
		remembered.Delete(url)
	}
}

// Stop ends polling and waits for the current poll. Safe to call more than once, or
// without Start.
func (p *LoadedModelsPoller) Stop() {
	p.stop.Do(func() {
		if p.cancel != nil {
			p.cancel()
			<-p.done
		}
		p.client.CloseIdleConnections()
		p.waitClient.CloseIdleConnections()
		p.slotsClient.CloseIdleConnections()
	})
}

// poll asks one endpoint, in the way that suits its kind.
func (p *LoadedModelsPoller) poll(ctx context.Context, endpoint *domain.Endpoint) error {
	asOf := time.Now()
	switch {
	case endpoint.Peer:
		// Without the hosts, whose details take a slow line longer than there is time. The
		// open request that follows asks for them.
		report, err := p.fetchFleet(ctx, endpoint, endpoint.LoadedModelsURLString)
		if err != nil {
			return err
		}
		p.noteFleet(endpoint, report, asOf)
		p.revisions.Store(endpoint.URLString, report.Revision)
		return nil
	case endpoint.LoadedModelsURLString == "":
		err := p.pollServer(ctx, endpoint, asOf)
		if err == nil {
			p.noteOthers(endpoint)
		}
		return err
	case endpoint.LoadedModelsFormat == domain.LoadedModelsSaguaro:
		// One limit for all the questions, so that a slow host cannot delay the next poll.
		limited, cancel := context.WithTimeout(ctx, loadedModelsTimeout)
		defer cancel()
		defer endpoint.Availability.ChatsAsked() // also if it fails: requests must not wait for it again
		quiet := p.ownRequests(endpoint.URLString) == 0
		if err := p.pollSaguaro(limited, endpoint, asOf); err != nil {
			return err
		}
		// Last, because most of routing does not need it.
		if listed := p.pollRequests(limited, endpoint); listed || !p.sink.WatchesOthers(endpoint.URLString) {
			return nil
		}
		p.noteOthers(endpoint)
		if state := endpoint.Availability.Report(); quiet && state != nil && !state.IdleSince.IsZero() && p.ownRequests(endpoint.URLString) == 0 {
			p.sink.NoteIdle(endpoint.URLString, state.IdleSince)
		}
		return nil
	}
	running, err := p.fetch(ctx, endpoint)
	if err != nil {
		return err
	}
	models, ready, starting := loadedOf(running)
	p.sink.SetLoaded(endpoint.URLString, models, asOf, starting...)
	state := domain.BackendState{At: time.Now(), Loaded: ready}
	if endpoint.ModelSlots {
		p.pollModelSlots(ctx, endpoint, running, asOf, &state)
	} else {
		p.addSlots(ctx, endpoint, asOf, &state)
	}
	endpoint.Availability.SetBackend(state)
	if !endpoint.ModelSlots { // with those it has said so for each model
		p.noteOthers(endpoint)
	}
	return nil
}

// noteOthers says that somebody else uses the endpoint's model now, if its last report counts more
// requests than ours.
func (p *LoadedModelsPoller) noteOthers(endpoint *domain.Endpoint) {
	if endpoint.Availability.Others() > 0 {
		p.sink.NoteOthers(endpoint.URLString, "", time.Now())
	}
}

func (p *LoadedModelsPoller) noteFleet(endpoint *domain.Endpoint, report *domain.FleetReport, asOf time.Time) (unsettled bool) {
	endpoint.Availability.SetVersion(cleanNote(report.Cholla))
	contexts := make(map[string]domain.PeerContext, len(report.Models))
	for i := range report.Models {
		model := &report.Models[i]
		contexts[model.ID] = domain.PeerContext{Tokens: max(0, model.Context), Open: model.ContextOpen, Loaded: model.Step == domain.FleetStepLoaded}
	}
	endpoint.Availability.SetPromised(contexts)
	return p.sink.SetFleet(endpoint.URLString, report, asOf)
}

func (p *LoadedModelsPoller) pollAll(ctx context.Context) {
	endpoints, err := p.repo.GetAll(ctx)
	if err != nil {
		p.logger.Debug("Failed to list endpoints for loaded model polling", "error", err)
		return
	}

	p.followMembers(endpoints)

	errs := make([]error, len(endpoints))
	polled := make([]bool, len(endpoints))
	var wg sync.WaitGroup
	for i, endpoint := range endpoints {
		if !endpoint.ReportsLoaded() {
			continue
		}
		if !endpoint.Status.IsRoutable() {
			p.endWatch(endpoint.URLString)
			if endpoint.Availability.Gone() {
				p.sink.Forget(endpoint.URLString)
				endpoint.Availability.SetVersion("") // it may come back as another one
			} else {
				p.sink.FleetStale(endpoint.URLString)
			}
			p.lookBehind(ctx, endpoint)
			continue
		}
		if p.watching(endpoint.URLString) {
			continue
		}
		polled[i] = true
		wg.Go(func() {
			errs[i] = p.poll(ctx, endpoint)
		})
	}
	wg.Wait()

	if ctx.Err() != nil {
		return
	}
	for i, endpoint := range endpoints {
		if !polled[i] {
			continue
		}
		p.logPoll(endpoint, errs[i])
		if endpoint.Peer && errs[i] == nil {
			p.watchPeer(ctx, endpoint)
		}
	}
}

// logPoll logs an outage once: at the first failure, or for an endpoint that has answered
// before and is only slow, once what it said last is no longer used.
func (p *LoadedModelsPoller) logPoll(endpoint *domain.Endpoint, err error) {
	url := endpoint.URLString
	if err == nil {
		p.failing[url], p.warned[url], p.answered[url] = 0, false, true
		return
	}
	p.failing[url]++
	timeout, ok := errors.AsType[net.Error](err)
	slow := ok && timeout.Timeout() && p.answered[url]
	switch {
	case p.warned[url]:
	case endpoint.Availability.Swapping():
		p.logger.Debug("No answer while the endpoint loads a model", "endpoint", endpoint.Name, "error", err)
	case slow && p.failing[url] <= quietMisses:
		p.logger.Debug("No answer about loaded models, using the last one", "endpoint", endpoint.Name, "error", err)
	default:
		p.warned[url] = true
		p.logger.Warn("Cannot read loaded models, routing without them for this endpoint", "endpoint", endpoint.Name, "error", err)
	}
}

// loadedModelsResponse is llama-swap's GET /running format.
type loadedModelsResponse struct {
	Running *[]runningModel `json:"running"`
}

const stateReady = "ready"

// fetchFleet reads another Olla's report. One with nothing usable answers 503 with a
// valid report, which is news rather than a failure.
func (p *LoadedModelsPoller) fetchFleet(ctx context.Context, endpoint *domain.Endpoint, address string) (*domain.FleetReport, error) {
	got, err := p.getURL(ctx, endpoint, address)
	if err != nil {
		return nil, err
	}
	return parseFleet(got.body, got.status)
}

func parseFleet(body []byte, status int) (*domain.FleetReport, error) {
	if status != http.StatusOK && status != http.StatusServiceUnavailable {
		return nil, fmt.Errorf("unexpected status %d", status)
	}
	var report domain.FleetReport
	if err := json.Unmarshal(body, &report); err != nil {
		return nil, fmt.Errorf("invalid report: %w", err)
	}
	if report.Version != domain.FleetReportVersion {
		return nil, fmt.Errorf("unsupported report version %d", report.Version)
	}
	return &report, nil
}

// get reads the endpoint's loaded_models_url.
func (p *LoadedModelsPoller) get(ctx context.Context, endpoint *domain.Endpoint) (body []byte, status int, err error) {
	got, err := p.getURL(ctx, endpoint, endpoint.LoadedModelsURLString)
	if err != nil {
		return nil, 0, err
	}
	return got.body, got.status, nil
}

// pollReply is an answer that has been read to its end.
type pollReply struct {
	header http.Header
	body   []byte
	status int
}

// getURL reads one of the endpoint's own URLs with its credential.
func (p *LoadedModelsPoller) getURL(ctx context.Context, endpoint *domain.Endpoint, url string) (*pollReply, error) {
	return read(ctx, p.client, loadedModelsTimeout, endpoint, url)
}

func read(ctx context.Context, client *http.Client, timeout time.Duration, endpoint *domain.Endpoint, url string) (*pollReply, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	for name, value := range endpoint.Headers {
		req.Header.Set(name, value)
	}
	if endpoint.AuthHeaderName != "" {
		req.Header.Set(endpoint.AuthHeaderName, endpoint.AuthHeaderValue)
	}

	resp, err := client.Do(req)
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

// fetch reads llama-swap's list.
func (p *LoadedModelsPoller) fetch(ctx context.Context, endpoint *domain.Endpoint) ([]runningModel, error) {
	body, status, err := p.get(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", status)
	}

	var parsed loadedModelsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("invalid response: %w", err)
	}
	if parsed.Running == nil {
		// Some other JSON document; reading it as "nothing loaded" would be a guess.
		return nil, errors.New("response has no running list")
	}
	return *parsed.Running, nil
}

// loadedOf returns the models that occupy the endpoint, those among them that can answer now,
// in lower case, and the others, which are still loading.
func loadedOf(running []runningModel) (models, ready, starting []string) {
	models = make([]string, 0, len(running))
	for _, m := range running {
		switch m.State {
		case "stopping", "stopped", "shutdown":
			// Already on its way out, so it cannot serve or be evicted.
		case stateReady:
			ready = append(ready, strings.ToLower(m.Model))
			models = append(models, m.Model)
		default:
			models = append(models, m.Model)
			starting = append(starting, m.Model)
		}
	}
	return models, ready, starting
}
