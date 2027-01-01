package dashboard

import (
	"encoding/json"
	"net/http"

	"github.com/thushan/olla/internal/config"
)

// SettingsPath is what the page reads its title and links from. It lies in the dashboard's
// own subtree because the links are for those who may see the dashboard, not for clients.
const SettingsPath = DashboardRoute + "settings.json"

type settings struct {
	Title string                 `json:"title,omitempty"`
	Links []config.DashboardLink `json:"links"`
}

// LinksFn returns the links that are in force for the request.
type LinksFn func(r *http.Request) []config.DashboardLink

// WithSettings answers SettingsPath and leaves the rest to next.
func WithSettings(title string, links LinksFn, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != SettingsPath || r.Method != http.MethodGet && r.Method != http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		setSecurityHeaders(w)
		body, err := json.Marshal(settings{Title: title, Links: append([]config.DashboardLink{}, links(r)...)})
		if err != nil {
			http.Error(w, "dashboard settings unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", mimeOverrides[".json"])
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
	})
}
