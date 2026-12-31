package discovery

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/domain"
)

func TestApplyPeerDefaults(t *testing.T) {
	tests := []struct {
		name, url, typ     string
		wantURL, wantFleet string
		wantErr            string
	}{
		{name: "address only", url: "https://llm.example", wantURL: "https://llm.example/olla/openai", wantFleet: "https://llm.example/olla/fleet"},
		{name: "trailing slash", url: "https://llm.example/", wantURL: "https://llm.example/olla/openai", wantFleet: "https://llm.example/olla/fleet"},
		{name: "full route", url: "https://llm.example/olla/openai/", typ: "openai", wantURL: "https://llm.example/olla/openai", wantFleet: "https://llm.example/olla/fleet"},
		{name: "olla root", url: "https://llm.example/olla", wantURL: "https://llm.example/olla/openai", wantFleet: "https://llm.example/olla/fleet"},
		{name: "behind a path", url: "https://example.com/llm/olla/openai", wantURL: "https://example.com/llm/olla/openai", wantFleet: "https://example.com/llm/olla/fleet"},
		{name: "path prefix", url: "https://example.com/llm", wantURL: "https://example.com/llm/olla/openai", wantFleet: "https://example.com/llm/olla/fleet"},
		{name: "other route", url: "https://llm.example/olla/ollama", wantErr: "/olla/openai"},
		{name: "other type", url: "https://llm.example", typ: "ollama", wantErr: "openai-compatible"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.EndpointConfig{Name: "p", URL: tt.url, Type: tt.typ, Peer: true}
			err := applyPeerDefaults(&cfg)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %v, want an error with %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.URL != tt.wantURL || cfg.Type != "openai-compatible" || !cfg.PreservePath {
				t.Errorf("url %s, type %s", cfg.URL, cfg.Type)
			}
			for _, got := range []string{cfg.HealthCheckURL, cfg.ModelURL, cfg.LoadedModelsURL} {
				if got != tt.wantFleet {
					t.Errorf("got %s, want %s", got, tt.wantFleet)
				}
			}
		})
	}

	kept := config.EndpointConfig{URL: "http://old:1", HealthCheckURL: "/internal/health", Peer: true}
	if err := applyPeerDefaults(&kept); err != nil || kept.HealthCheckURL != "/internal/health" {
		t.Errorf("explicit health check: got %s, %v", kept.HealthCheckURL, err)
	}
}

func TestLoadedModelsPoller_PeerVersion(t *testing.T) {
	body, status := "", http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	repo := NewStaticEndpointRepository()
	if err := repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{Name: "p", URL: srv.URL, Peer: true}}); err != nil {
		t.Fatal(err)
	}
	poller := NewLoadedModelsPoller(repo, nil, nil)
	for _, step := range []struct {
		body, want string
		status     int
	}{
		{`{"version":1,"data":[]}`, "", http.StatusOK},
		{`{"version":1,"cholla_version":"0.9.1\n+3.gabc","data":[]}`, "0.9.1 +3.gabc", http.StatusOK},
		{`{"version":1,"cholla_version":"0.10.0","data":[]}`, "0.10.0", http.StatusServiceUnavailable},
		{`{"version":1,"data":[]}`, "", http.StatusOK}, // went back to an older one
	} {
		body, status = step.body, step.status
		endpoints, err := repo.GetAll(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := poller.poll(t.Context(), endpoints[0]); err != nil {
			t.Fatal(err)
		}
		if got := endpoints[0].Availability.Version(); got != step.want {
			t.Errorf("%s: got %q, want %q", step.body, got, step.want)
		}
	}

	endpoints, _ := repo.GetAll(t.Context())
	endpoints[0].Availability.SetVersion("0.10.0")
	endpoints[0].Status = domain.StatusOffline
	if err := repo.UpdateEndpoint(t.Context(), endpoints[0]); err != nil {
		t.Fatal(err)
	}
	endpoints[0].Availability.NoteCheck(false, false)
	poller.pollAll(t.Context())
	if got := endpoints[0].Availability.Version(); got != "0.10.0" {
		t.Errorf("an endpoint that is out for a moment has version %q", got)
	}
	endpoints[0].Availability.NoteCheck(false, false)
	poller.pollAll(t.Context())
	if got := endpoints[0].Availability.Version(); got != "" {
		t.Errorf("an endpoint that is down still has version %q", got)
	}
}

func TestLearnTaskNames(t *testing.T) {
	peer := &domain.Endpoint{Peer: true, Availability: domain.NewAvailability(nil, false, 0)}
	learnTaskNames(peer, []byte(`{"data":[{"id":"Coding","kind":"alias"},{"id":"quality:good","kind":"quality"},{"id":"m","kind":"model"},{"id":"old"}]}`))
	for name, want := range map[string]bool{"coding": true, "Quality:Good": true, "m": false, "old": false, "gone": false} {
		if got := peer.Availability.IsTaskName(name); got != want {
			t.Errorf("%s: got %v", name, got)
		}
	}
	learnTaskNames(peer, []byte(`{"data":[{"id":"coding","kind":"model"}]}`))
	if peer.Availability.IsTaskName("coding") {
		t.Error("it is a model now")
	}
	host := &domain.Endpoint{Availability: domain.NewAvailability(nil, false, 0)}
	learnTaskNames(host, []byte(`{"data":[{"id":"m","kind":"alias"}]}`))
	if host.Availability.IsTaskName("m") {
		t.Error("only a peer says so")
	}
}

func TestLoadedModelsPoller_Peer(t *testing.T) {
	tests := []struct {
		name, body string
		status     int
		want       int // models reported, -1 for no report
	}{
		{"report", `{"version":1,"available":true,"data":[{"id":"m"}]}`, http.StatusOK, 1},
		{"nothing usable is still a report", `{"version":1,"data":[]}`, http.StatusServiceUnavailable, 0},
		{"newer format", `{"version":2,"data":[{"id":"m"}]}`, http.StatusOK, -1},
		{"model list without a version", `{"object":"list","data":[{"id":"m"}]}`, http.StatusOK, -1},
		{"proxy error page", `oops`, http.StatusServiceUnavailable, -1},
		{"refused", `{"version":1}`, http.StatusUnauthorized, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/olla/fleet" {
					t.Errorf("polled %s", r.URL.Path)
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			repo := NewStaticEndpointRepository()
			err := repo.LoadFromConfig(t.Context(), []config.EndpointConfig{{Name: "p", URL: srv.URL, Peer: true}})
			if err != nil {
				t.Fatal(err)
			}
			endpoints, err := repo.GetAll(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			sink := &recordingSink{loaded: map[string][]string{}}
			report, err := NewLoadedModelsPoller(repo, sink, nil).fetchFleet(t.Context(), endpoints[0], endpoints[0].LoadedModelsURLString)
			switch {
			case tt.want < 0 && err == nil:
				t.Errorf("got %+v, want an error", report)
			case tt.want >= 0 && (err != nil || len(report.Models) != tt.want):
				t.Errorf("got %+v, %v", report, err)
			}
		})
	}
}
