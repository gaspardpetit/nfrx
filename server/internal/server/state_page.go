package server

import (
	_ "embed"
	"net/http"
	"strings"
)

//go:embed state.html
var stateHTML string

// StatePageHandler serves the embedded state page.
func StatePageHandler(activityStateAccess bool) http.HandlerFunc {
	page := stateHTML
	if activityStateAccess {
		page = strings.Replace(page, `id="activity" data-access=""`, `id="activity" data-access="state"`, 1)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	}
}
