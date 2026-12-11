package server

import (
	_ "embed"
	"html"
	"net/http"
	"strings"

	"github.com/gaspardpetit/nfrx/sdk/base/activity"
)

//go:embed state.html
var stateHTML string

// StatePageHandler serves the embedded state page.
func StatePageHandler(activityStateAccess bool, proxies activity.Proxies) http.HandlerFunc {
	page := stateHTML
	if activityStateAccess {
		page = strings.Replace(page, `id="activity" data-access=""`, `id="activity" data-access="state"`, 1)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if proxies.Trusts(r) {
			name := viewerHeader(r.Header, "X-User-Name", 256)
			roles := viewerHeader(r.Header, "X-User-Roles", 2048)
			if name != "" || roles != "" {
				viewer := `<div class="viewer" aria-label="Current user">`
				if name != "" {
					viewer += `<strong>` + html.EscapeString(name) + `</strong>`
				}
				if roles != "" {
					viewer += `<span class="muted">Roles: ` + html.EscapeString(roles) + `</span>`
				}
				_, _ = w.Write([]byte(strings.Replace(page, "<!-- current-viewer -->", viewer+"</div>", 1)))
				return
			}
		}
		_, _ = w.Write([]byte(page))
	}
}

func viewerHeader(headers http.Header, name string, maxBytes int) string {
	values := headers.Values(name)
	if len(values) != 1 || len(values[0]) > maxBytes {
		return ""
	}
	return strings.TrimSpace(values[0])
}
