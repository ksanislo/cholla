package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thushan/olla/internal/version"
)

func TestVersionHandler(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	(&Application{}).versionHandler(w, httptest.NewRequest(http.MethodGet, "/version", http.NoBody))
	var got VersionResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "Cholla", got.Name)
	assert.Equal(t, version.Version, got.Version)
	assert.Equal(t, "Olla "+version.UpstreamVersion, got.BasedOn)
	assert.NotEqual(t, got.Links["homepage"], got.Links["upstream"])
}
