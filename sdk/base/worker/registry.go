package worker

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gaspardpetit/nfrx/core/logx"
	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
)

const (
	HeartbeatInterval = 5 * time.Second
	HeartbeatExpiry   = 3 * HeartbeatInterval
)

type Worker struct {
	CompletionJobs     bool // Immutable for the registered session.
	ID                 string
	Name               string
	Labels             map[string]bool
	MaxConcurrency     int
	PreferredBatchSize int
	InFlight           int
	LastHeartbeat      time.Time
	Conn               *websocket.Conn
	Send               chan interface{}
	Jobs               map[string]chan interface{}
	mu                 sync.Mutex
	closed             bool
}

// NameValue safely returns the worker's name.
func (w *Worker) NameValue() string { w.mu.Lock(); defer w.mu.Unlock(); return w.Name }

func (w *Worker) InFlightValue() int { w.mu.Lock(); defer w.mu.Unlock(); return w.InFlight }

// TryDispatchJob reserves capacity and enqueues a job on the same worker
// session. This keeps dispatch atomic with disconnect and capacity updates.
func (w *Worker) TryDispatchJob(id string, ch chan interface{}, msg interface{}) bool {
	return w.TryDispatchJobWithReserve(id, ch, msg, 0)
}

func (w *Worker) TryDispatchJobWithReserve(id string, ch chan interface{}, msg interface{}, reservePercent int) bool {
	return w.tryDispatchJob(id, ch, msg, reservePercent, false)
}

func (w *Worker) TryDispatchCompletionJob(id string, ch chan interface{}, msg interface{}, reservePercent int) bool {
	return w.tryDispatchJob(id, ch, msg, reservePercent, true)
}

func (w *Worker) tryDispatchJob(id string, ch chan interface{}, msg interface{}, reservePercent int, completionJob bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.canDispatch(reservePercent) || (completionJob && !w.canDeliverCompletion()) {
		return false
	}
	select {
	case w.Send <- msg:
		w.Jobs[id] = ch
		w.InFlight++
		return true
	default:
		return false
	}
}

// canDispatch checks the slots that would remain free after admitting one job.
func (w *Worker) canDispatch(reservePercent int) bool {
	slots := w.MaxConcurrency
	reserved := slots/100*reservePercent + (slots%100*reservePercent+99)/100
	return !w.closed && w.InFlight < slots-reserved
}

// Keep worker memory bounded when callers delay reading results after
// inference capacity has been released. Ordinary live dispatch is unaffected.
func (w *Worker) canDeliverCompletion() bool {
	return w.CompletionJobs && len(w.Jobs) < w.MaxConcurrency+2
}

func (w *Worker) CanDispatchWithReserve(reservePercent int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.canDispatch(reservePercent)
}

func (w *Worker) ReleaseJobSlot() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.InFlight > 0 {
		w.InFlight--
	}
}

func (w *Worker) TrySend(msg interface{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case w.Send <- msg:
	default:
	}
}

func (w *Worker) SendChan() chan interface{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Send
}

// LabelKeys returns a copy of the worker's label set as a slice.
func (w *Worker) LabelKeys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	keys := make([]string, 0, len(w.Labels))
	for k := range w.Labels {
		keys = append(keys, k)
	}
	return keys
}

// HasLabel reports whether the worker supports the given label.
func (w *Worker) HasLabel(label string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Labels[label]
}

type Registry struct {
	mu            sync.RWMutex
	workers       map[string]*Worker
	onBecameEmpty func()
}

func NewRegistry() *Registry { return &Registry{workers: make(map[string]*Worker)} }

func (r *Registry) SetOnBecameEmpty(fn func()) {
	r.mu.Lock()
	r.onBecameEmpty = fn
	r.mu.Unlock()
}

func (r *Registry) Add(w *Worker) (replaced *Worker) {
	r.mu.Lock()
	replaced = r.workers[w.ID]
	r.workers[w.ID] = w
	r.mu.Unlock()
	return replaced
}

func (r *Registry) Remove(id string) {
	becameEmpty := false
	r.mu.Lock()
	if w, ok := r.workers[id]; ok {
		delete(r.workers, id)
		becameEmpty = len(r.workers) == 0
		fn := r.onBecameEmpty
		r.mu.Unlock()
		closeWorker(w)
		if becameEmpty && fn != nil {
			fn()
		}
		return
	}
	r.mu.Unlock()
}

func (r *Registry) RemoveIfSame(id string, want *Worker) bool {
	becameEmpty := false
	var fn func()
	r.mu.Lock()
	w, ok := r.workers[id]
	if !ok || w != want {
		r.mu.Unlock()
		return false
	}
	delete(r.workers, id)
	becameEmpty = len(r.workers) == 0
	fn = r.onBecameEmpty
	r.mu.Unlock()
	closeWorker(want)
	if becameEmpty && fn != nil {
		fn()
	}
	return true
}

func (r *Registry) WorkerCount() int { r.mu.RLock(); defer r.mu.RUnlock(); return len(r.workers) }

func (r *Registry) UpdateHeartbeat(id string) {
	r.mu.Lock()
	if w, ok := r.workers[id]; ok {
		w.LastHeartbeat = time.Now()
	}
	r.mu.Unlock()
}

// UpdateLabels replaces the label set for a worker.
func (r *Registry) UpdateLabels(id string, labels []string) {
	r.mu.Lock()
	if w, ok := r.workers[id]; ok {
		w.mu.Lock()
		w.Labels = make(map[string]bool)
		for _, m := range labels {
			w.Labels[m] = true
		}
		w.mu.Unlock()
	}
	r.mu.Unlock()
}

func (r *Registry) WorkersForLabel(model string) []*Worker {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var res []*Worker
	for _, w := range r.workers {
		w.mu.Lock()
		if w.Labels[model] && w.InFlight < w.MaxConcurrency {
			res = append(res, w)
		}
		w.mu.Unlock()
	}
	return res
}

func (r *Registry) IncInFlight(id string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if w := r.workers[id]; w != nil {
		w.mu.Lock()
		w.InFlight++
		w.mu.Unlock()
	}
}

func (r *Registry) DecInFlight(id string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if w := r.workers[id]; w != nil {
		w.ReleaseJobSlot()
	}
}

// Snapshot returns a point-in-time slice of worker pointers.
// Callers must not mutate the returned workers without holding their locks.
func (r *Registry) Snapshot() []*Worker {
	r.mu.RLock()
	defer r.mu.RUnlock()
	res := make([]*Worker, 0, len(r.workers))
	for _, w := range r.workers {
		res = append(res, w)
	}
	return res
}

// ModelCapacity sums shared worker slots for each advertised model.
func (r *Registry) ModelCapacity(draining bool) map[string]ModelCount {
	models := make(map[string]ModelCount)
	for _, w := range r.Snapshot() {
		w.mu.Lock()
		if !w.closed {
			free := max(0, w.MaxConcurrency-w.InFlight)
			if draining {
				free = 0
			}
			for model := range w.Labels {
				count := models[model]
				count.Workers++
				count.AvailableSlots += free
				count.UsedSlots += w.InFlight
				models[model] = count
			}
		}
		w.mu.Unlock()
	}
	return models
}

func (r *Registry) PruneExpired(maxAge time.Duration) int {
	becameEmpty := false
	var fn func()
	r.mu.Lock()
	var expired []*Worker
	for id, w := range r.workers {
		if time.Since(w.LastHeartbeat) > maxAge {
			delete(r.workers, id)
			expired = append(expired, w)
			logx.Log.Info().Str("worker_id", id).Str("reason", "heartbeat_expired").Msg("evicted")
		}
	}
	becameEmpty = len(expired) > 0 && len(r.workers) == 0
	fn = r.onBecameEmpty
	r.mu.Unlock()
	for _, w := range expired {
		closeWorker(w)
	}
	if becameEmpty && fn != nil {
		fn()
	}
	return len(expired)
}

func closeWorker(w *Worker) {
	closeWorkerWithReason(w, false)
}

func replaceWorker(w *Worker) {
	closeWorkerWithReason(w, true)
}

func closeWorkerWithReason(w *Worker, replaced bool) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	conn := w.Conn
	w.Conn = nil
	send := w.Send
	w.Send = nil
	jobs := w.Jobs
	w.Jobs = make(map[string]chan interface{})
	w.mu.Unlock()
	if conn != nil {
		if replaced {
			replacedMsg := ctrl.SessionReplacedMessage{Type: "session_replaced", WorkerID: w.ID, WorkerName: w.Name, Reason: "duplicate_worker_id"}
			if b, err := json.Marshal(replacedMsg); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = conn.Write(ctx, websocket.MessageText, b)
				cancel()
			}
			_ = conn.Close(websocket.StatusPolicyViolation, "replaced by another session with same worker id")
		} else {
			_ = conn.Close(websocket.StatusNormalClosure, "closing")
		}
	}
	for id, ch := range jobs {
		if ch != nil {
			close(ch)
		}
		delete(jobs, id)
	}
	if send != nil {
		close(send)
	}
}

func (w *Worker) AddJob(id string, ch chan interface{}) { w.mu.Lock(); w.Jobs[id] = ch; w.mu.Unlock() }
func (w *Worker) RemoveJob(id string) {
	w.mu.Lock()
	if ch, ok := w.Jobs[id]; ok {
		delete(w.Jobs, id)
		if ch != nil {
			close(ch)
		}
	}
	w.mu.Unlock()
}
