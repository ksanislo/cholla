package trial

import (
	"bytes"
	"cmp"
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
	URL          string `json:"url"` // without any key of its own, as the status says it
	Status       string `json:"status"`
	LoadedModels []struct {
		Model string `json:"model"`
	} `json:"loaded_models"`
	Hosts      []host `json:"hosts"` // behind a linked gateway
	ModelCount int    `json:"model_count"`
	Peer       bool   `json:"peer"`
}

const healthy = "healthy"

// read gets JSON as the one who may see the most.
func (t *Trial) read(ctx context.Context, url string, header http.Header, into any) error {
	a, err := t.ask(ctx, url, header, nil)
	if err != nil {
		return err
	}
	return decode(a, url, into)
}

func decode(a *answer, url string, into any) error {
	if a.status != http.StatusOK {
		return fmt.Errorf("%s answers %d", url, a.status)
	}
	if err := json.Unmarshal(a.body, into); err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	return nil
}

// findLoaded notes what answers at once. Names are in lower case, as hosts differ in them.
func (t *Trial) findLoaded(ctx context.Context) error {
	hosts, err := t.status(ctx, t.Stage)
	if err != nil {
		return err
	}
	// What a linked gateway has is not always for this one to use, but without hosts of its own
	// there is nothing else.
	own := slices.ContainsFunc(t.Config.Discovery.Static.Endpoints, func(e config.EndpointConfig) bool { return !e.Peer })
	found := map[string]bool{}
	t.ownHost = !own
	for _, h := range hosts {
		if h.Status != healthy || h.Peer && own {
			continue
		}
		t.ownHost = true
		for _, m := range h.LoadedModels {
			found[strings.ToLower(m.Model)] = true
		}
		for _, behind := range h.Hosts {
			for _, m := range behind.LoadedModels {
				found[strings.ToLower(m.Model)] = true
			}
		}
	}
	t.loaded = slices.Sorted(maps.Keys(found))
	return nil
}

// hosts compares hosts, models, clients, names, places and contexts with the live one. The new
// one may need a while until it knows them.
func (t *Trial) hosts(ctx context.Context) {
	var c *comparison
	for end := time.Now().Add(t.settling); ; {
		c = t.compare(ctx)
		known := t.findLoaded(ctx) == nil && len(t.loaded) > 0 // that comes after the health
		if known && !slices.ContainsFunc(c.wrong, func(text string) bool { return !t.accepted(text) }) || time.Now().After(end) || ctx.Err() != nil {
			break
		}
		time.Sleep(time.Second)
	}
	if t.Live == "" {
		t.verdict("the hosts are healthy", c.wrong)
		t.leftOut("everything: there is no live one")
	} else {
		t.verdict("hosts, clients, models, names, places and contexts are as live", c.wrong)
	}
	for _, text := range c.notes {
		t.notef("%s", text)
	}
	for _, text := range c.left {
		t.leftOut(text)
	}
	if err := t.findLoaded(ctx); err != nil {
		t.badf("%v", err)
	}
}

// ranks asks with the highest rank as each client, and compares what is left of it.
func (t *Trial) ranks(ctx context.Context) {
	if t.Live == "" {
		return
	}
	for i := range t.Config.Clients {
		name := t.Config.Clients[i].Name
		if t.keys[name] == "" {
			t.leftOut("the rank of " + name + ": its key cannot be read here")
			continue
		}
		stage, err := t.rankOf(ctx, t.Stage, name)
		live, liveErr := t.rankOf(ctx, t.Live, name)
		switch {
		case err != nil && liveErr != nil && err.Error() == liveErr.Error() && !errors.Is(err, errBusy):
			t.leftOut(fmt.Sprintf("the rank of %s: %v, and the live one the same", name, err))
		case err != nil:
			t.badf("the rank of %s: %v", name, err)
		case errors.Is(liveErr, errBusy) && t.liveHasNoHost(ctx):
			t.leftOut("the rank of " + name + ": the live one has no host that works")
		case liveErr != nil:
			t.badf("the rank of %s: cannot be compared, the live one: %v", name, liveErr)
		case stage != live:
			t.badf("the rank of %s: a 9 counts as %s, live as %s", name, stage, live)
		case stage == noRank:
			t.leftOut("the rank of " + name + ": ranks are not in use")
		default:
			t.okf("the rank of %s: a 9 counts as %s as live", name, stage)
		}
	}
}

// noRank is the rank where none is told.
const noRank = "none"

// rankOf returns the rank with which a request of the client that claims 9 is treated.
func (t *Trial) rankOf(ctx context.Context, base, name string) (string, error) {
	model, err := t.freeModel(ctx, base, t.keys[name])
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
	if a.status != http.StatusOK {
		return "", fmt.Errorf("a request for %s was answered with %d", model, a.status)
	}
	if rank := a.header.Get(constants.HeaderXOllaRank); rank != "" {
		return rank, nil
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
			if r.ID == "" || r.ID != a.header.Get(constants.HeaderXOllaRequestID) {
				continue
			}
			if r.Rank == nil {
				return noRank, nil
			}
			return strconv.Itoa(*r.Rank), nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return "", errors.New("the statistics do not have the request")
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

// liveHasNoHost reports whether the live one says that none works, as one does that was only installed.
func (t *Trial) liveHasNoHost(ctx context.Context) bool {
	hosts, err := t.status(ctx, t.Live)
	if err != nil {
		return false
	}
	for _, h := range hosts {
		if h.Status == healthy {
			return false
		}
	}
	return true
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
		t.leftOut("without a key that can be read here, so not tried: " + strings.Join(untried, ", "))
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
		t.asLive(ctx, path+" without a right", path, outsider(nil))
		t.asLive(ctx, path+" with a wrong viewer key", path, outsider(stranger))
	}
}

// outsider says that a request came through a proxy. Both gateways read that as a caller from
// outside, whatever address the connection came from, and refuse it: see util.ViaProxy, which the
// access policy and the trusted networks both ask. It opens nothing, it only refuses.
//
// It is needed because the staged one listens on 127.0.0.1, where every caller counts as one of the
// machine, while the live one may be asked over the network, where none does. Without this a page
// that is closed from outside looks like a fault of the new one.
func outsider(h http.Header) http.Header {
	out := h.Clone()
	if out == nil {
		out = http.Header{}
	}
	// "Forwarded" and not "X-Forwarded-For", which a rate limit may take for the address of the
	// caller and so answer differently for the two.
	out.Set("Forwarded", "for=203.0.113.7")
	return out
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
		// A staged one that lets a stranger in is a fault when the live one refuses, since a
		// release that opens the dashboard must not pass the gate. An old version that does not
		// read the header at all is then flagged too, which is the false alarm that is taken on
		// purpose: it is better than an open dashboard.
		t.badf("%s: %d, live %d", what, a.status, l.status)
	case a.status == http.StatusOK:
		// Both let a stranger in, so there is nothing to compare, and it is no fault of the new
		// one alone. It is said and left out, never ok.
		t.leftOut(what + ": NOT compared, a request from outside is let in by both")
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
			t.leftOut(name + ": not tried, no model for it is loaded")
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
	stands, models := t.standsFor(unknown)
	if stands != "" && !usable(models) {
		t.leftOut("an unknown name: not tried, it stands for " + stands + ", and no model for that is loaded")
		return
	}
	body := chat(unknown)
	why := ""
	if t.Live != "" {
		why = t.liveMayLoad(ctx)
	}
	if t.Live == "" || why != "" {
		t.try(ctx, "an unknown name", t.anyKey(), chatPath, body, func(a *answer) string {
			if a.status >= http.StatusInternalServerError {
				return answered(a)
			}
			return ""
		})
		if why != "" {
			t.leftOut("an unknown name: the live one was not asked, " + why)
		}
		return
	}
	live, err := t.ask(ctx, t.Live+chatPath, bearer(t.anyKey()), body)
	if err != nil {
		t.badf("an unknown name: the live one: %v", err)
		return
	}
	if live.status == http.StatusUnauthorized || live.status >= http.StatusInternalServerError {
		t.leftOut(fmt.Sprintf("an unknown name: the live one answers %d with this key", live.status))
		return
	}
	t.try(ctx, fmt.Sprintf("an unknown name: %d as live", live.status), t.anyKey(), chatPath, body, func(a *answer) string {
		if a.status != live.status {
			return fmt.Sprintf("but here %d", a.status)
		}
		return ""
	})
}

// standsFor says what a name means that nothing knows, if the settings have something for that, and
// which models would do for it.
func (t *Trial) standsFor(name string) (task string, models []string) {
	if task, models = t.taskFor(name); task != "" {
		return task, models
	}
	return t.defaultModel()
}

// defaultModel is what the settings say about names that nothing knows, as the gateway reads it.
func (t *Trial) defaultModel() (name string, models []string) {
	name = cmp.Or(t.Config.DefaultModel, config.DefaultModelName)
	if ranking := t.Config.Ranking(); ranking != nil {
		for id, rule := range ranking.Tasks {
			if slices.ContainsFunc(append([]string{id}, rule.Aliases...), func(n string) bool { return strings.EqualFold(n, name) }) {
				return id, ranking.Rule(rule).Models
			}
		}
	}
	for alias, means := range t.Config.ModelAliases {
		if strings.EqualFold(alias, name) {
			return alias, means
		}
	}
	return t.Config.DefaultModel, []string{t.Config.DefaultModel}
}

func (t *Trial) taskFor(name string) (task string, models []string) {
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

// kinds tries the ways to ask: streamed, Anthropic, with a tool and with a picture.
func (t *Trial) kinds(ctx context.Context) {
	model, err := t.aModel()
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
