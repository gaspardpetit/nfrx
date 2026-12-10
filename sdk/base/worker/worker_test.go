package worker

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
)

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf(msg)
}

func TestScoreSchedulerLeastBusy(t *testing.T) {
	reg := NewRegistry()
	w1 := &Worker{ID: "w1", Labels: map[string]bool{"m": true}, InFlight: 1, MaxConcurrency: 2}
	w2 := &Worker{ID: "w2", Labels: map[string]bool{"m": true}, InFlight: 0, MaxConcurrency: 1}
	reg.Add(w1)
	reg.Add(w2)
	sched := NewScoreScheduler(reg, DefaultExactMatchScorer{})
	w, err := sched.PickWorker("m")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if w.ID != "w2" {
		t.Fatalf("expected w2, got %s", w.ID)
	}
}

func TestMinScoreThreshold(t *testing.T) {
	reg := NewRegistry()
	// Two capacity-available workers with no matching models (score 0)
	w1 := &Worker{ID: "w1", Labels: map[string]bool{}, InFlight: 1, MaxConcurrency: 2}
	w2 := &Worker{ID: "w2", Labels: map[string]bool{}, InFlight: 0, MaxConcurrency: 1}
	reg.Add(w1)
	reg.Add(w2)
	// With MinScore 1.0, nothing qualifies
	s1 := NewScoreSchedulerWithMinScore(reg, DefaultExactMatchScorer{}, 1.0)
	if _, err := s1.PickWorker("m"); err == nil {
		t.Fatalf("expected no worker with minScore 1.0")
	}
	// With MinScore 0.0, we accept score 0 and pick least busy (w2)
	s2 := NewScoreSchedulerWithMinScore(reg, DefaultExactMatchScorer{}, 0.0)
	w, err := s2.PickWorker("m")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if w.ID != "w2" {
		t.Fatalf("expected w2, got %s", w.ID)
	}
}

func TestMetricsSnapshotBasic(t *testing.T) {
	reg := NewMetricsRegistry("v", "sha", "date", func() string { return "" })
	reg.UpsertWorker("w1", "w1", "1", "", "", 1, 0, []string{"m"})
	reg.SetWorkerHostInfo("w1", map[string]string{
		"hostname":        "box1",
		"os_name":         "windows",
		"os_version":      "11",
		"backend_family":  "ollama",
		"backend_version": "0.9.6",
	})
	reg.RecordJobStart("w1")
	reg.RecordJobEnd("w1", "m", 10*time.Millisecond, 1, 2, 0, true, "")
	reg.RecordHeartbeat("w1", 12.5, 43.75)
	reg.AddWorkerTokens("w1", "in", 123)
	reg.AddWorkerTokens("w1", "out", 456)
	snap := reg.Snapshot()
	if len(snap.Workers) != 1 || snap.Server.JobsCompletedTotal != 1 {
		t.Fatalf("bad snapshot %+v", snap)
	}
	if snap.Workers[0].HostInfo.Hostname != "box1" || snap.Workers[0].HostInfo.OSName != "windows" || snap.Workers[0].HostInfo.OSVersion != "11" || snap.Workers[0].HostInfo.WorkerVersion != "1" || snap.Workers[0].HostCPUPercent != 12.5 || snap.Workers[0].HostRAMUsedPercent != 43.75 || snap.Workers[0].InputTokensTotal != 123 || snap.Workers[0].OutputTokensTotal != 456 {
		t.Fatalf("bad host snapshot %+v", snap.Workers[0])
	}
}

func TestModelSnapshotAggregatesSharedSlotsAndWork(t *testing.T) {
	reg := NewRegistry()
	reg.Add(&Worker{ID: "a", Labels: map[string]bool{"chat": true, "embed": true}, MaxConcurrency: 2, InFlight: 1})
	reg.Add(&Worker{ID: "b", Labels: map[string]bool{"chat": true}, MaxConcurrency: 3, InFlight: 2})
	metrics := NewMetricsRegistry("", "", "", nil)
	metrics.RecordJobEnd("a", "chat", time.Millisecond, 10, 5, 0, true, "")
	metrics.RecordJobEnd("b", "chat", time.Millisecond, 20, 7, 0, true, "")
	metrics.RecordJobEnd("b", "chat", time.Millisecond, 0, 0, 0, false, "upstream_error")
	models := metrics.SnapshotWithModels(reg.ModelCapacity(false)).Models
	if len(models) != 2 {
		t.Fatalf("unexpected models: %+v", models)
	}
	chat := ModelCount{Name: "chat", Workers: 2, AvailableSlots: 2, UsedSlots: 3,
		CompletedTotal: 2, FailedTotal: 1, InputTokensTotal: 30, OutputTokensTotal: 12}
	embed := ModelCount{Name: "embed", Workers: 1, AvailableSlots: 1, UsedSlots: 1}
	if models[0] != chat || models[1] != embed {
		t.Fatalf("unexpected model aggregates: %+v", models)
	}
	if got := reg.ModelCapacity(true)["chat"]; got.AvailableSlots != 0 || got.UsedSlots != 3 {
		t.Fatalf("unexpected capacity while draining: %+v", got)
	}
}

func TestWSRegisterStoresWorkerName(t *testing.T) {
	reg := NewRegistry()
	mx := NewMetricsRegistry("test", "", "", func() string { return "" })
	srv := httptest.NewServer(WSHandler(reg, mx, "", nil))
	defer srv.Close()
	ctx := context.Background()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1)
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close(websocket.StatusNormalClosure, "") }()
	rm := ctrl.RegisterMessage{Type: "register", WorkerID: "w1abcdef", WorkerName: "Alpha", Models: []string{"m"}, MaxConcurrency: 1}
	b, _ := json.Marshal(rm)
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write: %v", err)
	}
	for i := 0; i < 50; i++ {
		reg.mu.RLock()
		w, ok := reg.workers["w1abcdef"]
		reg.mu.RUnlock()
		if ok {
			if w.Name != "Alpha" {
				t.Fatalf("expected Alpha, got %s", w.Name)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWSRegisterAndHeartbeatStoreHostTelemetry(t *testing.T) {
	reg := NewRegistry()
	mx := NewMetricsRegistry("test", "", "", func() string { return "" })
	srv := httptest.NewServer(WSHandler(reg, mx, "", nil))
	defer srv.Close()
	ctx := context.Background()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1)
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close(websocket.StatusNormalClosure, "") }()
	rm := ctrl.RegisterMessage{
		Type:           "register",
		WorkerID:       "w1abcdef",
		WorkerName:     "Alpha",
		Models:         []string{"m"},
		MaxConcurrency: 1,
		Version:        "v1.2.3",
		BuildSHA:       "abc123",
		BuildDate:      "2026-03-09",
		AgentConfig: map[string]string{
			"hostname":        "box1",
			"os_name":         "windows",
			"os_version":      "11",
			"backend_family":  "llama.cpp",
			"backend_version": "b4514",
		},
	}
	b, _ := json.Marshal(rm)
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write: %v", err)
	}
	idleGPU := 0.0
	hb, _ := json.Marshal(ctrl.HeartbeatMessage{
		Type:               "heartbeat",
		HostGPUPercent:     &idleGPU,
		TS:                 time.Now().Unix(),
		HostCPUPercent:     22.5,
		HostRAMUsedPercent: 67.25,
	})
	if err := c.Write(ctx, websocket.MessageText, hb); err != nil {
		t.Fatalf("heartbeat write: %v", err)
	}
	for i := 0; i < 50; i++ {
		snap := mx.Snapshot()
		if len(snap.Workers) == 1 {
			w := snap.Workers[0]
			if w.Version == "v1.2.3" && w.HostInfo.Hostname == "box1" && w.HostInfo.BackendFamily == "llama.cpp" && w.HostInfo.BackendVersion == "b4514" && w.HostCPUPercent == 22.5 && w.HostRAMUsedPercent == 67.25 && w.HostGPUPercent != nil && *w.HostGPUPercent == 0 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("worker snapshot not updated: %+v", mx.Snapshot())
}

func TestStatusUpdateMergesHostInfoWithoutClearingExistingFields(t *testing.T) {
	reg := NewRegistry()
	mx := NewMetricsRegistry("test", "", "", func() string { return "" })
	srv := httptest.NewServer(WSHandler(reg, mx, "", nil))
	defer srv.Close()
	ctx := context.Background()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1)
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close(websocket.StatusNormalClosure, "") }()
	rm := ctrl.RegisterMessage{
		Type:           "register",
		WorkerID:       "w1abcdef",
		WorkerName:     "Alpha",
		Models:         []string{"m"},
		MaxConcurrency: 1,
		Version:        "v1.2.3",
		AgentConfig: map[string]string{
			"hostname":   "box1",
			"os_name":    "ubuntu",
			"os_version": "24.04",
		},
	}
	b, _ := json.Marshal(rm)
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write register: %v", err)
	}
	su, _ := json.Marshal(ctrl.StatusUpdateMessage{
		Type:           "status_update",
		MaxConcurrency: 1,
		Status:         "idle",
		AgentConfig: map[string]string{
			"backend_family":  "ollama",
			"backend_version": "0.18.3",
		},
	})
	if err := c.Write(ctx, websocket.MessageText, su); err != nil {
		t.Fatalf("write status update: %v", err)
	}
	for i := 0; i < 50; i++ {
		snap := mx.Snapshot()
		if len(snap.Workers) == 1 {
			w := snap.Workers[0]
			if w.HostInfo.Hostname == "box1" && w.HostInfo.OSName == "ubuntu" && w.HostInfo.BackendFamily == "ollama" && w.HostInfo.BackendVersion == "0.18.3" {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("worker snapshot not updated after status update: %+v", mx.Snapshot())
}

func TestMetricsRegistryRace(t *testing.T) {
	reg := NewMetricsRegistry("v", "sha", "date", func() string { return "" })
	reg.UpsertWorker("w", "w", "1", "", "", 1, 0, []string{"m"})
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				reg.RecordHeartbeat("w", 0, 0)
				reg.RecordJobStart("w")
				reg.RecordJobEnd("w", "m", time.Millisecond, 0, 0, 0, true, "")
			}
		}()
	}
	wg.Wait()
}

func TestWSHandlerDuplicateWorkerReconnectReplacesOldSession(t *testing.T) {
	reg := NewRegistry()
	mx := NewMetricsRegistry("test", "", "", func() string { return "" })
	srv := httptest.NewServer(WSHandler(reg, mx, "", nil))
	defer srv.Close()

	ctx := context.Background()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1)
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		return c
	}
	register := func(c *websocket.Conn, name string) {
		rm := ctrl.RegisterMessage{Type: "register", WorkerID: "wdup", WorkerName: name, Models: []string{"m"}, MaxConcurrency: 1}
		b, _ := json.Marshal(rm)
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatalf("write register: %v", err)
		}
	}

	conn1 := dial()
	defer func() { _ = conn1.Close(websocket.StatusNormalClosure, "") }()
	register(conn1, "first")
	waitForCondition(t, time.Second, func() bool {
		reg.mu.RLock()
		defer reg.mu.RUnlock()
		w := reg.workers["wdup"]
		return w != nil && w.Name == "first"
	}, "first worker not registered")

	conn2 := dial()
	defer func() { _ = conn2.Close(websocket.StatusNormalClosure, "") }()
	register(conn2, "second")

	waitForCondition(t, time.Second, func() bool {
		reg.mu.RLock()
		defer reg.mu.RUnlock()
		w := reg.workers["wdup"]
		return w != nil && w.Name == "second"
	}, "replacement worker not registered")

	readCtx, cancelRead := context.WithTimeout(ctx, time.Second)
	defer cancelRead()
	sawReplaced := false
	for {
		_, msg, err := conn1.Read(readCtx)
		if err != nil {
			break
		}
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(msg, &env); err == nil && env.Type == "session_replaced" {
			var replaced ctrl.SessionReplacedMessage
			if err := json.Unmarshal(msg, &replaced); err == nil && replaced.WorkerID == "wdup" && replaced.Reason == "duplicate_worker_id" {
				sawReplaced = true
			}
		}
	}
	if !sawReplaced {
		t.Fatalf("old worker did not receive session_replaced message")
	}

	reg.mu.RLock()
	current := reg.workers["wdup"]
	count := len(reg.workers)
	reg.mu.RUnlock()
	if current == nil || current.Name != "second" {
		t.Fatalf("unexpected current worker: %+v", current)
	}
	if count != 1 {
		t.Fatalf("expected 1 worker in registry, got %d", count)
	}

	waitForCondition(t, time.Second, func() bool {
		snap := mx.Snapshot()
		return len(snap.Workers) == 1 && snap.Workers[0].Name == "second"
	}, "replacement metrics not updated")
}

func TestWSHandlerSendsRegisterAck(t *testing.T) {
	reg := NewRegistry()
	mx := NewMetricsRegistry("test", "", "", func() string { return "" })
	srv := httptest.NewServer(WSHandler(reg, mx, "", nil))
	defer srv.Close()

	ctx := context.Background()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1)
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	rm := ctrl.RegisterMessage{Type: "register", WorkerID: "wack", WorkerName: "Ack", Models: []string{"m"}, MaxConcurrency: 2}
	b, _ := json.Marshal(rm)
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write register: %v", err)
	}

	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, msg, err := conn.Read(readCtx)
	if err != nil {
		t.Fatalf("read ack: %v", err)
	}
	var ack ctrl.RegisterAckMessage
	if err := json.Unmarshal(msg, &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if ack.Type != "register_ack" || ack.WorkerID != "wack" || ack.WorkerName != "Ack" || ack.MaxConcurrency != 2 {
		t.Fatalf("unexpected ack: %+v", ack)
	}
}

func TestCloseWorkerIsIdempotent(t *testing.T) {
	w := &Worker{
		ID:   "wid",
		Name: "worker",
		Send: make(chan interface{}),
		Jobs: map[string]chan interface{}{
			"job1": make(chan interface{}),
			"job2": make(chan interface{}),
		},
	}
	closeWorker(w)
	closeWorker(w)
	replaceWorker(w)
	if !w.closed {
		t.Fatalf("expected worker to remain marked closed")
	}
}

func TestRegistryOnBecameEmptyFiresOnPrune(t *testing.T) {
	reg := NewRegistry()
	fired := make(chan struct{}, 1)
	reg.SetOnBecameEmpty(func() {
		select {
		case fired <- struct{}{}:
		default:
		}
	})
	w := &Worker{ID: "w1", Name: "w1", LastHeartbeat: time.Now().Add(-time.Hour), Send: make(chan interface{}), Jobs: map[string]chan interface{}{}}
	reg.Add(w)
	if got := reg.PruneExpired(time.Second); got != 1 {
		t.Fatalf("expected one worker pruned, got %d", got)
	}
	select {
	case <-fired:
	case <-time.After(time.Second):
		t.Fatalf("expected onBecameEmpty callback to fire")
	}
}

func TestPromptAffinityPreferenceRespectsScoreAndCapacity(t *testing.T) {
	reg := NewRegistry()
	preferred := &Worker{ID: "preferred", Labels: map[string]bool{"m": true}, InFlight: 1, MaxConcurrency: 2}
	other := &Worker{ID: "other", Labels: map[string]bool{"m": true}, MaxConcurrency: 2}
	reg.Add(preferred)
	reg.Add(other)
	sched := NewScoreSchedulerWithMinScore(reg, DefaultExactMatchScorer{}, 1)

	assertPick := func(want, excluded string) {
		t.Helper()
		got, err := sched.PickWorkerWithPreference("m", preferred.ID, excluded)
		if err != nil || got.ID != want {
			t.Fatalf("pick = %v, %v, want %s", got, err, want)
		}
	}
	assertPick("preferred", "")
	assertPick("other", "preferred")
	reg.IncInFlight(preferred.ID)
	assertPick("other", "")
	reg.DecInFlight(preferred.ID)
	reg.UpdateLabels(preferred.ID, []string{"another-model"})
	assertPick("other", "")
}

func TestGenerationAndRegistryShareInFlightCounter(t *testing.T) {
	reg := NewRegistry()
	w := &Worker{
		ID: "worker", MaxConcurrency: 2,
		Send: make(chan interface{}, 1), Jobs: make(map[string]chan interface{}),
	}
	reg.Add(w)
	var tasks sync.WaitGroup
	tasks.Go(func() {
		for range 1000 {
			reg.IncInFlight(w.ID)
			reg.DecInFlight(w.ID)
		}
	})
	for range 1000 {
		if !w.TryDispatchJob("generation", make(chan interface{}), struct{}{}) {
			t.Error("generation dispatch lost an available slot")
			break
		}
		<-w.Send
		w.RemoveJob("generation")
		w.ReleaseJobSlot()
	}
	tasks.Wait()
	if got := w.InFlightValue(); got != 0 {
		t.Fatalf("in-flight count = %d, want 0", got)
	}
}

func TestFlexReserveConcurrentAdmission(t *testing.T) {
	w := &Worker{ID: "worker", MaxConcurrency: 2, Send: make(chan interface{}, 2), Jobs: make(map[string]chan interface{})}
	start := make(chan struct{})
	accepted := make(chan bool, 2)
	for _, id := range []string{"a", "b"} {
		go func() {
			<-start
			accepted <- w.TryDispatchJobWithReserve(id, make(chan interface{}), struct{}{}, 50)
		}()
	}
	close(start)
	if first, second := <-accepted, <-accepted; first == second {
		t.Fatalf("flex admissions = %t, %t, want exactly one", first, second)
	}
	if !w.TryDispatchJob("interactive", make(chan interface{}), struct{}{}) {
		t.Fatal("interactive request could not use reserved slot")
	}
}

func TestFlexReserveRoundsUpAndUsesAllOccupancy(t *testing.T) {
	for _, tc := range []struct {
		slots, used, reserve int
		want                 bool
	}{
		{1, 0, 50, false},
		{2, 0, 50, true},
		{2, 1, 50, false},
		{3, 0, 50, true},
		{3, 1, 50, false},
		{4, 1, 50, true},
		{4, 2, 50, false},
		{1, 0, 0, true},
		{4, 0, 100, false},
	} {
		w := &Worker{MaxConcurrency: tc.slots, InFlight: tc.used}
		if got := w.CanDispatchWithReserve(tc.reserve); got != tc.want {
			t.Errorf("slots=%d used=%d reserve=%d: eligibility=%t, want %t", tc.slots, tc.used, tc.reserve, got, tc.want)
		}
	}
}
