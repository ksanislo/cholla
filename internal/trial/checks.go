package trial

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/discovery"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

// host is what an endpoint's status says, as far as two gateways can be compared by it.
type host struct {
	Name         string `json:"name"`
	Status       string `json:"status"`
	LoadedModels []struct {
		Model string `json:"model"`
	} `json:"loaded_models"`
	ModelCount int  `json:"model_count"`
	Peer       bool `json:"peer"`
}

const healthy = "healthy"

// read gets JSON as the one who may see the most.
func (t *Trial) read(ctx context.Context, url string, header http.Header, into any) error {
	a, err := t.ask(ctx, url, header, nil)
	if err != nil {
		return err
	}
	if a.status != http.StatusOK {
		return fmt.Errorf("%s answers %d", url, a.status)
	}
	if err = json.Unmarshal(a.body, into); err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	return nil
}

func (t *Trial) status(ctx context.Context, base string) (map[string]host, error) {
	var s struct {
		Endpoints []host `json:"endpoints"`
	}
	if err := t.read(ctx, base+endpointsPath, t.asReader(), &s); err != nil {
		return nil, err
	}
	hosts := make(map[string]host, len(s.Endpoints))
	for _, h := range s.Endpoints {
		hosts[h.Name] = h
	}
	return hosts, nil
}

func (t *Trial) findLoaded(ctx context.Context) error {
	hosts, err := t.status(ctx, t.Stage)
	if err != nil {
		return err
	}
	found := map[string]bool{}
	t.ownHost, t.loadsKnown = false, false
	for _, h := range hosts {
		t.ownHost = t.ownHost || !h.Peer && h.Status == healthy
		t.loadsKnown = t.loadsKnown || !h.Peer && h.LoadedModels != nil
		// What a linked gateway has is not always for this one to use.
		for _, m := range h.LoadedModels {
			if !h.Peer && h.Status == healthy {
				found[m.Model] = true
			}
		}
	}
	t.loaded = slices.Sorted(maps.Keys(found))
	return nil
}

// hosts compares hosts, models, places and contexts with the live one. The new one may need a
// while until it knows them.
func (t *Trial) hosts(ctx context.Context) {
	var wrong, changed []string
	for end := time.Now().Add(t.settling); ; {
		if wrong, changed = t.compare(ctx); len(wrong) == 0 || time.Now().After(end) || ctx.Err() != nil {
			break
		}
		time.Sleep(time.Second)
	}
	t.verdict("hosts are healthy, with models, places and contexts as live", wrong)
	for _, c := range changed {
		t.notef("by the settings: %s", c)
	}
	if err := t.findLoaded(ctx); err != nil {
		t.badf("%v", err)
	}
}

// compare returns what is wrong, and what differs because the settings do.
func (t *Trial) compare(ctx context.Context) (wrong, changed []string) {
	stage, err := t.status(ctx, t.Stage)
	if err != nil {
		return []string{err.Error()}, nil
	}
	live := map[string]host{}
	if t.Live != "" {
		if live, err = t.status(ctx, t.Live); err != nil {
			return []string{"the live one: " + err.Error()}, nil
		}
	}
	up := 0
	for name, h := range stage {
		l, known := live[name]
		switch {
		case h.Status == healthy:
			up++
			if known && l.Status == healthy && !h.Peer && h.ModelCount != l.ModelCount {
				wrong = append(wrong, fmt.Sprintf("%s has %d models, live %d", name, h.ModelCount, l.ModelCount))
			}
		case !known || l.Status == healthy || h.Peer:
			wrong = append(wrong, name+" is "+h.Status)
		default:
			changed = append(changed, name+" is "+h.Status+", for the live one too") // nothing of this version
		}
		if !known && t.Live != "" {
			changed = append(changed, name+" is new")
		}
	}
	if up == 0 {
		wrong = append(wrong, "no host is healthy")
	}
	for name := range live {
		if _, ok := stage[name]; !ok {
			changed = append(changed, name+" is gone")
		}
	}
	if t.Live != "" && len(changed) == 0 {
		// With other hosts other numbers are to be expected.
		wrong = append(wrong, t.compareNames(ctx)...)
	}
	slices.Sort(wrong)
	slices.Sort(changed)
	return wrong, changed
}

// compareNames compares what each name that a request may use can count on.
func (t *Trial) compareNames(ctx context.Context) (wrong []string) {
	var stage, live domain.FleetReport
	key := bearer(t.anyKey())
	if err := t.read(ctx, t.Live+domain.FleetPath, key, &live); err != nil {
		return nil // it may be another program, or have no host free: nothing to compare with
	}
	if err := t.read(ctx, t.Stage+domain.FleetPath, key, &stage); err != nil {
		return []string{err.Error()}
	}
	now := map[string]domain.FleetModel{}
	for _, m := range stage.Models {
		now[strings.ToLower(m.ID)] = m
	}
	for _, l := range live.Models {
		m, ok := now[strings.ToLower(l.ID)]
		switch {
		case !ok && l.Kind == domain.FleetKindModel:
			wrong = append(wrong, "no model "+l.ID)
		case !ok:
			// An alias or a task goes with the settings, and who uses it is not known here.
			t.noteOnce("the name " + l.ID + " is gone")
		case m.Places != l.Places || m.Context != l.Context:
			if l.Kind == domain.FleetKindModel {
				wrong = append(wrong, fmt.Sprintf("%s has %d places with a context of %d, live %d with %d", l.ID, m.Places, m.Context, l.Places, l.Context))
			}
		}
	}
	return wrong
}

func (t *Trial) noteOnce(text string) {
	if !t.answered["note "+text] {
		t.answered["note "+text] = true
		t.notef("%s", text)
	}
}

// access tries every key that can be read, a wrong one and none.
func (t *Trial) access(ctx context.Context) {
	var wrong, untried []string
	for i := range t.Config.Clients {
		c := &t.Config.Clients[i]
		key := t.keys[c.Name]
		if key == "" {
			if len(c.TrustedNetworks) == 0 {
				untried = append(untried, c.Name)
			}
			continue
		}
		if a, err := t.ask(ctx, t.Stage+modelsPath, bearer(key), nil); err != nil {
			wrong = append(wrong, c.Name+": "+err.Error())
		} else if a.status != http.StatusOK {
			wrong = append(wrong, fmt.Sprintf("%s gets %d", c.Name, a.status))
		}
	}
	t.verdict(fmt.Sprintf("the keys of %d clients are accepted", len(t.keys)), wrong)
	if len(untried) > 0 {
		t.notef("without a key that can be read here, so not tried: %s", strings.Join(untried, ", "))
	}
	for what, key := range map[string]string{"no key": "", "a wrong key": "not-a-key-of-anybody"} {
		t.asLive(ctx, what, modelsPath, bearer(key))
	}
}

// pages asks for the dashboard and its data, with the right to see them and without.
func (t *Trial) pages(ctx context.Context) {
	stranger := http.Header{}
	stranger.Set(constants.HeaderXOllaViewerKey, "not-a-key-of-anybody")
	for _, path := range []string{"/", "/internal/ui/", endpointsPath, "/internal/stats/requests", "/internal/stats/history", placesPath} {
		if t.viewer != "" {
			if a, err := t.ask(ctx, t.Stage+path, t.asReader(), nil); err != nil {
				t.badf("%s: %v", path, err)
			} else if a.status >= http.StatusBadRequest {
				t.badf("%s with the viewer key: %d", path, a.status)
			} else {
				t.okf("%s with the viewer key", path)
			}
		}
		t.asLive(ctx, path+" without a right", path, nil)
		t.asLive(ctx, path+" with a wrong viewer key", path, stranger)
	}
}

// asLive asks both and wants the same status. Without a live one it only must not fail.
func (t *Trial) asLive(ctx context.Context, what, path string, header http.Header) {
	a, err := t.ask(ctx, t.Stage+path, header, nil)
	if err != nil {
		t.badf("%s: %v", what, err)
		return
	}
	if t.Live == "" {
		if a.status >= http.StatusInternalServerError {
			t.badf("%s: %d", what, a.status)
			return
		}
		t.notef("%s: %d, look whether that is meant", what, a.status)
		return
	}
	l, err := t.ask(ctx, t.Live+path, header, nil)
	switch {
	case err != nil:
		t.badf("%s: the live one: %v", what, err)
	case a.status != l.status:
		t.badf("%s: %d, live %d", what, a.status, l.status)
	default:
		t.okf("%s: %d as live", what, a.status)
	}
}

// names sends one request for each task and each alias, for a model and for a name that
// nothing knows. No host is made to load a model for it.
func (t *Trial) names(ctx context.Context) {
	loaded := map[string]bool{}
	for _, m := range t.loaded {
		loaded[config.QualityModelKey(m)] = true
	}
	usable := func(models []string) bool {
		return slices.ContainsFunc(models, func(m string) bool { return loaded[config.QualityModelKey(m)] })
	}
	try := func(name string, models []string) {
		if !usable(models) {
			t.notef("%s: not tried, no model for it is loaded", name)
			return
		}
		t.try(ctx, name, t.anyKey(), chatPath, chat(name), answered)
	}
	ranking := t.Config.Ranking()
	if ranking != nil {
		for _, task := range slices.Sorted(maps.Keys(ranking.Tasks)) {
			models := ranking.Rule(ranking.Tasks[task]).Models
			try(task, models)
			for _, alias := range ranking.Tasks[task].Aliases {
				try(strings.Replace(alias, "*", "trial", 1), models)
			}
		}
	}
	for _, alias := range slices.Sorted(maps.Keys(t.Config.ModelAliases)) {
		try(alias, t.Config.ModelAliases[alias])
	}
	for _, model := range t.loaded {
		t.try(ctx, "the model "+model, t.anyKey(), chatPath, chat(model), answered)
	}
	const unknown = "a-name-that-nothing-knows"
	if stands, models := t.standsFor(unknown); stands != "" && !usable(models) {
		t.notef("an unknown name: not tried, it stands for %s, and no model for that is loaded", stands)
		return
	}
	body := chat(unknown)
	if t.Live == "" {
		t.try(ctx, "an unknown name", t.anyKey(), chatPath, body, func(a *answer) string {
			if a.status >= http.StatusInternalServerError {
				return answered(a)
			}
			return ""
		})
		return
	}
	live, err := t.ask(ctx, t.Live+chatPath, bearer(t.anyKey()), body)
	if err != nil {
		t.badf("an unknown name: the live one: %v", err)
		return
	}
	if live.status == http.StatusUnauthorized || live.status >= http.StatusInternalServerError {
		t.notef("an unknown name: not compared, the live one answers %d with this key", live.status)
		return
	}
	t.try(ctx, fmt.Sprintf("an unknown name: %d as live", live.status), t.anyKey(), chatPath, body, func(a *answer) string {
		if a.status != live.status {
			return fmt.Sprintf("but here %d", a.status)
		}
		return ""
	})
}

// standsFor says which task a name means that nothing knows, if the settings have one for that.
func (t *Trial) standsFor(name string) (task string, models []string) {
	ranking := t.Config.Ranking()
	if ranking == nil {
		return "", nil
	}
	for i := range t.Config.Clients {
		if c := &t.Config.Clients[i]; c.AnyModel != "" && t.keys[c.Name] == t.anyKey() {
			task = c.AnyModel
		}
	}
	for id, rule := range ranking.Tasks {
		if id == task || slices.ContainsFunc(rule.Aliases, func(alias string) bool {
			start, wild := strings.CutSuffix(alias, "*")
			return alias == task && task != "" || wild && strings.HasPrefix(name, start)
		}) {
			return id, ranking.Rule(rule).Models
		}
	}
	return task, nil
}

// ranks asks with the highest rank as each client, and compares what is left of it.
func (t *Trial) ranks(ctx context.Context) {
	if t.Live == "" || !t.Config.UsesRank() && !t.Config.SendsRank() {
		return
	}
	for i := range t.Config.Clients {
		name := t.Config.Clients[i].Name
		if t.keys[name] == "" {
			continue
		}
		stage, err := t.rankOf(ctx, t.Stage, name)
		if err != nil {
			t.notef("the rank of %s: not compared, %v", name, err)
			continue
		}
		live, err := t.rankOf(ctx, t.Live, name)
		switch {
		case err != nil:
			t.notef("the rank of %s: not compared, the live one: %v", name, err)
		case stage != live:
			t.badf("the rank of %s: a 9 counts as %s, live as %s", name, stage, live)
		default:
			t.okf("the rank of %s: a 9 counts as %s as live", name, stage)
		}
	}
}

// rankOf returns the rank with which a request of the client that claims 9 is treated.
func (t *Trial) rankOf(ctx context.Context, base, name string) (string, error) {
	model, err := t.aModel(ctx)
	if err != nil {
		return "", err
	}
	body := chat(model)
	body["max_tokens"] = 1
	header := bearer(t.keys[name])
	for _, h := range t.Config.RankHeaders()[:1] {
		header.Set(h, "9")
	}
	a, err := t.ask(ctx, base+chatPath, header, body)
	if err != nil {
		return "", err
	}
	if rank := a.header.Get(constants.HeaderXOllaRank); rank != "" {
		return rank, nil
	}
	if a.status != http.StatusOK {
		return "", fmt.Errorf("a request for %s was answered with %d", model, a.status)
	}
	var said struct {
		Recent []struct {
			Rank *int   `json:"rank"`
			ID   string `json:"id"`
		} `json:"recent"`
	}
	// It is written down just after the answer has ended.
	for range 10 {
		if err = t.read(ctx, base+"/internal/stats/requests?recent=50", t.asReader(), &said); err != nil {
			return "", err
		}
		for _, r := range said.Recent {
			if r.ID == a.header.Get(constants.HeaderXOllaRequestID) && r.Rank != nil {
				return strconv.Itoa(*r.Rank), nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "", errors.New("its statistics do not say it")
}

// kinds tries the ways to ask: streamed, Anthropic, with a tool and with a picture.
func (t *Trial) kinds(ctx context.Context) {
	model, err := t.aModel(ctx)
	if err != nil {
		t.badf("%v", err)
		return
	}
	with := func(name string, value any) map[string]any {
		body := chat(model)
		body[name] = value
		return body
	}
	key := t.anyKey()
	t.try(ctx, "a streamed answer", key, chatPath, with("stream", true), inBody("[DONE]"))
	t.try(ctx, "the Anthropic API", key, messagesPath, chat(model), inBody(`"content"`))
	t.try(ctx, "the Anthropic API, streamed", key, messagesPath, with("stream", true), inBody("message_stop"))
	t.try(ctx, "a request with a tool", key, chatPath, with("tools", []any{map[string]any{
		"type": "function", "function": map[string]any{
			"name": "get_time", "description": "Says what time it is.",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}}), answered)
	// Whether the model can see depends on the model, so that only a fault of the gateway counts.
	picture := with("messages", []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "What colour is this?"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + blackSquare()}},
	}}})
	a, err := t.ask(ctx, t.Stage+chatPath, bearer(key), picture)
	switch {
	case err != nil:
		t.badf("a picture: %v", err)
	case a.status == http.StatusOK:
		t.okf("a picture")
	case a.header.Get(constants.HeaderXOllaEndpoint) != "" && a.status < http.StatusInternalServerError:
		t.notef("a picture: the host refuses it for %s with %d", model, a.status)
	default:
		t.badf("a picture: answered with %d", a.status)
	}
}

// blackSquare is larger than one pixel, which some models refuse.
func blackSquare() string {
	var data bytes.Buffer
	_ = png.Encode(&data, image.NewGray(image.Rect(0, 0, 64, 64))) // a buffer does not fail
	return base64.StdEncoding.EncodeToString(data.Bytes())
}

// eachHost says which hosts have not answered anything. That is no fault: where a request goes
// is the gateway's choice. trial.yaml can ask for one that has to come from a certain host.
func (t *Trial) eachHost(ctx context.Context) {
	hosts, err := t.status(ctx, t.Stage)
	if err != nil {
		t.badf("%v", err)
		return
	}
	for _, name := range slices.Sorted(maps.Keys(hosts)) {
		if h := hosts[name]; h.Status == healthy && !t.answered[name] {
			t.notef("%s has answered nothing in this trial. trial.yaml can name a request for it", name)
		}
	}
}

// Peers returns an error if a linked gateway is down or is being changed itself: while this one
// restarts, the other has to be there for everybody.
func (t *Trial) Peers(ctx context.Context) error {
	for i := range t.Config.Discovery.Static.Endpoints {
		e := &t.Config.Discovery.Static.Endpoints[i]
		if !e.Peer {
			continue
		}
		header := http.Header{}
		name, value, err := discovery.AuthHeader(e.Name, e.Auth)
		if err != nil {
			return err
		}
		if name != "" {
			header.Set(name, value)
		}
		var report domain.FleetReport
		if err = t.read(ctx, strings.TrimRight(e.URL, "/")+domain.FleetPath, header, &report); err != nil {
			return fmt.Errorf("the linked gateway %s is not well: %w", e.Name, err)
		}
		if report.Changing {
			return fmt.Errorf("the linked gateway %s is being changed itself right now", e.Name)
		}
		t.okf("the linked gateway %s is well", e.Name)
	}
	return nil
}
