package activity

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestIdentityAndLifecycle(t *testing.T) {
	store := NewStore()
	proxies := Proxies{netip.MustParsePrefix("127.0.0.1/32")}
	start := func(id, peer, service string) *Request {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/llm/v1/responses", nil)
		req.RemoteAddr = peer
		req.Header.Set("X-User-Id", "opaque-id")
		req.Header.Set("X-Real-IP", "192.0.2.24")
		req.Header.Set("X-Forwarded-For", "203.0.113.8")
		var record *Request
		store.Middleware(proxies)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			record = Start(r.Context(), Record{ID: id, Service: service, Operation: "llm.response"})
		})).ServeHTTP(httptest.NewRecorder(), req)
		if record == nil {
			t.Fatal("missing activity")
		}
		return record
	}
	first := start("first", "127.0.0.1:12345", "llm")
	second := start("second", "198.51.100.1:12345", "jobs")
	view := store.Snapshot(100, 0)
	if len(view.Ongoing) != 2 || view.Ongoing[0].ID != "second" || view.Ongoing[0].UserID != "" || view.Ongoing[0].ClientIP != "198.51.100.1" {
		t.Fatalf("unexpected active records: %+v", view.Ongoing)
	}
	if got := view.Ongoing[1]; got.Status != Received || got.UserID != "opaque-id" || got.ClientIP != "192.0.2.24" {
		t.Fatalf("unexpected trusted identity: %+v", got)
	}
	if got := store.SnapshotService(1, 0, "llm"); got.OngoingTotal != 1 || len(got.Ongoing) != 1 || got.Ongoing[0].ID != "first" {
		t.Fatalf("unexpected ongoing service filter: %+v", got)
	}
	first.Set(Queued, "")
	first.Set(Processing, "worker")
	first.FinishWithUsage(Completed, "", 125, 40)
	second.Finish(Canceled, "")
	view = store.Snapshot(100, 0)
	if len(view.Ongoing) != 0 || len(view.Finished) != 2 || view.Finished[0].ID != "second" || view.Finished[0].TokenUsage != nil {
		t.Fatalf("unexpected terminal order: %+v", view)
	}
	if got := view.Finished[1]; got.WorkerID != "worker" || got.QueuedAt == nil || got.ProcessingAt == nil || got.FinishedAt == nil || got.Status != Completed {
		t.Fatalf("unexpected lifecycle: %+v", got)
	}
	if usage := view.Finished[1].TokenUsage; usage == nil || usage.Input != 125 || usage.Output != 40 {
		t.Fatalf("unexpected token usage: %+v", usage)
	}
	if page := store.Snapshot(1, 1); len(page.Finished) != 1 || page.Finished[0].ID != "first" || page.FinishedTotal != 2 {
		t.Fatalf("unexpected second page: %+v", page)
	}
	if got := store.SnapshotService(1, 0, "llm"); got.FinishedTotal != 1 || len(got.Finished) != 1 || got.Finished[0].ID != "first" {
		t.Fatalf("unexpected finished service filter: %+v", got)
	}
	if got := store.SnapshotService(1, 1, "llm"); got.FinishedTotal != 1 || len(got.Finished) != 0 {
		t.Fatalf("unexpected service pagination: %+v", got)
	}
	t.Cleanup(func() { store.timer.Stop() })
}

func TestFinishedHistoryBounds(t *testing.T) {
	s := NewStore()
	now := time.Now()
	old := now.Add(-retention - time.Second)
	s.finished.PushFront(Record{ID: "expired", FinishedAt: &old})
	if got := s.Snapshot(100, 0).FinishedTotal; got != 0 {
		t.Fatalf("expired records remaining: %d", got)
	}
	for range maxFinishedRecords + 1 {
		s.finished.PushFront(Record{FinishedAt: &now})
	}
	if got := s.Snapshot(100, 0).FinishedTotal; got != maxFinishedRecords {
		t.Fatalf("finished records = %d", got)
	}
}

func TestMaskClientIP(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"192.0.2.24", "192.0.2.xxx"},
		{"::ffff:192.0.2.24", "192.0.2.xxx"},
		{"2001:db8:1234:abcd::7", "2001:db8:1234::/48"},
		{"invalid", ""},
	} {
		if got := MaskClientIP(tc.input); got != tc.want {
			t.Errorf("MaskClientIP(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
