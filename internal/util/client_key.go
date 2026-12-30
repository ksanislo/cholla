package util

import (
	"net/http"
	"strings"

	"github.com/thushan/olla/internal/core/constants"
)

// ClientKey returns the key a client sent as a bearer token or, failing that, X-Api-Key.
func ClientKey(h http.Header) string {
	auth := strings.TrimSpace(h.Get(constants.HeaderAuthorization))
	if scheme, token, ok := strings.Cut(auth, " "); ok && strings.EqualFold(scheme, "bearer") {
		if token = strings.TrimSpace(token); token != "" {
			return token
		}
	}
	return strings.TrimSpace(h.Get(constants.HeaderXAPIKey))
}
