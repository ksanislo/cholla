package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/security"
	"github.com/thushan/olla/internal/app/services"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/logger"
)

const (
	aliceKey = "alice-key-0123456789"
	bobKey   = "bob-key-0123456789ab"
	newKey   = "new-key-0123456789ab"
)

// host is a backend that knows its own token and complains about any other.
type host struct {
	*httptest.Server
	token   string
	foreign atomic.Int64
	served  atomic.Int64
	gate    chan struct{} // answers end when it is closed
	slow    atomic.Bool   // to tell its models and its health
}

func newHost(t *testing.T, token string) *host {
	t.Helper()
	h := &host{token: token, gate: make(chan struct{})}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+h.token {
			h.foreign.Add(1)
			http.Error(w, "wrong token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			if h.slow.Load() {
				time.Sleep(600 * time.Millisecond)
			}
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"m","object":"model"}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		h.served.Add(1)
		if !bytes.Contains(body, []byte("hold")) {
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"begun\"}}]}\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-h.gate:
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *host) endpoint(name string, more ...string) string {
	return fmt.Sprintf(`
      - {name: %s, url: "%s", type: openai-compatible, check_interval: 1s, check_timeout: 900ms, auth: {type: bearer, token: "%s"}%s}`,
		name, h.URL, h.token, strings.Join(append([]string{""}, more...), ", "))
}

// gateway is a whole running Olla in this process, with its config in a file.
type gateway struct {
	t      *testing.T
	file   string
	url    string
	port   int
	logs   *lockedBuffer
	ranked bool // whether there is a model ranking file
	svc    *services.HTTPService
	client *http.Client
}

type lockedBuffer struct {
	bytes.Buffer
	mu sync.Mutex
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

func (g *gateway) text(clients, endpoints, more string) string {
	if endpoints == "" {
		endpoints = " []"
	}
	if g.ranked {
		more += "}\nmodel_ranking_file: ranking.yaml\nquality: {"
	}
	return fmt.Sprintf(`
dashboard: {enabled: true}
server: {host: 127.0.0.1, port: %d, shutdown_timeout: 2s, rate_limits: {global_requests_per_minute: 0, per_ip_requests_per_minute: 0, health_requests_per_minute: 0}%s}
proxy: {engine: olla, load_balancer: priority, queue: {enabled: true, max_wait: 30s}, sticky_sessions: {enabled: true}}
discovery:
  type: static
  model_discovery: {enabled: true, interval: 1m, timeout: 5s}
  static:
    endpoints:%s
clients:%s
`, g.port, more, endpoints, clients)
}

// write replaces the file at once, as an editor does.
func (g *gateway) write(text string) {
	g.t.Helper()
	require.NoError(g.t, os.WriteFile(g.file+".new", []byte(text), 0o600))
	require.NoError(g.t, os.Rename(g.file+".new", g.file))
}

// rank replaces the model ranking file.
func (g *gateway) rank(text string) {
	g.t.Helper()
	file := filepath.Join(filepath.Dir(g.file), "ranking.yaml")
	require.NoError(g.t, os.WriteFile(file+".new", []byte(text), 0o600))
	require.NoError(g.t, os.Rename(file+".new", file))
}

// apply puts text in force without waiting for the watch to see it.
func (g *gateway) apply(text string) error {
	next, err := config.Parse([]byte(text), g.file)
	if err != nil {
		return err
	}
	return g.svc.Members().Apply(context.Background(), func(config.Members) (config.Members, error) { return next.Members(), nil })
}

func startGateway(t *testing.T, clients, endpoints string, ranking ...string) *gateway {
	t.Helper()
	port, err := freePort(t.Context())
	require.NoError(t, err)
	g := &gateway{
		t: t, port: port, url: fmt.Sprintf("http://127.0.0.1:%d", port), file: filepath.Join(t.TempDir(), "olla.yaml"),
		logs: &lockedBuffer{}, client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 32}},
	}
	if g.ranked = len(ranking) > 0; g.ranked {
		g.rank(ranking[0])
	}
	g.write(g.text(clients, endpoints, ""))
	cfg, err := config.Load(g.file)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	log := logger.NewPlainStyledLogger(slog.New(slog.NewTextHandler(g.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	manager, err := CreateAndStartServiceManager(ctx, cfg, log)
	require.NoError(t, err)
	g.svc, err = manager.GetRegistry().GetHTTP()
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		stop, done := context.WithTimeout(t.Context(), 5*time.Second)
		defer done()
		_ = manager.Stop(stop)
		g.client.CloseIdleConnections()
		for _, secret := range []string{aliceKey, bobKey, newKey, "token-one", "token-two", "token-three"} {
			if strings.Contains(g.logs.String(), secret) {
				t.Errorf("the log has the secret %q", secret)
			}
		}
	})
	return g
}

// freePort stays below the ports that systems hand out by themselves. One of those could be taken
// for an outgoing connection of another test before the gateway listens.
func freePort(ctx context.Context) (int, error) {
	var err error
	for range 50 {
		port := 11000 + rand.IntN(7000)
		var listener net.Listener
		if listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			return port, listener.Close()
		}
	}
	return 0, err
}

// ask sends one chat and returns the status and the name of the host.
func (g *gateway) ask(key, text string) (status int, name string, body string) {
	resp, err := g.open(key, text)
	if err != nil {
		return 0, "", err.Error()
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("X-Olla-Endpoint"), string(data)
}

func (g *gateway) open(key, text string) (*http.Response, error) { return g.openModel(key, "m", text) }

func (g *gateway) openModel(key, model, text string) (*http.Response, error) {
	body := fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":%q}]}`, model, strings.Contains(text, "hold"), text)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, g.url+"/olla/proxy/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return g.client.Do(req)
}

func (g *gateway) eventually(what string, ok func() bool) {
	g.t.Helper()
	require.Eventually(g.t, ok, 20*time.Second, 25*time.Millisecond, what)
}

func (g *gateway) answers(key, name string) {
	g.t.Helper()
	g.eventually("an answer from "+name, func() bool {
		status, got, _ := g.ask(key, "hello "+time.Now().String())
		return status == http.StatusOK && got == name
	})
}

func (g *gateway) status() (state struct {
	Config struct {
		Error        string   `json:"error"`
		NeedsRestart []string `json:"needs_restart"`
	} `json:"config"`
	Ranking struct {
		Error string `json:"error"`
	} `json:"model_ranking"`
}) {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, g.url+"/internal/status/endpoints", http.NoBody)
	resp, err := g.client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		_ = json.NewDecoder(resp.Body).Decode(&state)
	}
	return state
}

func (g *gateway) configError() string { return g.status().Config.Error }

func clientEntry(name, key, more string, endpoints ...string) string {
	chain := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		chain = append(chain, endpoint+": {shared: true}")
	}
	return fmt.Sprintf("\n  - {name: %s, key: %q%s, keychain: {%s}}", name, key, more, strings.Join(chain, ", "))
}

// A changed file is taken over by the watch: a new key works, the old one does not, an answer
// that is running goes on, and one that waits is refused with its client.
func TestLive_KeysFromTheFile(t *testing.T) {
	t.Parallel()
	one := newHost(t, "token-one")
	host := one.endpoint("one", "max_active: 1")
	g := startGateway(t, clientEntry("alice", aliceKey, "", "one")+clientEntry("bob", bobKey, "", "one"), host)
	g.answers(aliceKey, "one")

	running, err := g.open(aliceKey, "hold on")
	require.NoError(t, err)
	defer running.Body.Close()
	require.Equal(t, http.StatusOK, running.StatusCode)
	waiting := make(chan int, 1)
	go func() {
		status, _, _ := g.ask(bobKey, "me too")
		waiting <- status
	}()
	g.eventually("bob waits", func() bool { return strings.Contains(g.queue(""), `"waiting":1`) })

	// Alice gets another key, by its hash, and Bob is gone.
	g.write(g.text(fmt.Sprintf("\n  - {name: alice, key_hash: %q, keychain: {one: {shared: true}}}", security.HashClientKey(newKey)), host, ""))
	select {
	case status := <-waiting:
		require.Equal(t, http.StatusUnauthorized, status, "who waits with a removed key")
	case <-time.After(20 * time.Second):
		t.Fatal("bob still waits")
	}
	for _, key := range []string{aliceKey, bobKey, ""} {
		status, _, _ := g.ask(key, "again")
		require.Equal(t, http.StatusUnauthorized, status)
	}
	require.Contains(t, g.queue(newKey), `"running":1`, "the running answer still counts for alice")
	close(one.gate)
	rest, err := io.ReadAll(running.Body)
	require.NoError(t, err)
	require.Contains(t, string(rest), "[DONE]")
	g.answers(newKey, "one")
	require.Zero(t, one.foreign.Load())
}

func (g *gateway) queue(key string) string {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, g.url+"/internal/stats/queue", http.NoBody)
	if key != "" { // without one it is what the dashboard shows
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return string(data)
}

// With a file that has a fault nothing at all changes, and the status says what is wrong
// without giving any key away.
func TestLive_FaultyFiles(t *testing.T) {
	t.Parallel()
	one := newHost(t, "token-one")
	clients, host := clientEntry("alice", aliceKey, "", "one"), one.endpoint("one")
	g := startGateway(t, clients, host)
	g.answers(aliceKey, "one")
	good := g.text(clients, host, "")
	bob := clientEntry("bob", bobKey, "", "one")
	for want, text := range map[string]string{
		"failed to parse":        good + "\n  - {name: [",
		"no clients any more":    g.text(" []", host, ""),
		"at least 16":            g.text(clients+bob+clientEntry("carl", "tiny", "", "one"), host, ""),
		"nowhere":                g.text(clients+bob+clientEntry("carl", newKey, "", "nowhere"), host, ""),
		"key":                    g.text(clients+bob+clientEntry("carl", aliceKey, "", "one"), host, ""),
		"no existing directory":  g.text(clients+bob+"\n  - {name: carl, key_file: /nonexistent/missing.key, keychain: {one: {shared: true}}}", host, ""),
		"two":                    g.text(clients+bob, host+strings.Replace(host, "name: one", "name: two, priority: -1", 1), ""),
		"is empty":               "\n",
		"cannot read the config": "",
	} {
		if text == "" {
			require.NoError(t, os.Remove(g.file))
		} else {
			g.write(text)
		}
		g.eventually(want, func() bool { return strings.Contains(g.configError(), want) })
		require.NotContains(t, g.configError(), filepath.Dir(g.file), "the status has no paths")
		require.NotContains(t, g.configError(), "/nonexistent")
		status, _, _ := g.ask(bobKey, "hello")
		require.Equal(t, http.StatusUnauthorized, status, want)
		status, _, _ = g.ask(aliceKey, "hello")
		require.Equal(t, http.StatusOK, status, want)
		for _, secret := range []string{aliceKey, bobKey, newKey, "tiny"} {
			require.NotContains(t, g.configError(), secret)
		}
	}
	g.write(strings.Replace(g.text(clients+bob, host, ", read_timeout: 77s"), "max_wait: 30s", "max_wait: 31s", 1))
	g.answers(bobKey, "one")
	g.eventually("the status is right again", func() bool { return g.configError() == "" })
	require.Equal(t, []string{"proxy.queue.max_wait", "server.read_timeout"}, g.status().Config.NeedsRestart)
	require.Contains(t, g.logs.String(), "need a restart")
}

// A broken ranking file must not keep a key from being withdrawn. The last good ranking stays,
// and a client that needs a better one gets in once there is one.
func TestLive_BrokenRanking(t *testing.T) {
	t.Parallel()
	one := newHost(t, "token-one")
	alice, bob := clientEntry("alice", aliceKey, ", any_model: any", "one"), clientEntry("bob", bobKey, "", "one")
	const good = "ranking: [m]\ntasks: {any: m"
	g := startGateway(t, alice+bob, one.endpoint("one"), good+"}\n")
	g.answers(aliceKey, "one")
	g.answers(bobKey, "one")

	g.rank("ranking: [m\n")
	g.eventually("the ranking's error", func() bool { return g.status().Ranking.Error != "" })
	g.write(g.text(alice, one.endpoint("one"), ""))
	g.eventually("bob is out", func() bool {
		status, _, _ := g.ask(bobKey, "hello")
		return status == http.StatusUnauthorized
	})
	require.Empty(t, g.configError())
	require.NotEmpty(t, g.status().Ranking.Error)
	require.NoError(t, os.Remove(filepath.Join(filepath.Dir(g.file), "ranking.yaml")))
	g.eventually("the lost ranking file", func() bool { return strings.Contains(g.status().Ranking.Error, "open ranking.yaml: no such file") })
	require.Contains(t, g.logs.String(), "open "+filepath.Dir(g.file), "the log has the path")
	g.answers(aliceKey, "one")
	_, err := config.Load(g.file)
	require.Error(t, err, "at the start it is an error as before")

	// This one's task is neither in the ranking in force nor in the broken file.
	carl := clientEntry("carl", newKey, ", any_model: later", "one")
	g.write(g.text(alice+carl, one.endpoint("one"), ""))
	g.eventually("the missing task", func() bool { return strings.Contains(g.configError(), `there is no "later"`) })
	status, _, _ := g.ask(newKey, "hello")
	require.Equal(t, http.StatusUnauthorized, status)
	g.answers(aliceKey, "one")
	g.rank(good + ", later: m}\n")
	g.answers(newKey, "one")
	g.eventually("no errors any more", func() bool { return g.configError() == "" && g.status().Ranking.Error == "" })
}

// Olla starts without any host, and gets one, loses it and gets another under the same name.
func TestLive_EmptyFleet(t *testing.T) {
	one, two := newHost(t, "token-one"), newHost(t, "token-two")
	nobody := "\n  - {name: alice, key: \"" + aliceKey + "\", keychain: {}}"
	alice := clientEntry("alice", aliceKey, "", "gpu")
	g := startGateway(t, nobody, "")
	status, _, _ := g.ask(aliceKey, "hello")
	require.GreaterOrEqual(t, status, 400)
	require.NoError(t, g.apply(g.text(alice, one.endpoint("gpu"), "")))
	g.answers(aliceKey, "gpu")
	require.Positive(t, one.served.Load())
	require.NoError(t, g.apply(g.text(nobody, "", "")))
	status, _, _ = g.ask(aliceKey, "hello")
	require.GreaterOrEqual(t, status, 400)
	before := one.served.Load()
	require.NoError(t, g.apply(g.text(alice, two.endpoint("gpu"), "")))
	g.answers(aliceKey, "gpu")
	require.Equal(t, before, one.served.Load())
	require.Zero(t, one.foreign.Load()+two.foreign.Load())
}

// A host under another name is asked anew. Until it has answered, a model that it had gets a
// 503 that tells the client to come back, and one that it never had a 404 as always.
func TestLive_RenamedHost(t *testing.T) {
	one := newHost(t, "token-one")
	g := startGateway(t, clientEntry("alice", aliceKey, "", "old"), one.endpoint("old"))
	g.answers(aliceKey, "old")
	change := func(text string) {
		g.write(text) // as well, or the watch goes back to the file before this test is over
		require.NoError(t, g.apply(text))
	}
	code := func(key, model string) (int, string) {
		resp, err := g.openModel(key, model, "hello")
		require.NoError(t, err)
		defer resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Retry-After")
	}
	one.slow.Store(true)
	other := newHost(t, "token-two")
	change(g.text(clientEntry("alice", aliceKey, "", "new")+clientEntry("bob", bobKey, ""), one.endpoint("new"), ""))
	status, again := code(aliceKey, "m")
	require.Equal(t, http.StatusOK, status, "it waits until the host has been asked")
	require.Empty(t, again)
	status, _ = code(aliceKey, "never-heard-of")
	require.Equal(t, http.StatusNotFound, status)
	status, _ = code(bobKey, "m")
	require.NotEqual(t, http.StatusOK, status)
	g.answers(aliceKey, "new")
	status, _ = code(aliceKey, "never-heard-of")
	require.Equal(t, http.StatusNotFound, status)

	// One at a new address may have anything, but only until it has been asked.
	other.slow.Store(true)
	change(g.text(clientEntry("alice", aliceKey, "", "new", "other"), one.endpoint("new")+other.endpoint("other"), ""))
	status, again = code(aliceKey, "only-there")
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.NotEmpty(t, again)
	g.eventually("the new host has been asked", func() bool {
		status, _ = code(aliceKey, "only-there")
		return status == http.StatusNotFound
	})
}

// Whatever is wrong with a key, and wherever somebody put it, no error repeats it.
func TestLive_ErrorsRepeatNoValue(t *testing.T) {
	const marker = "MARKER0123456789abcdef"
	one := newHost(t, "token-one")
	good, host := clientEntry("alice", aliceKey, "", "one"), one.endpoint("one")
	g := startGateway(t, good, host)
	client := func(rest string) string { return g.text(good+"\n  - {name: bob, "+rest+"}", host, "") }
	at := func(rest string) string {
		return g.text(good, host+fmt.Sprintf(`
      - {name: two, url: "http://127.0.0.1:9", type: openai-compatible, %s}`, rest), "")
	}
	for name, text := range map[string]string{
		"alias":              client("key: *" + marker),
		"anchor":             client("key: &" + marker),
		"tag":                client("key: !!int " + marker),
		"own tag":            client("key: !" + marker + " {}"),
		"twice":              client(marker + ": 1, " + marker + ": 2"),
		"wrong kind":         client("max_concurrent: " + marker),
		"with a backtick":    client("max_concurrent: \"`" + marker + "`" + marker + "\""),
		"list":               client("key: [" + marker + "]"),
		"no space":           client("key:" + marker),
		"as a setting":       client(marker + ": x"),
		"open quote":         client("key: \"" + marker),
		"percent":            client("key: %" + marker),
		"at":                 client("key: @" + marker),
		"variable":           client("key: \"${" + marker + "}\""),
		"space in it":        client("key: \"" + marker + " " + marker + "\""),
		"key_hash":           client("key_hash: " + marker),
		"key_hash, half":     client("key_hash: sha256:" + marker),
		"key_file":           client("key_file: " + marker),
		"key_file, absolute": client("key_file: /" + marker),
		"key_file, deeper":   client("key_file: /" + marker + "/" + marker),
		"network":            client("trusted_networks: [" + marker + "]"),
		"key and key_file":   client("key: " + marker + ", key_file: " + marker),
		"keychain, no space": client("key: " + newKey + ", keychain: {one:" + marker + "}"),
		"keychain, no map":   client("key: " + newKey + ", keychain: {one: " + marker + "}"),
		"keychain variable":  client("key: " + newKey + ", keychain: {one: {key: \"${" + marker + "}\"}}"),
		"keychain file":      client("key: " + newKey + ", keychain: {one: {key_file: " + marker + "}}"),
		"keychain setting":   client("key: " + newKey + ", keychain: {one: {" + marker + ": x}}"),
		"same key":           client("key: " + marker + "}\n  - {name: carl, key: " + marker),
		"token variable":     at("auth: {type: bearer, token: \"${" + marker + "}\"}"),
		"token file":         at("auth: {type: bearer, token_file: " + marker + "}"),
		"token as the type":  at("auth: {type: " + marker + "}"),
		"token, no map":      at("auth: " + marker),
		"token alias":        at("auth: {type: bearer, token: *" + marker + "}"),
		"password file":      at("auth: {type: basic, username: u, password_file: /" + marker + "}"),
		"header variable":    at("headers: {X-Key: \"${" + marker + "}\"}"),
		"headers, no map":    at("headers: " + marker),
		"in a URL":           at("model_url: \"http://u:" + marker + "@[::1\""),
	} {
		err := g.apply(text)
		if name == "anchor" && (err == nil || !strings.Contains(err.Error(), "MARKER")) {
			continue // an anchor without a value is no key at all, which is said without it
		}
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if strings.Contains(err.Error(), "MARKER") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// What is only ignored is logged too.
	cfg, err := config.ParseLive([]byte(at("auth: {type: bearer, token: x, "+marker+": y}")+"\n"+`logging: {level:`+marker+`}`), g.file)
	require.NoError(t, err)
	require.Len(t, cfg.UnknownKeys, 2)
	for _, key := range cfg.UnknownKeys {
		require.NotContains(t, key.String(), "MARKER")
		require.Contains(t, key.String(), "line ")
	}
	require.NotContains(t, g.logs.String(), "MARKER")
}

// Clients and hosts change all the time while requests run. One name moves between two
// machines with different tokens, and neither must ever see the other's. Nobody's request
// fails, since one host is always there.
func TestLive_SwapsUnderLoad(t *testing.T) {
	one, two, three := newHost(t, "token-one"), newHost(t, "token-two"), newHost(t, "token-three")
	alice := clientEntry("alice", aliceKey, ", max_concurrent: 6", "gpu", "base")
	base := three.endpoint("base", "priority: 10")
	g := startGateway(t, alice, one.endpoint("gpu", "priority: 90")+base)
	g.answers(aliceKey, "gpu")
	g.answers(aliceKey, "gpu")

	stream, err := g.open(aliceKey, "hold on")
	require.NoError(t, err)
	defer stream.Body.Close()
	require.Equal(t, "gpu", stream.Header.Get("X-Olla-Endpoint"))

	sets := []string{
		g.text(alice+clientEntry("bob", bobKey, "", "gpu"), two.endpoint("gpu", "priority: 90", "max_active: 3")+base, ""),
		g.text(clientEntry("alice", aliceKey, ", max_concurrent: 6", "base"), base, ""),
		g.text(alice+clientEntry("bob", bobKey, "", "base"), one.endpoint("gpu", "priority: 90")+three.endpoint("base", "priority: 95", "max_active: 2"), ""),
		g.text(alice, one.endpoint("gpu", "priority: 5", "model_filter: {exclude: [\"m\"]}")+base, ""),
	}
	ctx, cancel := context.WithCancel(t.Context())
	var load sync.WaitGroup
	var asked, bobIn atomic.Int64
	for i := range 6 {
		load.Go(func() {
			for n := 0; ctx.Err() == nil; n++ {
				key := aliceKey
				if i == 5 {
					key = bobKey
				}
				status, name, body := g.ask(key, fmt.Sprintf("chat %d %d", i, n))
				asked.Add(1)
				switch {
				case key == bobKey:
					if status == http.StatusOK {
						bobIn.Add(1)
					}
				case status != http.StatusOK:
					t.Errorf("status %d from %q: %s", status, name, body)
				}
			}
		})
	}
	settled := 0
	for round := range 60 {
		require.NoError(t, g.apply(sets[round%len(sets)]))
		time.Sleep(20 * time.Millisecond)
		if round == 20 {
			runtime.GC()
			settled = runtime.NumGoroutine()
		}
	}
	require.NoError(t, g.apply(sets[1]))
	cancel()
	load.Wait()
	require.Greater(t, asked.Load(), int64(100))
	require.Positive(t, bobIn.Load())
	status, _, _ := g.ask(bobKey, "still there?")
	require.Equal(t, http.StatusUnauthorized, status)

	close(one.gate)
	rest, err := io.ReadAll(stream.Body)
	require.NoError(t, err)
	require.Contains(t, string(rest), "[DONE]", "an answer from a removed host goes on to its end")
	for _, h := range []*host{one, two, three} {
		require.Zero(t, h.foreign.Load(), "a token went to another host")
	}
	g.eventually("no goroutines are left behind", func() bool { return runtime.NumGoroutine() <= settled })
	g.eventually("the counts are right", func() bool { return !strings.Contains(g.queue(aliceKey), `"running":1`) })
}

// A client with all hosts follows the endpoints without a change of its own.
func TestLive_AllHosts(t *testing.T) {
	one, two, three := newHost(t, "token-one"), newHost(t, "token-two"), newHost(t, "token-three")
	clients := fmt.Sprintf("\n  - {name: alice, key: %q}", aliceKey) + clientEntry("bob", bobKey, "", "one")
	g := startGateway(t, clients, one.endpoint("one"))
	const said = `msg="Client may use all hosts, also those added later" client=`
	const saidNoKey = `level=WARN msg="Client may use all hosts WITHOUT A KEY, also those added later" client=house`
	require.Contains(t, g.logs.String(), said+"alice")
	require.NotContains(t, g.logs.String(), said+"bob")
	g.answers(aliceKey, "one")
	g.answers(bobKey, "one")
	require.NoError(t, g.apply(g.text(clients, one.endpoint("one", "priority: 1")+two.endpoint("two", "priority: 100"), "")))
	g.answers(aliceKey, "two")
	for range 5 {
		_, name, _ := g.ask(bobKey, "hello")
		require.Equal(t, "one", name, "a list stays what it is")
	}
	require.NoError(t, g.apply(g.text(clients, one.endpoint("one", "priority: 1")+three.endpoint("two", "priority: 100"), "")))
	served := two.served.Load()
	g.answers(aliceKey, "two")
	require.Positive(t, three.served.Load())
	require.Equal(t, served, two.served.Load())
	require.NoError(t, g.apply(g.text(clients, one.endpoint("one"), "")))
	_, name, _ := g.ask(aliceKey, "hello")
	require.Equal(t, "one", name)
	require.Zero(t, one.foreign.Load()+two.foreign.Load()+three.foreign.Load())
	require.NotContains(t, g.logs.String(), "clients_changed")
	require.Equal(t, 1, strings.Count(g.logs.String(), said))

	// What is left of a list that somebody took out opens nothing, and changes nothing.
	unclear := strings.Replace(clients, "keychain: {one: {shared: true}}", "keychain: ", 1)
	require.NotEqual(t, clients, unclear)
	require.ErrorContains(t, g.apply(g.text(unclear, one.endpoint("one")+two.endpoint("two"), "")), `client "bob": keychain has no value`)
	misplaced := strings.Replace(clients, ", keychain: {one: {shared: true}}", "", 1)
	require.NotEqual(t, clients, misplaced)
	require.ErrorContains(t, g.apply(g.text(misplaced, one.endpoint("one")+two.endpoint("two"), "")+"\nkeychain: {one: {shared: true}}\n"), "keychain in line ")
	_, name, _ = g.ask(bobKey, "hello")
	require.Equal(t, "one", name)
	require.NoError(t, g.apply(g.text(strings.Replace(clients, ", keychain: {one: {shared: true}}", "", 1), one.endpoint("one"), "")))
	require.Contains(t, g.logs.String(), said+"bob")
	require.NoError(t, g.apply(g.text(clients+`
  - {name: house, trusted_networks: ["192.0.2.0/24"]}`, one.endpoint("one"), "")))
	require.Contains(t, g.logs.String(), saidNoKey)
}

// Aliases and the dashboard's links change with the file, and nothing asks for a restart.
func TestLive_AliasesAndLinks(t *testing.T) {
	t.Parallel()
	one := newHost(t, "token-one")
	alice := clientEntry("alice", aliceKey, "", "one")
	g := startGateway(t, alice, one.endpoint("one"), "ranking: [m]\ntasks: {any: m}\n")
	g.answers(aliceKey, "one")
	ask := func(model string) int {
		resp, err := g.openModel(aliceKey, model, "hello")
		if err != nil {
			return 0
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	links := func() string {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, g.url+"/internal/ui/settings.json", http.NoBody)
		resp, err := g.client.Do(req)
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	require.Equal(t, http.StatusNotFound, ask("talk"))
	require.NotContains(t, links(), "logs.invalid")

	text := g.text(alice, one.endpoint("one"), "")
	withLinks := strings.Replace(text, "dashboard: {enabled: true}", `dashboard: {enabled: true, links: [{name: logs, url: "https://logs.invalid"}]}`, 1)
	g.write(withLinks + "model_aliases: {talk: [m]}\n")
	g.eventually("the alias", func() bool { return ask("talk") == http.StatusOK })
	require.Equal(t, http.StatusOK, ask("any"), "the tasks stay")
	require.Contains(t, links(), "logs.invalid")
	require.Empty(t, g.status().Config.NeedsRestart)

	g.write(withLinks + "model_aliases: {any: [m]}\n")
	g.eventually("the clash with a task", func() bool { return strings.Contains(g.configError(), `"any" is also in model_aliases`) })
	require.Equal(t, http.StatusOK, ask("talk"), "everything is as it was")

	g.write(text)
	g.eventually("the alias to go", func() bool { return ask("talk") == http.StatusNotFound })
	require.NotContains(t, links(), "logs.invalid")
}
