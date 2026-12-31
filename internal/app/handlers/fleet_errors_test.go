package handlers

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/domain"
)

func TestTextForPeers(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		// what says something about the failure stays
		"needs 12/24 GiB, 12 / 24 now":                     "needs 12/24 GiB, 12 / 24 now",
		"only 3 tokens/s with llama/Qwen-3 and qwen3:32b":  "only 3 tokens/s with llama/Qwen-3 and qwen3:32b",
		"at 12:30, or 2026-05-04T12:30:01Z, driver 550.54": "at 12:30, or 2026-05-04T12:30:01Z, driver 550.54",
		"std::bad_alloc: n_ctx: 4096, and/or 50%/s":        "std::bad_alloc: n_ctx: 4096, and/or 50%/s",
		"see ./logs/x and ../y/z":                          "see ./logs/x and ../y/z",
		"":                                                 "",
		// paths
		"cannot open /srv/m/big.gguf: no such file": "cannot open big.gguf: no such file",
		"cannot open:/srv/m/big.gguf":               "cannot open:big.gguf",
		`cannot open C:\models\x\big.gguf.`:         "cannot open big.gguf.",
		"cannot open D:/models/big.gguf":            "cannot open big.gguf",
		`cannot open \\nas\share\big.gguf`:          "cannot open big.gguf",
		"cannot open ~/m/big.gguf, --model=/a/b/c/": "cannot open big.gguf, --model=c",
		`"/srv/my models/big one.gguf" is broken`:   `"big one.gguf" is broken`,
		`'C:\my models\big.gguf' is broken`:         `'big.gguf' is broken`,
		"(/srv/m/a) /srv/m/b /srv/m/c":              "(a) b c",
		// addresses
		"get https://user:pw@files.example/a?key=x failed":  "get failed",
		"file:///srv/m/big.gguf is broken":                  "is broken",
		"dial tcp 192.0.2.7:8080: connection refused":       "dial tcp connection refused",
		"read 192.0.2.7:5->192.0.2.8:80 failed":             "read > failed",
		"no answer from 192.0.2.7/v1/models":                "no answer from",
		"no answer from (192.0.2.7), 192.0.2.8.":            "no answer from (),",
		"no answer from gpu-box.example:8080/v1?key=x":      "no answer from",
		"no answer from localhost:11434: refused":           "no answer from refused",
		"no answer from [2001:db8::1]:8080 or fe80::1%eth0": "no answer from or",
		"no answer from 2001:db8::1: refused":               "no answer from refused",
		// a text that was cut off
		"cannot reach 192.0.2...": "cannot reach ...",
		"cannot load hush-7...":   "cannot load ...",
		"...":                     "...",
		// hidden models
		"cannot open /srv/m/Hush-70B-Q4.gguf": "",
		"no room for owner/hush-70b:latest":   "",
		"no room for HushAlias":               "",
		"cannot open /srv/hush-70b/big.gguf":  "cannot open big.gguf",
	} {
		assert.Equal(t, want, textForPeers(text, []string{"owner/hush-70b:latest", "hushalias"}), text)
	}
}

func TestFleetHosts_CleansErrors(t *testing.T) {
	t.Parallel()
	f := newFleetOfHosts()
	said := f.ready.Availability
	setErrors := func(folder string) {
		failed := func(file string) *domain.LoadError {
			return &domain.LoadError{Code: "failed", Message: "cannot open /srv/" + folder + "/" + file, At: time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)}
		}
		said.SetInstalled([]domain.InstalledModel{
			{Name: "Big", Loaded: true}, {Name: "Small", ModelTraits: domain.ModelTraits{Error: failed("small.gguf")}},
			{Name: "Other", ModelTraits: domain.ModelTraits{Error: failed("filter-secret.gguf")}},
		})
		said.SetBackend(domain.BackendState{
			At: time.Now(), Loaded: []string{"big"}, Error: failed("x.gguf"), Blocked: &domain.Blocked{Reason: "gpu-box:8080 has the card"},
		})
	}
	setErrors("one")
	report, body, _ := f.ask(t.Context(), gateway(true), "?hosts=")
	assert.NotContains(t, body, "secret")
	details := report.Hosts[1].Details
	require.NotNil(t, details)
	assert.Equal(t, "cannot open x.gguf", details.Host.Error.Message)
	assert.Equal(t, "has the card", details.Host.Blocked.Reason)
	require.Len(t, details.Models, 3)
	assert.Equal(t, []string{"failed", ""}, []string{details.Models[1].Error.Code, details.Models[1].Error.Message})
	assert.Equal(t, "cannot open small.gguf", details.Models[2].Error.Message)
	assert.Equal(t, "cannot open /srv/one/x.gguf", hostStatus(f.ready).Error.Message, "the own dashboard still has all of it")

	setErrors("two")
	again, _, _ := f.ask(t.Context(), gateway(true), "?hosts=")
	assert.Equal(t, report.HostsRevision, again.HostsRevision, "what is not told is no news")
}
