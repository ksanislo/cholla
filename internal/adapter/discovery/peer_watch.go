package discovery

import (
	"context"
	"net/url"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

const (
	// settleWait is how long to wait for news while the last report may not have counted what
	// was sent to the peer. After that even an unchanged one settles it.
	settleWait = 300 * time.Millisecond

	// watchGrace is what an answer may take beyond the time that the peer was asked to wait.
	watchGrace = 5 * time.Second

	// watchPace is the least time between two requests, however often the peer has news. It
	// collects changes for as long itself.
	watchPace = 75 * time.Millisecond

	// minWatchCut tells a wait that was cut off from a peer that refuses or is down.
	minWatchCut = time.Second
)

// watchPatience learns how long a request to a peer may stay open, for a proxy in between
// that gives up before the peer answers. Only the watch that runs touches it.
type watchPatience struct {
	wait time.Duration
	cut  time.Duration // after which the last request failed, or 0 when one has lasted longer
}

func (w *watchPatience) lasted(took time.Duration) {
	if took >= w.cut {
		w.cut = 0
	}
}

// failed asks for less at the second time in a row, since once may be a restart.
func (w *watchPatience) failed(took time.Duration) {
	if took < minWatchCut {
		return
	}
	if w.cut == 0 {
		w.cut = took
		return
	}
	w.wait, w.cut = max(min(w.cut, took, w.wait)/2, LoadedModelsPollInterval), 0
}

// peerWatch is a peer that has a request of ours open and answers it when something changes.
type peerWatch struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *LoadedModelsPoller) watching(endpointURL string) bool {
	watch, ok := p.watches[endpointURL]
	if !ok {
		return false
	}
	select {
	case <-watch.done:
		delete(p.watches, endpointURL)
		watch.cancel()
		return false
	default:
		return true
	}
}

// watchPeer follows a peer that has just reported, if it can wait for changes. When it
// fails once, the peer is polled again like any other endpoint.
func (p *LoadedModelsPoller) watchPeer(ctx context.Context, endpoint *domain.Endpoint) {
	stored, _ := p.revisions.Load(endpoint.URLString)
	revision, _ := stored.(string)
	if revision == "" {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	watch := &peerWatch{cancel: cancel, done: make(chan struct{})}
	p.watches[endpoint.URLString] = watch
	patience := p.patience[endpoint.URLString]
	if patience == nil {
		patience = &watchPatience{wait: domain.FleetWait}
		p.patience[endpoint.URLString] = patience
	}
	go func() {
		defer close(watch.done)
		err := p.follow(ctx, endpoint, revision, patience)
		if ctx.Err() != nil {
			return
		}
		p.sink.FleetStale(endpoint.URLString)
		p.logger.Debug("Peer no longer tells of changes, asking it now and then", "endpoint", endpoint.Name, "error", err)
	}()
}

func (p *LoadedModelsPoller) endWatch(endpointURL string) {
	if watch, ok := p.watches[endpointURL]; ok {
		watch.cancel()
		<-watch.done
		delete(p.watches, endpointURL)
	}
}

func (p *LoadedModelsPoller) endWatches() {
	for endpointURL := range p.watches {
		p.endWatch(endpointURL)
	}
}

// follow asks for one report after another until something goes wrong.
func (p *LoadedModelsPoller) follow(ctx context.Context, endpoint *domain.Endpoint, revision string, patience *watchPatience) error {
	unsettled := true
	for {
		wait := patience.wait
		if unsettled {
			wait = settleWait
		}
		asked := time.Now()
		report, err := p.awaitFleet(ctx, endpoint, revision, wait)
		if err != nil && ctx.Err() == nil {
			patience.failed(time.Since(asked))
		}
		if err != nil || report.Revision == "" {
			return err
		}
		patience.lasted(time.Since(asked))
		report.Patience = patience.wait
		held := min(time.Duration(max(0, report.HeldMs))*time.Millisecond, time.Since(asked))
		unsettled = p.sink.SetFleet(endpoint.URLString, report, asked.Add(held))
		pause := watchPace - time.Since(asked)
		if report.Revision == revision && held < settleWait/2 {
			// It does not wait, because too many do already or it is shutting down.
			pause = LoadedModelsPollInterval
		}
		if pause > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pause):
			}
		}
		revision = report.Revision
	}
}

func (p *LoadedModelsPoller) awaitFleet(ctx context.Context, endpoint *domain.Endpoint, revision string, wait time.Duration) (*domain.FleetReport, error) {
	address, err := url.Parse(endpoint.LoadedModelsURLString)
	if err != nil {
		return nil, err
	}
	query := address.Query()
	query.Set("after", revision)
	query.Set("wait", wait.String())
	address.RawQuery = query.Encode()
	got, err := read(ctx, p.waitClient, wait+watchGrace, endpoint, address.String())
	if err != nil {
		return nil, err
	}
	return parseFleet(got.body, got.status)
}
