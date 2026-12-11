package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gaspardpetit/nfrx/sdk/base/activity"
	"github.com/gaspardpetit/nfrx/server/internal/config"
)

func TestClientActivityJobsAndOperatorAccess(t *testing.T) {
	handler := New(config.ServerConfig{
		APIKey: "client-key", ClientKey: "worker-key", ActivityAPIKey: "operator-key",
		ActivityHTTPRoles: []string{"operator"}, ActivityTrustedProxies: []string{"127.0.0.1"},
	}, nil, nil)
	request := func(method, path, key, peer, role string, payload string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.RemoteAddr = peer
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-User-Roles", role)
		req.Header.Set("X-User-Id", "opaque-user")
		req.Header.Set("X-Real-IP", "192.0.2.24")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	const feed = "/api/state/activity"
	const direct = "198.51.100.55:12345"
	const proxy = "127.0.0.1:12345"
	if got := request(http.MethodGet, feed, "client-key", direct, "operator", ""); got.Code != http.StatusOK ||
		got.Header().Get("X-NFRX-Activity-Identity") != "" {
		t.Fatalf("untrusted role access: %d", got.Code)
	}
	if got := request(http.MethodGet, feed, "", proxy, "", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous trusted proxy access: %d", got.Code)
	}
	if got := request(http.MethodGet, feed, "", proxy, "operator", ""); got.Code != http.StatusOK {
		t.Fatalf("operator proxy access: %d", got.Code)
	}
	snapshot := func() activity.Snapshot {
		t.Helper()
		rec := request(http.MethodGet, feed, "operator-key", direct, "", "")
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("activity response = %d, %q", rec.Code, rec.Header().Get("Cache-Control"))
		}
		if bytes.Contains(rec.Body.Bytes(), []byte("sensitive-payload")) {
			t.Fatal("activity contains job metadata")
		}
		var view activity.Snapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}

	created := request(http.MethodPost, "/api/jobs", "client-key", proxy, "",
		`{"type":"ocr.extract","metadata":{"example":"sensitive-payload"}}`)
	var job struct {
		ID string `json:"job_id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &job); created.Code != http.StatusOK || err != nil || job.ID == "" {
		t.Fatalf("create job: %d %s", created.Code, created.Body)
	}
	if got := snapshot().Ongoing; len(got) != 1 || got[0].Status != activity.Queued ||
		got[0].ID != job.ID || got[0].UserID != "opaque-user" || got[0].ClientIP != "192.0.2.24" {
		t.Fatalf("queued activity = %+v", got)
	}
	checkRedacted := func() {
		t.Helper()
		result := request(http.MethodGet, feed, "client-key", direct, "operator", "")
		if result.Code != http.StatusOK || result.Header().Get("X-NFRX-Activity-Identity") != "" ||
			!bytes.Contains(result.Body.Bytes(), []byte("192.0.2.xxx")) ||
			bytes.Contains(result.Body.Bytes(), []byte("192.0.2.24")) ||
			bytes.Contains(result.Body.Bytes(), []byte("opaque-user")) {
			t.Fatalf("state client did not receive masked activity: %d %s", result.Code, result.Body)
		}
	}
	checkRedacted()
	claimed := request(http.MethodPost, "/api/jobs/claim", "worker-key", direct, "", `{"worker_id":"ocr-worker","types":["ocr.extract"]}`)
	if claimed.Code != http.StatusOK {
		t.Fatalf("claim job: %d %s", claimed.Code, claimed.Body)
	}
	if got := snapshot().Ongoing; len(got) != 1 || got[0].Status != activity.Processing || got[0].WorkerID != "ocr-worker" {
		t.Fatalf("processing activity = %+v", got)
	}
	finished := request(http.MethodPost, "/api/jobs/"+job.ID+"/status", "worker-key", direct, "", `{"state":"completed"}`)
	if finished.Code != http.StatusOK {
		t.Fatalf("finish job: %d %s", finished.Code, finished.Body)
	}
	view := snapshot()
	if len(view.Ongoing) != 0 || len(view.Finished) != 1 || view.Finished[0].Status != activity.Completed || view.Finished[0].FinishedAt == nil {
		t.Fatalf("finished activity = %+v", view)
	}
	checkRedacted()
	state := request(http.MethodGet, "/api/state", "client-key", proxy, "", "")
	if state.Code != http.StatusOK || bytes.Contains(state.Body.Bytes(), []byte("opaque-user")) {
		t.Fatalf("unexpected public state response: %d", state.Code)
	}
}

func TestClientActivityUsesStateAccessWithoutIdentity(t *testing.T) {
	handler := New(config.ServerConfig{
		APIKey: "state-key", APIHTTPRoles: []string{"admin"},
		ActivityTrustedProxies: []string{"127.0.0.1"},
	}, nil, nil)
	request := func(method, path, key, role, payload string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-User-Roles", role)
		req.Header.Set("X-User-Id", "opaque-user")
		req.Header.Set("X-Real-IP", "192.0.2.24")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	const feed = "/api/state/activity"
	for _, tc := range []struct {
		name, key, role string
		want            int
	}{
		{"anonymous", "", "", http.StatusUnauthorized},
		{"state key", "state-key", "", http.StatusOK},
		{"state role", "", "admin", http.StatusOK},
		{"operator key", "operator-key", "", http.StatusUnauthorized},
		{"operator role", "", "operator", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"/api/state", feed} {
				if got := request(http.MethodGet, path, tc.key, tc.role, ""); got.Code != tc.want {
					t.Fatalf("%s returned %d, want %d", path, got.Code, tc.want)
				}
			}
		})
	}
	created := request(http.MethodPost, "/api/jobs", "state-key", "", `{"type":"ocr.extract"}`)
	if created.Code != http.StatusOK {
		t.Fatalf("create job: %d %s", created.Code, created.Body)
	}
	result := request(http.MethodGet, feed, "", "admin", "")
	if result.Code != http.StatusOK || result.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("activity response: %d %q", result.Code, result.Header().Get("Cache-Control"))
	}
	if !bytes.Contains(result.Body.Bytes(), []byte("192.0.2.xxx")) ||
		bytes.Contains(result.Body.Bytes(), []byte("192.0.2.24")) || bytes.Contains(result.Body.Bytes(), []byte(`"user_id"`)) {
		t.Fatalf("activity response contains client identity: %s", result.Body)
	}
	var view activity.Snapshot
	if err := json.Unmarshal(result.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Ongoing) != 1 || view.Ongoing[0].Status != activity.Queued ||
		view.Ongoing[0].Operation != "ocr.extract" {
		t.Fatalf("unexpected activity: %+v", view)
	}
	page := request(http.MethodGet, "/state", "", "", "")
	if !strings.Contains(page.Body.String(), `id="activity" data-operator-token="false"`) {
		t.Fatal("dashboard is missing its state access mode")
	}
}

func TestClientActivityStateAccessBehindProxy(t *testing.T) {
	handler := New(config.ServerConfig{}, nil, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/state/activity", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("state access with proxy-only authorization = %d", rec.Code)
	}
}
