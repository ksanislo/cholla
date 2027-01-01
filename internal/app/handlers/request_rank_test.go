package handlers

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/proxy/core"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
)

func rankConfig() config.RankRoutingConfig {
	cfg := config.DefaultConfig().Proxy.RankRouting
	cfg.Enabled = true
	return cfg
}

func TestParseRank(t *testing.T) {
	for value, want := range map[string]int{
		"0": 0, "3": 3, "9": 9, " 7 ": 7,
		"low": 1, "Normal": 5, "HIGH": 9,
		"": -1, "10": -1, "-1": -1, "+5": -1, "05": -1, "5.5": -1, "urgent": -1, "100": -1,
	} {
		got, ok := parseRank(value)
		if !ok {
			got = -1
		}
		assert.Equal(t, want, got, "%q", value)
	}
}

func TestResolveRank(t *testing.T) {
	headers := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	both := headers("X-Priority-Rank", "7", "X-Saguaro-Priority", "low")
	for _, tt := range []struct {
		name   string
		body   string
		header http.Header
		want   int
	}{
		{"nothing given", `{}`, nil, 5},
		{"body number", `{"priority":1}`, both, 1},
		{"body word", ` {"priority":"High"}`, both, 9},
		{"body zero is a rank", `{"priority":0}`, both, 0},
		{"another meaning of priority", `{"priority":100}`, both, 7},
		{"negative priority", `{"priority":-2}`, nil, 5},
		{"wrong type", `{"priority":true}`, both, 7},
		{"object", `{"priority":{"priority":1}}`, both, 7},
		{"only the top level counts", `{"metadata":{"priority":1}}`, both, 7},
		{"not a JSON object", `--x {"priority":1}`, both, 7},
		{"no body", ``, both, 7},
		{"headers in order", `{}`, both, 7},
		{"unusable header falls through", `{}`, headers("X-Priority-Rank", "soon", "X-Saguaro-Priority", "low"), 1},
		{"all unusable", `{"priority":"x"}`, headers("X-Priority-Rank", "12"), 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := rankConfig()
			got, _ := resolveRank(tt.header, []byte(tt.body), &cfg)
			assert.Equal(t, tt.want, got)
		})
	}

	cfg := rankConfig()
	cfg.BodyField = "x.rank"
	rank, claimed := resolveRank(nil, []byte(`{"x":{"rank":9},"x.rank":1}`), &cfg)
	assert.Equal(t, []any{1, true}, []any{rank, claimed}, "the field name is literal")
	cfg.BodyField = ""
	rank, claimed = resolveRank(nil, []byte(`{"priority":1,"":2}`), &cfg)
	assert.Equal(t, []any{5, false}, []any{rank, claimed})
}

func TestRankBand(t *testing.T) {
	cfg := rankConfig()
	want := []domain.RankBand{"low", "low", "low", "low", "normal", "normal", "normal", "high", "high", "high"}
	for rank, band := range want {
		assert.Equal(t, band, rankBand(rank, &cfg), rank)
	}
}

// rankSpy records the rank the engine, and so the balancer, was given.
type rankSpy struct {
	ports.ProxyService
	rank   domain.RequestRank
	ranked bool
}

func (s *rankSpy) ProxyRequestToEndpoints(ctx context.Context, w http.ResponseWriter, r *http.Request, endpoints []*domain.Endpoint, stats *ports.RequestStats, rlog logger.StyledLogger) error {
	s.rank, s.ranked = constants.GetRequestRank(ctx)
	return s.ProxyService.ProxyRequestToEndpoints(ctx, w, r, endpoints, stats, rlog)
}

func TestRequestRank_EveryRoute(t *testing.T) {
	t.Parallel()

	const chat = `"model":"` + tagBareChat + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]`
	for _, route := range statusRoutes() {
		for _, tt := range []struct {
			name, body, header string
			sticky             []string
			disabled           bool
			want               domain.RequestRank
		}{
			{name: "body", body: `{` + chat + `,"priority":1}`, header: "high", want: domain.RequestRank{Band: "low", Rank: 1, Claimed: true}},
			{name: "header", body: `{` + chat + `}`, header: "high", want: domain.RequestRank{Band: "high", Rank: 9, Claimed: true}},
			{name: "default", body: `{` + chat + `}`, want: domain.RequestRank{Band: "normal", Rank: 5}},
			{name: "rank 0", body: `{` + chat + `,"priority":0}`, want: domain.RequestRank{Band: "low", Claimed: true}},
			{name: "with conversation key", body: `{` + chat + `,"priority":1}`, sticky: []string{balancer.StickySourceConversation}, want: domain.RequestRank{Band: "low", Rank: 1, Claimed: true}},
			{name: "with prefix key", body: `{` + chat + `,"pad":"` + strings.Repeat("x", 2000) + `","priority":1}`, sticky: []string{"prefix_hash"}, want: domain.RequestRank{Band: "low", Rank: 1, Claimed: true}},
			{name: "disabled", body: `{` + chat + `,"priority":1}`, header: "high", disabled: true},
		} {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				var gotBody, gotHeader string
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(r.Body)
					gotBody, gotHeader = string(raw), r.Header.Get("X-Saguaro-Priority")
					w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
					_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","model":"m","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
				}))
				t.Cleanup(backend.Close)

				h := newStatusHarness(t, "olla", route, backend.URL)
				app := h.fleet.app
				cfg := *app.Config
				cfg.Proxy.RankRouting = rankConfig()
				cfg.Proxy.RankRouting.Enabled = !tt.disabled
				cfg.Proxy.StickySessions = config.StickySessionConfig{Enabled: tt.sticky != nil, KeySources: tt.sticky, PrefixHashBytes: 64}
				app.Config = &cfg
				spy := &rankSpy{ProxyService: app.proxyService}
				app.proxyService = spy

				w := h.send(tt.body, tt.header)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				assert.Equal(t, !tt.disabled, spy.ranked)
				assert.Equal(t, tt.want, withoutNames(spy.rank))
				assert.Equal(t, tt.header, gotHeader)
				if route.name != "anthropic-translation" {
					assert.JSONEq(t, tt.body, gotBody)
				}

				logged := h.logs.completed(t)
				if tt.disabled {
					assert.Empty(t, w.Header().Values(constants.HeaderXOllaRank))
					assert.NotContains(t, logged, "rank")
					return
				}
				assert.Equal(t, []string{string(rune('0' + tt.want.Rank))}, w.Header().Values(constants.HeaderXOllaRank))
				assert.EqualValues(t, tt.want.Rank, logged["rank"])
				assert.EqualValues(t, tt.want.Band, logged["rank_band"])
			})
		}
	}
}

func (b *lockedBuffer) completed(t *testing.T) map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for raw := range strings.SplitSeq(b.buf.String(), "\n") {
		if strings.Contains(raw, `"Request completed"`) {
			var line map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &line))
			return line
		}
	}
	t.Fatal("no completion line was logged")
	return nil
}

func rankApp() *Application {
	return &Application{Config: &config.Config{Proxy: config.ProxyConfig{RankRouting: rankConfig()}}}
}

func TestInjectRankFromBody_ReusesStickyBuffer(t *testing.T) {
	app := rankApp()
	app.Config.Proxy.StickySessions = conversationApp().Config.Proxy.StickySessions
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"a"}],"priority":2}`))

	ctx, r, _ := app.injectStickyKey(r.Context(), r, "m")
	buffered := r.Body
	require.IsType(t, &core.BufferedBody{}, buffered)
	ctx, r, _ = app.injectRankFromBody(ctx, httptest.NewRecorder(), r, &proxyRequest{})
	assert.Same(t, buffered, r.Body, "a second copy of the body was made")
	rank, _ := constants.GetRequestRank(ctx)
	assert.Equal(t, 2, rank.Rank)
	assert.NotEmpty(t, constants.GetStickyKey(ctx))
}

func TestInjectRankFromBody_KeepsReadError(t *testing.T) {
	for _, sticky := range []bool{false, true} {
		app := rankApp()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set("X-Priority-Rank", "1")
		r.ContentLength = -1
		r.Body = http.MaxBytesReader(httptest.NewRecorder(), io.NopCloser(strings.NewReader(`{"priority":9}`)), 5)
		ctx := r.Context()
		if sticky {
			app.Config.Proxy.StickySessions = conversationApp().Config.Proxy.StickySessions
			ctx, r, _ = app.injectStickyKey(ctx, r, "m")
		}
		ctx, r, _ = app.injectRankFromBody(ctx, httptest.NewRecorder(), r, &proxyRequest{})
		rank, _ := constants.GetRequestRank(ctx)
		assert.Equal(t, 1, rank.Rank)

		got, err := io.ReadAll(r.Body)
		_, tooLarge := errors.AsType[*http.MaxBytesError](err)
		assert.True(t, tooLarge, "the size error must reach the proxy path, got %v", err)
		assert.Equal(t, `{"pri`, string(got))
	}
}

func TestInjectRankFromBody_LeavesBodyAloneWithoutBodyField(t *testing.T) {
	app := rankApp()
	app.Config.Proxy.RankRouting.BodyField = ""
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"priority":1}`))
	before := &failedBody{Reader: bytes.NewReader(nil), Closer: r.Body}
	r.Body = before
	ctx, r, _ := app.injectRankFromBody(r.Context(), httptest.NewRecorder(), r, &proxyRequest{})
	assert.Same(t, before, r.Body)
	rank, _ := constants.GetRequestRank(ctx)
	assert.Equal(t, 5, rank.Rank)
}

func TestCapRank_RankHeader(t *testing.T) {
	cfg := config.RankRoutingConfig{
		Headers: []string{"X-Priority-Level"}, BodyField: "priority",
		RankHeader: "X-Rank", RankField: "rank", DefaultRank: 5, LowMax: 3, NormalMax: 6,
	}
	limit := 2
	ctx := domain.WithClient(t.Context(), &domain.Client{Name: "u", MaxRank: &limit})
	a := &Application{Config: &config.Config{Proxy: config.ProxyConfig{RankRouting: cfg}}}

	tests := []struct {
		name, body        string
		rank, level       string // headers sent
		wantBody          string
		wantRank, wantLvl string
	}{
		{"claims nothing", `{"m":1}`, "", "", `{"m":1}`, "2", "low"},
		{"rank header", `{"m":1}`, "9", "", `{"m":1}`, "2", "low"},
		{"lower rank kept", `{"m":1}`, "1", "", `{"m":1}`, "1", "low"},
		{"unusable rank", `{"m":1}`, "09", "", `{"m":1}`, "2", "low"},
		{"rank field", `{"rank":9,"m":1}`, "", "", `{"rank":2,"m":1}`, "2", "low"},
		{"lower field kept", `{"rank":0}`, "9", "", `{"rank":0}`, "0", "low"},
		{"a level is held to the cap too", `{"priority":"high"}`, "", "high", `{"priority":"low"}`, "2", "low"},
		{"low level is the client's choice", `{"m":1}`, "", "low", `{"m":1}`, "1", "low"},
		{"both kinds", `{"rank":8,"priority":"high","Rank":7}`, "7", "high", `{"rank":2,"priority":"low","Rank":2}`, "2", "low"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
			r.Header["X_rank"] = []string{"9"}
			if tt.rank != "" {
				r.Header.Set("X-Rank", tt.rank)
			}
			if tt.level != "" {
				r.Header.Set("X-Priority-Level", tt.level)
			}
			got, err := a.capRank(ctx, r, []byte(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.wantBody || r.Header.Get("X-Rank") != tt.wantRank || r.Header.Get("X-Priority-Level") != tt.wantLvl {
				t.Errorf("body %s, rank %q, level %q", got, r.Header.Get("X-Rank"), r.Header.Get("X-Priority-Level"))
			}
			if _, ok := r.Header["X_rank"]; ok {
				t.Error("underscore variant kept")
			}
		})
	}
}

// Whatever endpoints there are and whichever names the config reads, a capped client gets no
// further with any name that a backend is known to read.
func TestCapRank_EveryKnownName(t *testing.T) {
	limit := 2
	ctx := domain.WithClient(t.Context(), &domain.Client{Name: "u", MaxRank: &limit})
	for name, change := range map[string]func(*config.Config){
		"plain hosts": func(*config.Config) {},
		"a peer":      func(c *config.Config) { c.Discovery.Static.Endpoints[0].Peer = true },
		"own names": func(c *config.Config) {
			c.Proxy.RankRouting.Headers, c.Proxy.RankRouting.BodyField = []string{"X-Mine"}, "mine"
		},
		"another header": func(c *config.Config) { c.Proxy.RankRouting.RankHeader = "X-Rank" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Discovery.Static.Endpoints = []config.EndpointConfig{{Type: "openai-compatible"}}
			change(cfg)
			r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
			for _, header := range constants.RankHeaders {
				r.Header.Set(header, "9")
			}
			r.Header["X_saguaro_priority"] = []string{"high"}
			got, err := (&Application{Config: cfg}).capRank(ctx, r, []byte(`{"priority":"high","rank":9,"Priority":8}`))
			require.NoError(t, err)
			assert.JSONEq(t, `{"priority":"low","rank":2,"Priority":2}`, string(got))
			for _, header := range constants.RankHeaders {
				assert.Equal(t, "2", r.Header.Get(header), header)
			}
			assert.NotContains(t, r.Header, "X_saguaro_priority")
		})
	}

	// Without a body field the config says that the body holds no rank, and uploads pass.
	cfg := config.DefaultConfig()
	cfg.Proxy.RankRouting.BodyField = ""
	got, err := (&Application{Config: cfg}).capRank(ctx, httptest.NewRequest(http.MethodPost, "/", http.NoBody), []byte("--form"))
	require.NoError(t, err)
	assert.Equal(t, "--form", string(got))
}

// A Saguaro and a peer read the body whatever body_field says, so a capped client's is checked.
func TestInjectRank_ChecksBodyWithoutBodyField(t *testing.T) {
	limit := 2
	const claim = `{"rank":9,"priority":"high"}`
	for how, change := range map[string]func(*config.RankRoutingConfig){
		"own rank_header":      func(c *config.RankRoutingConfig) { c.RankHeader = "X-Mine" },
		"listed under headers": func(c *config.RankRoutingConfig) { c.Headers = []string{"X-Saguaro-Rank"} },
	} {
		for host, ep := range map[string]config.EndpointConfig{"saguaro": {Type: "saguaro"}, "peer": {Peer: true}, "plain": {Type: "vllm"}} {
			for _, tt := range []struct {
				body, encoding, want string
				status               int
			}{
				{claim, "", `{"rank":2,"priority":"low"}`, http.StatusOK},
				{`{"rank":9,"x":NaN}`, "", "", http.StatusBadRequest},
				{"\ufeff" + claim, "", "", http.StatusBadRequest},
				{claim, "gzip", "", http.StatusUnsupportedMediaType},
			} {
				cfg := config.DefaultConfig()
				cfg.Proxy.RankRouting.BodyField = ""
				change(&cfg.Proxy.RankRouting)
				cfg.Discovery.Static.Endpoints = []config.EndpointConfig{ep}
				a := &Application{Config: cfg, logger: &mockStyledLogger{}}
				r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
				if tt.encoding != "" {
					r.Header.Set("Content-Encoding", tt.encoding)
				}
				r = r.WithContext(domain.WithClient(r.Context(), &domain.Client{Name: "c", MaxRank: &limit}))
				w := httptest.NewRecorder()
				pr := &proxyRequest{profile: domain.NewRequestProfile("/"), requestLogger: &mockStyledLogger{}, stats: &ports.RequestStats{StartTime: time.Now()}}
				_, r, ok := a.injectRankFromBody(r.Context(), w, r, pr)
				want, status := tt.want, tt.status
				if host == "plain" {
					want, status = tt.body, http.StatusOK
				}
				assert.Equal(t, status, w.Code, "%s, %s: %s", how, host, tt.body)
				if assert.Equal(t, status == http.StatusOK, ok) && ok {
					got, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					assert.Equal(t, want, string(got), "%s, %s", how, host)
				}
			}
		}
	}
}

func TestResolveRank_RankHeader(t *testing.T) {
	cfg := &config.RankRoutingConfig{Headers: []string{"X-Level"}, BodyField: "priority", RankHeader: "X-Rank", RankField: "rank", DefaultRank: 5}
	h := func(rank, level string) http.Header {
		return http.Header{"X-Rank": {rank}, "X-Level": {level}}
	}
	for _, tt := range []struct {
		body   string
		header http.Header
		want   int
	}{
		{`{"rank":3,"priority":"high"}`, h("7", "low"), 3},
		{`{"priority":"high"}`, h("7", "low"), 7},
		{`{"priority":"high"}`, h("high", "low"), 9},
		{`{}`, h("", "low"), 1},
		{`{"rank":10}`, h("", ""), 5},
	} {
		if got, _ := resolveRank(tt.header, []byte(tt.body), cfg); got != tt.want {
			t.Errorf("%s %v: got %d, want %d", tt.body, tt.header, got, tt.want)
		}
	}
}

func TestInjectRank_ForSaguaro(t *testing.T) {
	ranking, err := config.ParseModelRanking([]byte("ranking: [Big]\ntasks: {voice: {at_least: Big, rank: 8}, chat: Big}\n"))
	require.NoError(t, err)
	limit := 5
	for _, tt := range []struct {
		name, task, body, header string
		endpointType             string
		capped                   bool
		want                     domain.RequestRank
	}{
		{name: "nothing claimed", endpointType: "saguaro", want: domain.RequestRank{Rank: 5}},
		{name: "field", body: `{"rank":9}`, endpointType: "saguaro", want: domain.RequestRank{Rank: 9, Claimed: true}},
		{name: "header", header: "9", endpointType: "Saguaro", want: domain.RequestRank{Rank: 9, Claimed: true}},
		{name: "capped", header: "9", capped: true, endpointType: "saguaro", want: domain.RequestRank{Rank: 5, Claimed: true}},
		{name: "task", task: "voice", header: "2", endpointType: "saguaro", want: domain.RequestRank{Rank: 8, Claimed: true, ByTask: true}},
		{name: "task, capped", task: "voice", capped: true, endpointType: "saguaro", want: domain.RequestRank{Rank: 5, Claimed: true, ByTask: true}},
		{name: "another task", task: "chat", header: "2", endpointType: "saguaro", want: domain.RequestRank{Rank: 2, Claimed: true}},
		{name: "no Saguaro", task: "voice", header: "2", endpointType: "vllm"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Discovery.Static.Endpoints = []config.EndpointConfig{{Type: tt.endpointType}}
			cfg.Proxy.Queue.Enabled = false // it would need the rank too
			a := &Application{Config: cfg}
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(cmp.Or(tt.body, "{}")))
			if tt.header != "" {
				r.Header.Set("X-Saguaro-Rank", tt.header)
			}
			if tt.capped {
				r = r.WithContext(domain.WithClient(r.Context(), &domain.Client{Name: "c", MaxRank: &limit}))
			}
			pr := &proxyRequest{profile: domain.NewRequestProfile("/")}
			if tt.task != "" {
				pr.profile.SetInspectionMeta(inspectionMetaQualityFloor, &qualityFloor{rule: ranking.Rule(ranking.Tasks[tt.task])})
			}
			ctx, _, ok := a.injectRankFromBody(r.Context(), httptest.NewRecorder(), r, pr)
			require.True(t, ok)
			got, _ := constants.GetRequestRank(ctx)
			assert.Equal(t, tt.want, withoutNames(got))
		})
	}
}

// withoutNames leaves only what the request's rank is, not where the config looks for it.
func withoutNames(rank domain.RequestRank) domain.RequestRank {
	rank.Headers, rank.Fields = nil, nil
	return rank
}
