package handlers

import (
	"net/http"
	"strings"

	"github.com/thushan/olla/internal/core/domain"
)

const pathNotAllowed = "this API key may not use this path"

// clientPaths is what a client's key may reach on a backend, taken from the backend
// profiles: running a model, and reading which models there are. Backends serve much more
// with the same key, such as unloading models or everybody's logs, so anything not listed
// is refused rather than the other way round.
//
// A path under a version prefix lists it, because /api/v1 and /v1 differ per backend.
var clientPaths = func() map[string]string {
	const post, get = http.MethodPost, http.MethodGet
	paths := map[string]string{}
	add := func(method, prefix string, names ...string) {
		for _, name := range names {
			paths[prefix+name] = method
		}
	}

	// OpenAI and Anthropic, and the extras inference servers add next to them.
	add(post, "/v1/", "chat/completions", "chat/completions/vision", "completions", "responses", "responses/compact",
		"messages", "messages/count_tokens", "embeddings", "rerank", "reranking", "score", "classify", "pooling",
		"tokenize", "detokenize", "encode")
	add(post, "/v2/", "rerank", "embed")
	add(post, "/anthropic/v1/", "messages", "messages/count_tokens")
	add(get, "/v1/", "models")

	// Without a version: llama.cpp, vLLM, SGLang, LiteLLM and Text Embeddings Inference.
	add(post, "/", "chat/completions", "completions", "completion", "infill", "generate", "batch", "extend",
		"embeddings", "embedding", "embed", "embed_all", "embed_sparse", "encode", "decode", "pooling", "similarity",
		"score", "classify", "predict", "rerank", "reranking", "tokenize", "detokenize")
	add(get, "/", "models", "info", "version", "get_tokenizer_info")

	// Ollama.
	add(post, "/api/", "chat", "generate", "embed", "embeddings", "show")
	add(get, "/api/", "tags", "ps", "version")

	// LM Studio, and Lemonade on the same prefix.
	add(post, "/api/v0/", "chat/completions", "completions", "embeddings")
	add(get, "/api/v0/", "models")
	add(post, "/api/v1/", "chat", "chat/completions", "completions", "embeddings", "responses")
	add(get, "/api/v1/", "models")
	return paths
}()

// clientMayUse reports whether a client may send method to path on a backend. path must be
// what is forwarded, byte for byte, so that it cannot mean something else there.
func clientMayUse(method, path string) bool {
	if method == http.MethodHead {
		method = http.MethodGet
	}

	// Docker Model Runner: /engines/v1/... or /engines/<engine>/v1/...
	if rest, ok := strings.CutPrefix(path, "/engines/"); ok {
		if engine, after, found := strings.Cut(rest, "/"); found && engine != "v1" {
			if !isPlainID(engine) {
				return false
			}
			rest = after
		}
		path = "/" + rest
		if !strings.HasPrefix(path, "/v1/") {
			return false
		}
	}

	if want, ok := clientPaths[path]; ok {
		return method == want
	}
	if method != http.MethodGet {
		return false
	}
	// One model, whose ID may contain slashes, or one stored response.
	for _, prefix := range []string{"/v1/models/", "/api/v0/models/", "/api/v1/models/"} {
		if id, ok := strings.CutPrefix(path, prefix); ok {
			// LM Studio's download progress is not a model.
			return isPlainID(id) && !strings.HasPrefix(id, "download/")
		}
	}
	id, ok := strings.CutPrefix(path, "/v1/responses/")
	return ok && isPlainID(id) && !strings.Contains(id, "/")
}

// isPlainID reports whether id has only characters that no server decodes, splits or
// cleans into another path.
func isPlainID(id string) bool {
	for segment := range strings.SplitSeq(id, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return strings.IndexFunc(id, func(c rune) bool {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		return !letter && !strings.ContainsRune("-._:@+/", c)
	}) < 0
}

// admitClientPath answers a request for a path its client may not use, and returns false,
// before any endpoint is considered. The route prefix must be in r's context.
func (a *Application) admitClientPath(w http.ResponseWriter, r *http.Request) bool {
	client := domain.ClientFrom(r.Context())
	if client == nil || client.AllowAllPaths || clientMayUse(r.Method, a.stripRoutePrefix(r.Context(), r.URL.Path)) {
		return true
	}
	a.rejectClient(w, r, "", client.Name, http.StatusForbidden, pathNotAllowed)
	return false
}
