package util

import (
	"net/http"
	"strings"
)

// ViaProxy reports whether any header says that a proxy passed the request on, even one
// without a value or in the spelling with underscores.
func ViaProxy(h http.Header) bool {
	for name := range h {
		name = strings.ToLower(strings.ReplaceAll(name, "_", "-"))
		switch name {
		case "forwarded", "via", "x-real-ip", "x-client-ip", "x-cluster-client-ip", "x-original-forwarded-for",
			"x-proxied-by", "x-envoy-external-address", "true-client-ip", "cf-connecting-ip", "fastly-client-ip":
			return true
		}
		if strings.HasPrefix(name, "x-forwarded") {
			return true
		}
	}
	return false
}
