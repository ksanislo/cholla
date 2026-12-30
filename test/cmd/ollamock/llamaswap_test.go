package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type swapStats struct {
	LlamaSwap *struct {
		Loaded string `json:"loaded"`
		Loads  int    `json:"loads"`
		Swaps  int    `json:"swaps"`
	} `json:"llama_swap"`
}

func TestLlamaSwap_SwapWaitsForActiveRequests(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := newLlamaSwap(time.Second, "a")
		if err := s.acquire(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}

		got := make(chan error, 1)
		go func() { got <- s.acquire(t.Context(), "b") }()
		time.Sleep(time.Minute)
		if snap := s.snapshot(); snap["loaded"] != "a" || snap["waiting"] != 1 {
			t.Fatalf("swapped while a request was active: %v", snap)
		}

		// The resident model keeps serving while another request is queued.
		if err := s.acquire(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
		s.release()
		s.release()
		start := time.Now()
		if err := <-got; err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != time.Second {
			t.Errorf("load took %v, want 1s", waited)
		}
		snap := s.snapshot()
		if snap["swaps"] != 1 || snap["loads"] != 1 || snap["peak_in_flight"] != 2 {
			t.Errorf("unexpected counters: %v", snap)
		}
	})
}

func TestLlamaSwap_BurstSharesOneLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := newLlamaSwap(time.Second, "")
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if err := s.acquire(t.Context(), "a"); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if snap := s.snapshot(); snap["loads"] != 1 || snap["swaps"] != 0 || snap["in_flight"] != 5 {
			t.Errorf("unexpected counters: %v", snap)
		}
	})
}

func TestLlamaSwap_CancelledWaiterLeaves(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := newLlamaSwap(0, "a")
		if err := s.acquire(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := s.acquire(ctx, "b"); err == nil {
			t.Fatal("cancelled waiter was served")
		}
		s.release()
		if snap := s.snapshot(); snap["waiting"] != 0 || snap["loaded"] != "a" {
			t.Errorf("abandoned request still caused work: %v", snap)
		}
	})
}

func TestLlamaSwap_HTTP(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newServer(serverConfig{
		name: "swap", models: []string{"a", "b"}, streamChunks: 1, llamaSwap: true,
	}).handler())
	t.Cleanup(ts.Close)

	var running struct {
		Running []struct{ Model, State string } `json:"running"`
	}
	decodeJSON(t, getURL(t, ts.URL+"/running"), &running)
	if running.Running == nil || len(running.Running) != 0 {
		t.Fatalf("idle /running = %+v, want an empty list", running)
	}

	for _, model := range []string{"a", "b"} {
		resp := postJSON(t, ts.URL+"/v1/chat/completions", `{"model":"`+model+`","messages":[]}`)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("model %s: status %d", model, resp.StatusCode)
		}
	}
	decodeJSON(t, getURL(t, ts.URL+"/running"), &running)
	if len(running.Running) != 1 || running.Running[0].Model != "b" || running.Running[0].State != swapStateReady {
		t.Errorf("/running = %+v, want b ready", running)
	}

	var stats swapStats
	decodeJSON(t, getURL(t, ts.URL+"/_mock/stats"), &stats)
	if stats.LlamaSwap == nil || stats.LlamaSwap.Loads != 2 || stats.LlamaSwap.Swaps != 1 {
		t.Errorf("stats = %+v, want 2 loads and 1 swap", stats.LlamaSwap)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/messages", strings.NewReader(`{"model":"b"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test", "seen")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var last recordedRequest
	decodeJSON(t, getURL(t, ts.URL+"/_mock/last-request"), &last)
	if last.Path != "/v1/messages" || last.Headers.Get("X-Test") != "seen" || string(last.Body) != `{"model":"b"}` {
		t.Errorf("last request = %+v", last)
	}

	resp = postJSON(t, ts.URL+"/v1/chat/completions", `{"model":"missing"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown model: status %d, want 404", resp.StatusCode)
	}
}

func TestLlamaSwap_OffByDefault(t *testing.T) {
	t.Parallel()
	ts := testServer(t)
	var stats swapStats
	decodeJSON(t, getURL(t, ts.URL+"/_mock/stats"), &stats)
	if stats.LlamaSwap != nil {
		t.Error("llama_swap stats present without the mode")
	}
	resp := getURL(t, ts.URL+"/running")
	resp.Body.Close()
	if strings.Contains(resp.Header.Get("Content-Type"), "json") {
		t.Error("/running served without the mode")
	}
}
