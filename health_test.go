package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/core/constants"
)

func TestAskHealth(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != constants.DefaultHealthCheckEndpoint {
			status = http.StatusNotFound
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	// It must not be asked through a proxy.
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:9")

	for _, host := range []string{"127.0.0.1", "0.0.0.0"} {
		file := filepath.Join(t.TempDir(), "cholla.yaml")
		require.NoError(t, os.WriteFile(file, fmt.Appendf(nil, "server: {host: %s, port: %s}\n", host, port), 0o600))
		status = http.StatusOK
		require.NoError(t, askHealth(file))
		status = http.StatusServiceUnavailable
		assert.ErrorContains(t, askHealth(file), "503")
	}

	require.Error(t, askHealth(filepath.Join(t.TempDir(), "missing.yaml")))
}
