package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gaspardpetit/nfrx/server/internal/config"
)

func TestStatePageViewerUsesTrustedProxyHeaders(t *testing.T) {
	handler := New(config.ServerConfig{
		ActivityTrustedProxies: []string{"127.0.0.1"},
	}, nil, nil)
	for _, tc := range []struct {
		peer    string
		visible bool
	}{
		{"127.0.0.1:1234", true},
		{"192.0.2.7:1234", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "/state", nil)
		req.RemoteAddr = tc.peer
		req.Header.Set("X-User-Name", "Petit%2C%20Gaspard%20%3Cviewer%3E")
		req.Header.Set("X-User-Roles", "api,client")
		req.Header.Set("X-User-Email", "viewer@example.com")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		page := rec.Body.String()
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("dashboard cache policy: %s", rec.Header().Get("Cache-Control"))
		}
		if strings.Contains(page, "<viewer>") || strings.Contains(page, "viewer@example.com") {
			t.Fatal("unexpected raw identity in page")
		}
		if strings.Contains(page, "Petit, Gaspard &lt;viewer&gt;") != tc.visible ||
			strings.Contains(page, "Roles: api,client") != tc.visible {
			t.Fatalf("incorrect identity visibility for %s", tc.peer)
		}
	}
}
