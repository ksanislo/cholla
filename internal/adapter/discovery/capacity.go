package discovery

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/thushan/olla/internal/core/domain"
)

const (
	capacityPath   = "/capacity"
	capacityFormat = 1

	// capacityRetry is how long a backend without /capacity is left alone. An upgrade is
	// then noticed soon enough, and the questions do not fill its log.
	capacityRetry = time.Minute

	capacityReady    = "ready"
	capacityUnloaded = "unloaded"
	capacityFailed   = "failed"
)

// saguaroCapacity is Saguaro's GET /capacity. A field that is missing is not known.
type saguaroCapacity struct {
	Context struct {
		// PerChat is only the most that a chat may ask for; Advised is what fits.
		PerChat int64 `json:"per_chat"`
		Advised int64 `json:"advised"`
		Total   int64 `json:"total"`
		// Active leaves out chats that are kept but make way. It is missing, rather than
		// 0, when the backend cannot tell.
		Active *int64 `json:"active"`
	} `json:"context"`
	// IdleS is how long ago the last request ended, in seconds.
	IdleS  *float64 `json:"idle_s"`
	Paused *int64   `json:"paused"`
	reportedTraits
	State string `json:"state"`
	Model string `json:"model"`
	// Target is the model that is coming, while loading or switching.
	Target string `json:"target"`
	reportedHost
	Slots struct {
		Total   int64 `json:"total"`
		Busy    int64 `json:"busy"`
		Advised int64 `json:"advised"`
	} `json:"slots"`
	// Queued requests have not begun, and Paused ones make way for more important ones.
	// Neither is in Slots.Busy. A server that does not send Paused never pauses any.
	Queued int64 `json:"queued"`
	Format int   `json:"format"`
	clock  hostClock
}

func parseCapacity(status int, body []byte) (*saguaroCapacity, error) {
	if status != http.StatusOK && status != http.StatusServiceUnavailable {
		return nil, fmt.Errorf("capacity answered %d", status)
	}
	var capacity saguaroCapacity
	if err := json.Unmarshal(body, &capacity); err != nil {
		return nil, fmt.Errorf("invalid capacity: %w", err)
	}
	if capacity.Format != capacityFormat {
		return nil, fmt.Errorf("unsupported capacity format %d", capacity.Format)
	}
	if capacity.State == "" {
		return nil, errors.New("capacity has no state")
	}
	return &capacity, nil
}

// report puts the answer in the terms of a slot list. asOf is when it was asked for.
func (c *saguaroCapacity) report(asOf time.Time) slotReport {
	report := slotReport{busy: max(0, c.Slots.Busy), total: max(0, c.Slots.Total), all: max(0, c.Slots.Total), context: max(0, c.Context.Advised), counted: true}
	if advised := c.Slots.Advised; advised > 0 && (report.total == 0 || advised < report.total) {
		report.total = advised
	}
	if report.context == 0 && c.Context.PerChat > 0 {
		// It has not run the model yet, or it would say what fits. Nothing it knows speaks
		// against the whole length, unless its memory for all chats is smaller.
		report.context = c.Context.PerChat
		if c.Context.Total > 0 {
			report.context = min(report.context, c.Context.Total)
		}
	}
	report.queued, report.traits = max(0, c.Queued), c.traits()
	if c.Paused != nil {
		report.waiting = report.queued + max(0, *c.Paused)
	}
	if c.IdleS != nil && *c.IdleS >= 0 {
		report.idleSince = asOf.Add(-time.Duration(*c.IdleS * float64(time.Second)))
	}
	if c.Context.Total > 0 && c.Context.Active != nil {
		report.use = &domain.ContextUse{AsOf: asOf, Total: c.Context.Total, Active: max(0, *c.Context.Active)}
	}
	if c.State != capacityReady && c.State != capacityUnloaded {
		// Nothing new is sent in any other state, those of later versions included.
		report.paused, report.coming = c.State, c.Target
	}
	return report
}

// readCapacity returns nil without an error when the backend has no /capacity that can be
// used, and then does not ask again for a while. key names the backend.
func (p *LoadedModelsPoller) readCapacity(key string, get func() (*pollReply, error)) (*saguaroCapacity, error) {
	if until, ok := p.noCapacity.Load(key); ok {
		if again, isTime := until.(time.Time); isTime && time.Now().Before(again) {
			return nil, nil //nolint:nilnil // nil means that the older questions are asked instead
		}
	}
	reply, err := get()
	if err != nil {
		return nil, err
	}
	capacity, err := parseCapacity(reply.status, reply.body)
	if err != nil {
		p.logger.Debug("Backend has no usable capacity report, reading its slots instead", "backend", key, "reason", err)
		p.noCapacity.Store(key, time.Now().Add(capacityRetry))
		return nil, nil //nolint:nilnil // as above
	}
	p.noCapacity.Delete(key)
	capacity.clock = clockOf(reply.header)
	return capacity, nil
}
