package trial

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

// offers is which models a gateway gives out at each of its hosts, and to whom.
type offers struct {
	models  map[string]map[string]string // by host: the name of each model by its key
	clients map[string][]string          // by host, nil if no keys are needed
	all     []string                     // every client that may use any host
}

// readOffers returns nil if the gateway does not tell, as an older one or another program.
func (t *Trial) readOffers(ctx context.Context, base string) *offers {
	var said struct {
		Catalogue *struct {
			Hosts []struct {
				Name    string   `json:"name"`
				Clients []string `json:"clients"`
			} `json:"hosts"`
			Models []struct {
				Name  string `json:"name"`
				Marks []struct {
					State    string `json:"state"`
					KeptAway string `json:"kept_away"`
				} `json:"marks"`
			} `json:"models"`
		} `json:"catalogue"`
	}
	if err := t.read(ctx, base+catalogPath, t.asReader(), &said); err != nil || said.Catalogue == nil {
		return nil
	}
	o := &offers{models: map[string]map[string]string{}, clients: map[string][]string{}}
	for i, h := range said.Catalogue.Hosts {
		o.models[h.Name], o.clients[h.Name] = map[string]string{}, h.Clients
		o.all = append(o.all, h.Clients...)
		for _, m := range said.Catalogue.Models {
			if i >= len(m.Marks) || slices.Contains([]string{"", "absent", "unknown", "offline"}, m.Marks[i].State) {
				continue
			}
			// A load that has just failed passes by itself, the other reasons are settings.
			if kept := m.Marks[i].KeptAway; kept == "" || kept == "load_failed" {
				o.models[h.Name][config.QualityModelKey(m.Name)] = m.Name
			}
		}
	}
	slices.Sort(o.all)
	o.all = slices.Compact(o.all)
	return o
}

// comparison collects what compare finds.
type comparison struct {
	apart map[string]string // hosts that cannot be compared, and why
	// renamed is a host of the live one by the name it has in the new settings, where the same URL
	// is under another name. It is no host that is gone.
	renamed map[string]string
	notes   []string // what is worth saying and is no fault
	wrong   []string
	left    []string // what was not compared
}

func (c *comparison) wrongf(format string, args ...any) {
	c.wrong = append(c.wrong, fmt.Sprintf(format, args...))
}
func (c *comparison) notef(format string, args ...any) {
	c.notes = append(c.notes, fmt.Sprintf(format, args...))
}
func (c *comparison) leftf(format string, args ...any) {
	c.left = append(c.left, fmt.Sprintf(format, args...))
}

// compare holds the new one against the live one. A host that is not there on both sides is
// left out by itself, and the others are compared all the same.
func (t *Trial) compare(ctx context.Context) *comparison {
	c := &comparison{apart: map[string]string{}, renamed: map[string]string{}}
	stage, err := t.status(ctx, t.Stage)
	if err != nil {
		c.wrongf("%v", err)
		return c
	}
	up := 0
	for _, h := range stage {
		if h.Status == healthy {
			up++
		}
	}
	if up == 0 {
		c.wrongf("no host is healthy")
	}
	if t.Live == "" {
		for _, name := range slices.Sorted(maps.Keys(stage)) {
			if h := stage[name]; h.Status != healthy {
				c.wrongf("%s is %s", name, h.Status)
			}
		}
		return c
	}
	live, err := t.status(ctx, t.Live)
	if err != nil {
		c.wrongf("the live one: %v", err)
		return c
	}
	c.hosts(stage, live)
	now, before := t.readOffers(ctx, t.Stage), t.readOffers(ctx, t.Live)
	switch {
	case before == nil:
		c.leftf("the models and the clients of each host: the live one does not list them")
	case now == nil:
		c.wrongf("it does not list the models and clients of its hosts")
	default:
		c.offers(now, before, stage)
	}
	t.compareNames(ctx, c, now, before)
	slices.Sort(c.wrong)
	slices.Sort(c.left)
	return c
}

func (c *comparison) hosts(stage, live map[string]host) {
	for _, name := range slices.Sorted(maps.Keys(live)) {
		h, there := stage[name]
		was := live[name].Status
		switch {
		case !there:
			if other, ok := c.called(live, stage, live[name].URL); ok {
				c.renamed[name] = other
				c.notef("the host %s is now called %s", name, other)
				if was == healthy && stage[other].Status != healthy {
					c.wrongf("%s is %s", other, stage[other].Status)
				}
				break
			}
			c.wrongf("the host %s is gone", name)
			c.apart[name] = "it is gone"
		case h.Status == healthy && was == healthy:
			if !h.Peer && h.ModelCount != live[name].ModelCount {
				c.wrongf("%s has %d models, live %d", name, h.ModelCount, live[name].ModelCount)
			}
		case was == healthy:
			c.wrongf("%s is %s", name, h.Status)
			c.apart[name] = "it is " + h.Status
		default:
			c.apart[name] = "it is " + was + " for the live one"
		}
	}
	for _, name := range slices.Sorted(maps.Keys(stage)) {
		if _, known := live[name]; known || slices.Contains(slices.Collect(maps.Values(c.renamed)), name) {
			continue
		}
		c.apart[name] = "it is new"
		if stage[name].Status != healthy {
			c.wrongf("the new host %s is %s", name, stage[name].Status)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.apart)) {
		c.leftf("the host %s: %s", name, c.apart[name])
	}
}

// called is the name that a host has in the new settings now, when the same URL is there under
// another one. An endpoint that was only renamed is no host that is gone. A name the live one
// already has is no new name: two hosts whose URLs differ only by a query string share one display
// URL, and the match would then call the host that is there the new name of one that is gone, and
// hide the loss.
func (c *comparison) called(live, stage map[string]host, url string) (string, bool) {
	if url == "" {
		return "", false
	}
	for _, name := range slices.Sorted(maps.Keys(stage)) {
		if _, there := live[name]; there {
			continue
		}
		if stage[name].URL == url {
			return name, true
		}
	}
	return "", false
}

// today is the name a host of the live one is called in the new settings, which is its own unless
// it was renamed.
func (c *comparison) today(name string) string {
	if other, renamed := c.renamed[name]; renamed {
		return other
	}
	return name
}

// offers compares host by host, so that what is missing at one is not hidden by another. A host
// that was renamed is compared under the name it has now.
func (c *comparison) offers(now, before *offers, stage map[string]host) {
	for _, client := range before.all {
		if !slices.Contains(now.all, client) && now.all != nil {
			c.wrongf("the client %s is gone", client)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(before.models)) {
		if c.apart[name] != "" {
			continue
		}
		today := c.today(name)
		for _, client := range before.clients[name] {
			if now.clients[today] != nil && !slices.Contains(now.clients[today], client) && slices.Contains(now.all, client) {
				c.wrongf("the client %s may not use %s any more", client, today)
			}
		}
		if stage[today].Peer {
			c.leftf("the models of %s: what a linked gateway offers changes all the time", today)
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(before.models[name])) {
			if _, ok := now.models[today][key]; !ok {
				c.wrongf("%s has no model %s", today, before.models[name][key])
			}
		}
	}
}

// compareNames compares what each name that a request may use can count on.
func (t *Trial) compareNames(ctx context.Context, c *comparison, now, before *offers) {
	var stage, live domain.FleetReport
	key, known := t.sharedKey(ctx)
	if !known {
		c.wrongf("names, places and contexts: cannot be compared, the live one knows no key of a client here")
		return
	}
	if err := t.read(ctx, t.Live+domain.FleetPath, key, &live); err != nil {
		c.leftf("names, places and contexts: the live one does not tell, %v", err)
		return
	}
	if err := t.read(ctx, t.Stage+domain.FleetPath, key, &stage); err != nil {
		c.wrongf("%v", err)
		return
	}
	named := make(map[string]*domain.FleetModel, len(stage.Models))
	for i := range stage.Models {
		named[strings.ToLower(stage.Models[i].ID)] = &stage.Models[i]
	}
	for i := range live.Models {
		l := &live.Models[i]
		m, ok := named[strings.ToLower(l.ID)]
		switch {
		case !ok && l.Kind == domain.FleetKindModel:
			c.wrongf("no model %s", l.ID)
		case !ok:
			c.wrongf("the name %s is gone", l.ID)
		case m.Places == l.Places && m.Context == l.Context:
		default:
			// A host that is not on both sides brings or takes places of its own.
			if why := c.apartWith(l, now, before); why != "" {
				c.leftf("places and context of %s: %s", l.ID, why)
				continue
			}
			c.wrongf("%s has %d places with a context of %d, live %d with %d", l.ID, m.Places, m.Context, l.Places, l.Context)
		}
	}
}

// sharedKey returns a client's key that the live one knows too. Some may be new.
func (t *Trial) sharedKey(ctx context.Context) (http.Header, bool) {
	keys := []string{t.anyKey()}
	for i := range t.Config.Clients {
		if key := t.keys[t.Config.Clients[i].Name]; key != "" && key != keys[0] {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		a, err := t.ask(ctx, t.Live+domain.FleetPath, bearer(key), nil)
		if err != nil || a.status != http.StatusUnauthorized {
			return bearer(key), true
		}
	}
	return nil, false
}

// apartWith names a host that explains another number for a name, or is "". Which models a task
// or an alias stands for is not told, so that there any such host may be the reason.
func (c *comparison) apartWith(m *domain.FleetModel, now, before *offers) string {
	for _, name := range slices.Sorted(maps.Keys(c.apart)) {
		has := m.Kind != domain.FleetKindModel || now == nil || before == nil
		for _, o := range []*offers{now, before} {
			if o != nil {
				_, listed := o.models[name][config.QualityModelKey(m.ID)]
				has = has || listed
			}
		}
		if has {
			return name + " may have it, and " + c.apart[name]
		}
	}
	return ""
}

var errBusy = errors.New("no host has a free place where a model is loaded")

// freeModel returns a model that a request with this key gets at base without a wait and
// without a load. The trial asks the live one for nothing else.
func (t *Trial) freeModel(ctx context.Context, base, key string) (string, error) {
	for end := time.Now().Add(t.freeWait); ; {
		var report domain.FleetReport
		a, err := t.ask(ctx, base+domain.FleetPath, bearer(key), nil)
		if err != nil {
			return "", err
		}
		if a.status != http.StatusServiceUnavailable { // which says that nothing is free
			if err = decode(a, domain.FleetPath, &report); err != nil {
				return "", err
			}
		}
		for i := range report.Models {
			m := &report.Models[i]
			if m.Kind == domain.FleetKindModel && m.Step == domain.FleetStepLoaded && slices.Contains(t.loaded, strings.ToLower(m.ID)) {
				return m.ID, nil
			}
		}
		if time.Now().After(end) || ctx.Err() != nil {
			return "", errBusy
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// liveMayLoad says why a name that nothing knows may make the live one load a model, or is "" if
// it cannot. What it means there is for the live one to say: the settings here may be others. Its
// default is told, and a client's any_model or an alias with a * can be any of its tasks.
func (t *Trial) liveMayLoad(ctx context.Context) string {
	var said struct {
		Unknown *struct {
			AnsweredBy string `json:"answered_by"`
		} `json:"unknown_names"`
	}
	// A client is not told, but a visitor of the dashboard from this machine may be.
	for _, reader := range []http.Header{t.asReader(), nil} {
		if err := t.read(ctx, t.Live+endpointsPath, reader, &said); err == nil && said.Unknown != nil {
			break
		}
	}
	if said.Unknown == nil {
		return "it does not tell what such a name means there, and might load a model for it"
	}
	means := said.Unknown.AnsweredBy
	for end := time.Now().Add(t.freeWait); ; {
		var report domain.FleetReport
		err := t.read(ctx, t.Live+domain.FleetPath, bearer(t.anyKey()), &report)
		free, listed := err == nil, means == ""
		for i := range report.Models {
			m := &report.Models[i]
			isDefault := strings.EqualFold(m.ID, means)
			_, level := config.CutQualityClass(m.ID)
			listed = listed || isDefault
			if (isDefault || m.Kind == domain.FleetKindQuality && !level) && m.Step != domain.FleetStepLoaded {
				free = false
			}
		}
		switch {
		case free && listed:
			return ""
		case time.Now().After(end) || ctx.Err() != nil:
			if means == "" {
				return "one of its tasks may answer it, and not all of them have a free place where a model is loaded"
			}
			return "it means " + means + " there, and that or one of its tasks has no free place where a model is loaded"
		}
		time.Sleep(500 * time.Millisecond)
	}
}
