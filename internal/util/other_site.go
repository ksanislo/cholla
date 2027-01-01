package util

import "net/http"

// FromOtherSite reports whether a browser says that it sends the request for a page of another
// site, also one of the same domain. Unlike with an Origin that includes images and links.
// Programs and older browsers say nothing.
func FromOtherSite(h http.Header) bool {
	site := h.Get("Sec-Fetch-Site")
	return site == "cross-site" || site == "same-site"
}
