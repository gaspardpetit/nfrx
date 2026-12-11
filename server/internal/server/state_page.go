package server

import (
	_ "embed"
	"html"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gaspardpetit/nfrx/sdk/base/activity"
)

//go:embed state.html
var stateHTML string

// StatePageHandler serves the embedded state page.
func StatePageHandler(operatorTokenAvailable bool, proxies activity.Proxies) http.HandlerFunc {
	page := stateHTML
	if operatorTokenAvailable {
		page = strings.Replace(page, `data-operator-token="false"`, `data-operator-token="true"`, 1)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if proxies.Trusts(r) {
			name := viewerHeader(r.Header, "X-User-Name", 256)
			if decoded, err := url.PathUnescape(name); err == nil && utf8.ValidString(decoded) && strings.IndexFunc(decoded, unicode.IsControl) < 0 {
				name = strings.TrimSpace(decoded)
			}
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
