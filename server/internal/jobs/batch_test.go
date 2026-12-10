package jobs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/gaspardpetit/nfrx/server/internal/transfer"
)

func batchTestRouter(t *testing.T, ttl time.Duration) (*Registry, http.Handler) {
	t.Helper()
	reg := NewRegistry(transfer.NewRegistry(time.Minute), 0, ttl)
	router := chi.NewRouter()
	reg.RegisterRoutes(router)
	t.Cleanup(func() {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		for _, batch := range reg.batches {
			batch.stopIdleTimer()
			if batch.retainTimer != nil {
				batch.retainTimer.Stop()
			}
		}
	})
	return reg, router
}

func batchTestRequest[T any](t *testing.T, router http.Handler, method, path, body string, status int) T {
	t.Helper()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if w.Code != status {
		t.Fatalf("%s %s: got %d, want %d, body %s", method, path, w.Code, status, w.Body)
	}
	var result T
	if status != http.StatusNoContent {
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func batchTestEvent(t *testing.T, scanner *bufio.Scanner, kind string) batchView {
	t.Helper()
	if !scanner.Scan() || scanner.Text() != "event: "+kind {
		t.Fatalf("expected %s event, got %q (%v)", kind, scanner.Text(), scanner.Err())
	}
	if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "data: ") {
		t.Fatalf("expected event data, got %q (%v)", scanner.Text(), scanner.Err())
	}
	var view batchView
	if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &view); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() || scanner.Text() != "" {
		t.Fatal("invalid event terminator")
	}
	return view
}

func TestJobBatchWindowEventsAndCancellation(t *testing.T) {
	reg, router := batchTestRouter(t, 0)
	server := httptest.NewServer(router)
	defer server.Close()
	batch := batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches",
		`{"max_active_jobs":1,"jobs":[{"type":"ocr.extract","client_reference":"page-0"},
		{"type":"ocr.extract","client_reference":"page-1"},{"type":"ocr.extract","client_reference":"page-2"},
		{"type":"ocr.extract","client_reference":"page-3"}]}`, http.StatusAccepted)
	if batch.Active != 1 || batch.Pending != 3 || batch.Items[1].JobID != "" {
		t.Fatalf("unexpected initial batch: %+v", batch)
	}
	path := "/jobs/batches/" + batch.ID
	first := batch.Items[0].JobID
	job, _ := reg.claimNext([]string{"ocr.extract"}, "ocr-a", "")
	if job == nil || job.ID != first {
		t.Fatalf("ordinary worker could not claim first job: %+v", job)
	}
	view := batchTestRequest[JobView](t, router, http.MethodGet, "/jobs/"+first, "", http.StatusOK)
	if view.BatchID != batch.ID || view.ClientReference != "page-0" || view.Status != StatusClaimed {
		t.Fatalf("unexpected ordinary job view: %+v", view)
	}
	if extra, _ := reg.claimNext([]string{"ocr.extract"}, "ocr-b", ""); extra != nil {
		t.Fatalf("window admitted a second job: %+v", extra)
	}

	payload := batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/"+first+"/payload", "", http.StatusOK)
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get(server.URL + path + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	scanner := bufio.NewScanner(response.Body)
	initial := batchTestEvent(t, scanner, "snapshot")
	if info := initial.Items[0].Payloads["payload"]; info == nil || info.ChannelID != payload["channel_id"] {
		t.Fatalf("snapshot omitted the previously opened channel: %+v", initial.Items[0])
	}

	batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/"+first+"/status",
		`{"state":"completed"}`, http.StatusOK)
	update := batchTestEvent(t, scanner, "update")
	if update.Active != 1 || update.Pending != 2 || update.Completed != 1 || len(update.Items) != 2 {
		t.Fatalf("completion did not admit the next item: %+v", update)
	}
	second := update.Items[1].JobID
	batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/"+second+"/cancel", "", http.StatusOK)
	update = batchTestEvent(t, scanner, "update")
	if update.Canceled != 1 || update.Pending != 1 || len(update.Items) != 2 || update.Items[1].JobID == "" {
		t.Fatalf("individual job cancellation did not advance the batch: %+v", update)
	}
	third, _ := reg.claimNext([]string{"ocr.extract"}, "ocr-a", "")
	if third == nil || third.ID != update.Items[1].JobID {
		t.Fatalf("ordinary worker could not claim third job: %+v", third)
	}
	transferInfo := batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/"+third.ID+"/payload", "", http.StatusOK)
	final := batchTestRequest[batchView](t, router, http.MethodPost, path+"/cancel", "", http.StatusOK)
	if final.Status != StatusCanceled || final.Canceled != 3 || final.Completed != 1 || final.Active != 0 ||
		final.Pending != 0 || final.Items[3].JobID != "" || final.Items[3].Status != StatusCanceled {
		t.Fatalf("batch cancellation did not preserve the completed job and cancel the rest: %+v", final)
	}
	if _, err := reg.transfer.Attach(transferInfo["channel_id"], transfer.Writer, nil); err != transfer.ErrNotFound {
		t.Fatalf("canceled job left a pending payload channel: %v", err)
	}
	batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/"+third.ID+"/result", "", http.StatusConflict)
	if extra, _ := reg.claimNext(nil, "", ""); extra != nil {
		t.Fatalf("canceled batch still has claimable jobs: %+v", extra)
	}
}

func TestJobBatchExpiresAfterLastWatcherDisconnects(t *testing.T) {
	const ttl = 100 * time.Millisecond
	_, router := batchTestRouter(t, ttl)
	server := httptest.NewServer(router)
	defer server.Close()
	batch := batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches",
		`{"jobs":[{"type":"ocr.extract","client_reference":"page"}]}`, http.StatusAccepted)
	path := "/jobs/batches/" + batch.ID
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get(server.URL + path + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	batchTestEvent(t, bufio.NewScanner(response.Body), "snapshot")
	time.Sleep(2 * ttl)
	view := batchTestRequest[batchView](t, router, http.MethodGet, path, "", http.StatusOK)
	if view.Status != StatusRunning || view.Items[0].Status != StatusQueued {
		t.Fatalf("live batch stream did not protect its regular job from expiry: %+v", view)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		view = batchTestRequest[batchView](t, router, http.MethodGet, path, "", http.StatusOK)
		if view.Status == StatusCanceled && view.CancelCode == "client_inactive" && view.Canceled == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("abandoned batch did not expire: %+v", view)
}

func TestJobBatchThousandDescriptorsWithinWindow(t *testing.T) {
	reg, router := batchTestRouter(t, 0)
	descriptors := make([]batchDescriptor, maxBatchItems)
	for index := range descriptors {
		descriptors[index] = batchDescriptor{
			ClientReference:  fmt.Sprintf("page-%d", index),
			CreateJobRequest: CreateJobRequest{Type: "ocr.extract"},
		}
	}
	body, err := json.Marshal(createBatchRequest{Jobs: descriptors})
	if err != nil {
		t.Fatal(err)
	}
	batch := batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches", string(body), http.StatusAccepted)
	if batch.Total != maxBatchItems || batch.Active != defaultBatchWindow || batch.Pending != maxBatchItems-defaultBatchWindow {
		t.Fatalf("unexpected 1,000-item batch counts: total=%d active=%d pending=%d", batch.Total, batch.Active, batch.Pending)
	}
	reg.mu.Lock()
	jobs, queued := len(reg.jobs), len(reg.queue)
	reg.mu.Unlock()
	if jobs != defaultBatchWindow || queued != defaultBatchWindow {
		t.Fatalf("materialized %d jobs, %d queued", jobs, queued)
	}
}

func TestJobBatchRejectsInvalidDescriptors(t *testing.T) {
	_, router := batchTestRouter(t, 0)
	for _, body := range []string{
		`{"jobs":[]}`,
		`{"jobs":[{"type":"ocr.extract","client_reference":"page"}],"max_active_jobs":0}`,
		`{"jobs":[{"type":"ocr.extract","client_reference":"page"},{"type":"ocr.extract","client_reference":"page"}]}`,
		`{"jobs":[{"type":"ocr.extract","client_reference":"page"}]} {}`,
	} {
		batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/batches", body, http.StatusBadRequest)
	}
	batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/batches", strings.Repeat(" ", maxBatchBody+1), http.StatusRequestEntityTooLarge)
}

func TestBatchIdempotencyAndState(t *testing.T) {
	reg, router := batchTestRouter(t, 0)
	key := "bfbe85c6-9252-48d4-96fa-7ebbf6eb1421"
	body := `{"max_active_jobs":1,"jobs":[{"type":"ocr.extract","client_reference":"sensitive-reference","metadata":{"note":"sensitive-metadata"}},{"type":"ocr.extract","client_reference":"other"}]}`
	request := func(credential, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/jobs/batches", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+credential)
		req.Header.Set("Idempotency-Key", key)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		return recorder
	}
	const callers = 8
	responses := make(chan *httptest.ResponseRecorder, callers)
	for range callers {
		go func() { responses <- request("credential-a", body) }()
	}
	var id string
	for range callers {
		response := <-responses
		var view batchView
		if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &view) != nil {
			t.Fatalf("unexpected retry: %d %s", response.Code, response.Body)
		}
		if id == "" {
			id = view.ID
		}
		if view.ID != id {
			t.Fatalf("same key created multiple batches: %q and %q", id, view.ID)
		}
	}
	if response := request("credential-a", body+" "); response.Code != http.StatusConflict {
		t.Fatalf("different body did not conflict: %d %s", response.Code, response.Body)
	}
	if response := request("credential-b", body); response.Code != http.StatusAccepted || strings.Contains(response.Body.String(), id) {
		t.Fatalf("another credential shared the idempotency scope: %d %s", response.Code, response.Body)
	}
	state := reg.StateSnapshot().Batches
	if state.Running != 2 || state.Pending != 2 || state.Active != 2 || len(state.Recent) != 2 {
		t.Fatalf("unexpected batch state: %+v", state)
	}
	serialized, err := json.Marshal(state)
	if err != nil || strings.Contains(string(serialized), "sensitive") {
		t.Fatalf("batch state disclosed descriptor content: %s, %v", serialized, err)
	}
	batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches/"+id+"/cancel", "", http.StatusOK)
	if response := request("credential-a", body); response.Code != http.StatusAccepted ||
		!strings.Contains(response.Body.String(), id) || !strings.Contains(response.Body.String(), `"status":"canceled"`) {
		t.Fatalf("canceling did not retain the retry key and state: %d %s", response.Code, response.Body)
	}
}
