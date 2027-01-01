// Package trial tries a Cholla that is about to go live: it compares it with the one that is
// live now and sends it one request of each kind. What to try comes from the config itself.
package trial

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	proxyconfig "github.com/thushan/olla/internal/adapter/proxy/config"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
)

const (
	// patience is for one answer: the host may be busy.
	patience = 2 * time.Minute

	chatPath      = "/olla/proxy/v1/chat/completions"
	modelsPath    = "/olla/proxy/v1/models"
	messagesPath  = "/olla/anthropic/v1/messages"
	endpointsPath = "/internal/status/endpoints"
	placesPath    = "/olla/places"
	catalogPath   = "/internal/status/models?catalogue=true"
)

// Trial is one run. The exported fields say what to try.
type Trial struct {
	Out    io.Writer
	Config *config.Config // of the one that is tried

	keys     map[string]string // by client, only those that can be read here
	answered map[string]bool
	Stage    string // its address
	Live     string // the address of the live one, or "" if there is none to compare with

	viewer string
	Local  Local
	loaded []string // models that are loaded somewhere now
	left   []string // what was not compared or tried
	faults int
	// settling is for the health checks and model lists of a gateway that has just started.
	settling time.Duration
	// freeWait is for a place at a host that is busy.
	freeWait time.Duration
	ownHost  bool // one that is no linked gateway is healthy, if there is any
}

// Local is what matters in one place only, from the file trial.yaml beside the config.
type Local struct {
	Requests []Extra `yaml:"requests"`
	// Accept lists parts of findings that are wanted, such as a difference that the settings are
	// meant to make. There is no way to accept everything.
	Accept []string `yaml:"accept"`
}

// Extra is a request to try, with the answer it must get.
type Extra struct {
	Client   string `yaml:"client"`   // whose key to use. Empty: the one that may use most hosts
	Model    string `yaml:"model"`    // as the program sends it
	Endpoint string `yaml:"endpoint"` // who has to answer. Empty: anybody
	Status   int    `yaml:"status"`   // 200 if not given
}

// ReadLocal reads the file, which may be missing. What it does not know is an error, since a
// check that is not made must not look like one that passed.
func ReadLocal(file string) (local Local, err error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return local, nil
	}
	if err != nil {
		return local, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err = decoder.Decode(&local); err != nil && !errors.Is(err, io.EOF) {
		return local, fmt.Errorf("%s: %w", file, err)
	}
	return local, nil
}

// Prepare reads the keys. It has to be called first.
func (t *Trial) Prepare() {
	t.keys, t.answered = map[string]string{}, map[string]bool{}
	for i := range t.Config.Clients {
		c := &t.Config.Clients[i]
		if key := secret(c.Key, c.KeyFile); key != "" {
			t.keys[c.Name] = key
		}
	}
	t.viewer = secret("", t.Config.Dashboard.ViewerKeyFile)
	t.settling = cmp.Or(t.settling, 45*time.Second)
	t.freeWait = cmp.Or(t.freeWait, 30*time.Second)
}

func secret(value, file string) string {
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return ""
		}
		value = string(data)
	}
	return strings.TrimSpace(os.ExpandEnv(value))
}

func (t *Trial) sayf(kind, format string, args ...any) {
	fmt.Fprintf(t.Out, "%-4s  %s\n", kind, fmt.Sprintf(format, args...))
}
func (t *Trial) okf(format string, args ...any)   { t.sayf("ok", format, args...) }
func (t *Trial) notef(format string, args ...any) { t.sayf("note", format, args...) }
func (t *Trial) accepted(text string) bool {
	return slices.ContainsFunc(t.Local.Accept, func(part string) bool { return part != "" && strings.Contains(text, part) })
}

func (t *Trial) badf(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if t.accepted(text) {
		t.sayf("note", "accepted in trial.yaml: %s", text)
		return
	}
	t.faults++
	t.sayf("BAD", "%s", text)
}

// verdict reports a check by the list of what is wrong, each by itself, since accepting one must
// not hide another.
func (t *Trial) verdict(what string, wrong []string) {
	if len(wrong) == 0 {
		t.okf("%s", what)
	}
	for _, text := range wrong {
		t.badf("%s", text)
	}
}

// leftOut notes a check that was not made, for the end of the run.
func (t *Trial) leftOut(text string) {
	if !slices.Contains(t.left, text) {
		t.left = append(t.left, text)
	}
}

type answer struct {
	header http.Header
	body   []byte
	status int
}

// client asks directly: a proxy from the environment has no place in between.
var client = &http.Client{
	Transport:     &http.Transport{},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// ask sends one request, a GET without a body. Neither keys nor the text of an answer are ever
// printed.
func (t *Trial) ask(ctx context.Context, url string, header http.Header, body any) (*answer, error) {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	method, data := http.MethodGet, []byte(nil)
	if body != nil {
		method = http.MethodPost
		var err error
		if data, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if header != nil {
		req.Header = header.Clone()
	}
	if body != nil {
		req.Header.Set(constants.HeaderContentType, constants.ContentTypeJSON)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(resp.Body)
	if host := resp.Header.Get(constants.HeaderXOllaEndpoint); host != "" && resp.StatusCode == http.StatusOK {
		t.answered[host] = true
	}
	return &answer{header: resp.Header, body: data, status: resp.StatusCode}, err
}

func bearer(key string) http.Header {
	h := http.Header{}
	if key != "" {
		h.Set(constants.AuthHeaderAuthorization, constants.AuthSchemeBearer+key)
	}
	return h
}

// asReader is who may see the most of the status: a dashboard visitor, else a client.
func (t *Trial) asReader() http.Header {
	if t.viewer == "" {
		return bearer(t.anyKey())
	}
	h := http.Header{}
	h.Set(constants.HeaderXOllaViewerKey, t.viewer)
	return h
}

// anyKey is the key of the client that may use the most hosts.
func (t *Trial) anyKey() string {
	best, hosts := "", -1
	for i := range t.Config.Clients {
		c := &t.Config.Clients[i]
		n := len(c.Keychain)
		if c.MayUseAll() {
			n += len(t.Config.Discovery.Static.Endpoints)
		}
		if t.keys[c.Name] != "" && n > hosts {
			best, hosts = t.keys[c.Name], n
		}
	}
	return best
}

func chat(model string) map[string]any {
	return map[string]any{
		"model": model, "max_tokens": 16,
		"messages": []any{map[string]any{"role": "user", "content": "Say OK."}},
	}
}

// Run tries everything and returns how many faults it found.
func (t *Trial) Run(ctx context.Context) int {
	t.hosts(ctx)
	if _, err := t.aModel(); err != nil {
		t.badf("%v", err)
		t.sum()
		return max(1, t.faults) // without an answer all the rest would fail for the same reason
	}
	t.access(ctx)
	t.pages(ctx)
	t.names(ctx)
	t.kinds(ctx)
	t.ranks(ctx)
	t.extras(ctx)
	t.eachHost(ctx)
	t.sum()
	return t.faults
}

// sum says last what the result rests on.
func (t *Trial) sum() {
	if t.Live != "" {
		t.sayf("sum", "compared with %s: the hosts with their models and clients, the names with places and contexts, the ranks, and who may see what", t.Live)
	}
	for _, text := range t.left {
		t.sayf("sum", "NOT compared or tried: %s", text)
	}
	if len(t.left) == 0 {
		t.sayf("sum", "nothing was left out")
	}
}

// One sends a single small request and returns nil if a host has answered it. An error that wraps
// ErrHosts is no fault of this program.
func (t *Trial) One(ctx context.Context) error {
	if err := t.findLoaded(ctx); err != nil {
		return err
	}
	// A linked gateway would answer too, and hide that no host can be reached from here.
	if !t.ownHost {
		return errors.New("none of its own hosts is healthy")
	}
	model, err := t.aModel()
	if err != nil {
		return err
	}
	// One that is free answers sooner.
	wait := t.freeWait
	t.freeWait = 0
	if free, busy := t.freeModel(ctx, t.Stage, t.anyKey()); busy == nil {
		model = free
	}
	t.freeWait = wait
	began := time.Now()
	a, err := t.ask(ctx, t.Stage+chatPath, bearer(t.anyKey()), chat(model))
	took := time.Since(began)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: a request for %s has waited for an answer all the time", ErrHosts, model)
	case err != nil:
		return err
	case a.status == http.StatusOK:
		return nil
	}
	err = fmt.Errorf("a request for %s was answered with %d", model, a.status)
	// A host's own refusal has its name, and "not now" has a time to come back.
	if a.header.Get(constants.HeaderXOllaEndpoint) != "" || a.status == http.StatusTooManyRequests ||
		a.status == http.StatusServiceUnavailable && a.header.Get("Retry-After") != "" ||
		a.status >= http.StatusInternalServerError && took >= cmp.Or(t.Config.Proxy.ResponseHeaderTimeout, proxyconfig.DefaultResponseHeaderTimeout) {
		// The last is a host that took the request and has not begun its answer in time.
		return fmt.Errorf("%w: %w", ErrHosts, err)
	}
	return err
}

// ErrHosts is why there is no answer if it is the hosts, and not this program.
var ErrHosts = errors.New("the hosts")

// aModel is one that answers at once. No host is made to load one for a trial, and none is
// guessed, since a wrong guess would do just that.
func (t *Trial) aModel() (string, error) {
	if len(t.loaded) == 0 {
		return "", fmt.Errorf("%w: none says that it has a model loaded, so no real answer can be checked, and a trial makes no host load one. Load a model first", ErrHosts)
	}
	return t.loaded[0], nil
}

// Loaded returns an error if the instance at t.Stage says that no host has a model loaded. If it does
// not say anything, neither does this, nor if it has none of the hosts here, as one that was only
// installed.
func (t *Trial) Loaded(ctx context.Context) error {
	hosts, err := t.status(ctx, t.Stage)
	if err != nil || t.findLoaded(ctx) != nil {
		return nil //nolint:nilerr // there is another check for whether it works
	}
	if !slices.ContainsFunc(t.Config.Discovery.Static.Endpoints, func(e config.EndpointConfig) bool { _, ok := hosts[e.Name]; return ok }) {
		return nil
	}
	_, err = t.aModel()
	return err
}

func (t *Trial) extras(ctx context.Context) {
	for _, e := range t.Local.Requests {
		want, key := cmp.Or(e.Status, http.StatusOK), t.anyKey()
		if e.Client != "" {
			if key = t.keys[e.Client]; key == "" {
				t.badf("trial.yaml: no key of client %s can be read here", e.Client)
				continue
			}
		}
		t.try(ctx, fmt.Sprintf("trial.yaml: %s as %q", e.Model, e.Client), key, chatPath, chat(e.Model), func(a *answer) string {
			from := a.header.Get(constants.HeaderXOllaEndpoint)
			if a.status != want || e.Endpoint != "" && from != e.Endpoint {
				hint := ""
				if a.status == http.StatusServiceUnavailable {
					hint = ". It may not be loaded there, and a trial makes no host load a model"
				}
				return fmt.Sprintf("%d from %q, wanted %d from %q%s", a.status, from, want, e.Endpoint, hint)
			}
			return ""
		})
	}
}

// try sends a request. wrong says what is wrong with the answer, or nothing.
func (t *Trial) try(ctx context.Context, what, key, path string, body any, wrong func(*answer) string) {
	a, err := t.ask(ctx, t.Stage+path, bearer(key), body)
	if err != nil {
		t.badf("%s: %v", what, err)
		return
	}
	if fault := wrong(a); fault != "" {
		t.badf("%s: %s", what, fault)
		return
	}
	if host := a.header.Get(constants.HeaderXOllaEndpoint); host != "" {
		what += ", by " + host
	}
	t.okf("%s", what)
}

func answered(a *answer) string {
	if a.status != http.StatusOK {
		return fmt.Sprintf("answered with %d", a.status)
	}
	return ""
}

// inBody is for an answer that must have text in it.
func inBody(text string) func(*answer) string {
	return func(a *answer) string {
		if fault := answered(a); fault != "" {
			return fault
		}
		if !bytes.Contains(a.body, []byte(text)) {
			return "the answer has no " + text
		}
		return ""
	}
}
