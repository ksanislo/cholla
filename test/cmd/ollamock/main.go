// ollamock is a multi-protocol mock LLM backend for end-to-end validation of
// Olla's proxy and routing logic without requiring real inference infrastructure.
//
// It speaks Ollama, LM Studio, OpenAI-compatible, Lemonade, and Anthropic
// wire formats and supports controllable failure injection via a control plane.
//
// Usage:
//
//	go run ./test/cmd/ollamock \
//	    --addr 127.0.0.1:19431 \
//	    --name mock-a \
//	    --models llama3.2,phi4 \
//	    --ttft-ms 50 \
//	    --tps 20 \
//	    --stream-chunks 5
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:19431", "listen address")
	name := flag.String("name", "mock-a", "instance marker embedded in every response")
	models := flag.String("models", "test-model", "comma-separated list of model names to serve")
	ttftMS := flag.Int("ttft-ms", 0, "delay in milliseconds before first streamed byte")
	tps := flag.Int("tps", 0, "tokens per second pacing (0 = instant)")
	streamChunks := flag.Int("stream-chunks", 5, "number of content chunks per streamed response")
	tagsCapabilities := flag.Bool("tags-capabilities", false, "emit per-model capabilities in /api/tags, as Ollama 0.30+ does; off by default so the main fleet's listing is unchanged")
	loaded := flag.String("loaded", "", "comma-separated models /api/ps reports as resident (empty = none)")
	teiKind := flag.String("tei-kind", teiKindEmbedding, "kind of model a TEI instance reports in /info and serves: embedding, reranker or classifier")
	llamaSwapMode := flag.Bool("llama-swap", false, "behave like llama-swap: one resident model at a time, GET /running, swaps wait for active requests")
	loadDelayMS := flag.Int("load-delay-ms", 0, "how long a model load takes, in milliseconds (with --llama-swap)")
	saguaroSlots := flag.Int("saguaro", 0, "behave like a Saguaro with this many slots: one model, the other --models being aliases of it (0 = off)")
	flag.Parse()

	if !slices.Contains([]string{teiKindEmbedding, teiKindReranker, teiKindClassifier}, *teiKind) {
		slog.Error("invalid --tei-kind", "value", *teiKind, "want", "embedding, reranker or classifier")
		os.Exit(2)
	}

	modelList := parseModels(*models)

	cfg := serverConfig{
		name:             *name,
		models:           modelList,
		ttftMS:           *ttftMS,
		tps:              *tps,
		streamChunks:     *streamChunks,
		tagsCapabilities: *tagsCapabilities,
		loaded:           parseLoaded(*loaded),
		teiKind:          *teiKind,
		llamaSwap:        *llamaSwapMode,
		saguaroSlots:     *saguaroSlots,
		loadDelay:        time.Duration(*loadDelayMS) * time.Millisecond,
	}

	srv := newServer(cfg)

	port := &mockPort{addr: *addr, handler: srv.handler()}
	if srv.saguaro != nil {
		srv.saguaro.port = port
	}

	slog.Info("ollamock started",
		"addr", *addr,
		"name", *name,
		"models", modelList,
	)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	port.open()

	<-quit
	slog.Info("ollamock shutting down")

	drain := defaultDrainTimeout
	if *llamaSwapMode {
		drain = llamaSwapDrainTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()

	if err := port.shutdown(ctx); err != nil {
		slog.Error("ollamock shutdown error", "err", err)
	}
}

// mockPort is the listening side, which a Saguaro closes for a moment when it restarts.
type mockPort struct {
	handler http.Handler
	server  *http.Server
	addr    string
	mu      sync.Mutex
}

func (p *mockPort) open() {
	server := &http.Server{Addr: p.addr, Handler: p.handler, ReadHeaderTimeout: 5 * time.Second}
	p.mu.Lock()
	p.server = server
	p.mu.Unlock()
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("ollamock listen error", "err", err)
			os.Exit(1)
		}
	}()
}

// close drops every connection, as the end of a process does.
func (p *mockPort) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.server.Close()
}

func (p *mockPort) shutdown(ctx context.Context) error {
	p.mu.Lock()
	server := p.server
	p.mu.Unlock()
	return server.Shutdown(ctx)
}

func parseModels(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		out = []string{"test-model"}
	}
	return out
}

// parseLoaded splits the --loaded list. Unlike --models it has no default: an
// empty value means nothing is resident.
func parseLoaded(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
