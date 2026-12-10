package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	batchPending       = "pending"
	defaultBatchWindow = 8
	maxBatchWindow     = 64
	maxBatchItems      = 1000
	maxBatches         = 64
	maxBatchBody       = 1 << 20
	batchRetention     = time.Hour
	maxClientReference = 256
)

type batchDescriptor struct {
	CreateJobRequest
	ClientReference string `json:"client_reference"`
}

type createBatchRequest struct {
	Jobs          []batchDescriptor `json:"jobs"`
	MaxActiveJobs *int              `json:"max_active_jobs,omitempty"`
}

type batchItem struct {
	descriptor batchDescriptor
	jobID      string
	revision   uint64
}

// jobBatch and its items are protected by Registry.mu. The window counts
// admitted, nonterminal jobs, including entries waiting for a worker claim.
type jobBatch struct {
	id          string
	items       []batchItem
	context     context.Context
	window      int
	next        int
	active      int
	completed   int
	failed      int
	canceled    int
	canceling   bool
	cancelCode  string
	revision    uint64
	changed     chan struct{}
	watchers    int
	idleTimer   *time.Timer
	retainTimer *time.Timer
	streams     *batchStreams
}

type batchItemView struct {
	ClientReference string                   `json:"client_reference"`
	Type            string                   `json:"type"`
	Status          string                   `json:"status"`
	JobID           string                   `json:"job_id,omitempty"`
	WorkerID        string                   `json:"claimed_worker_id,omitempty"`
	WorkerGroup     string                   `json:"claimed_worker_group,omitempty"`
	Progress        map[string]any           `json:"progress,omitempty"`
	Error           *JobError                `json:"error,omitempty"`
	Payloads        map[string]*TransferInfo `json:"payloads,omitempty"`
	Results         map[string]*TransferInfo `json:"results,omitempty"`
}

type batchView struct {
	ID            string          `json:"batch_id"`
	Status        string          `json:"status"`
	MaxActiveJobs int             `json:"max_active_jobs"`
	Total         int             `json:"total"`
	Pending       int             `json:"pending"`
	Active        int             `json:"active"`
	Completed     int             `json:"completed"`
	Failed        int             `json:"failed"`
	Canceled      int             `json:"canceled"`
	CancelCode    string          `json:"cancel_code,omitempty"`
	Revision      uint64          `json:"revision"`
	Items         []batchItemView `json:"items"`
}

func (r *Registry) handleCreateBatch(w http.ResponseWriter, req *http.Request) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, req.Body, maxBatchBody))
	decoder.DisallowUnknownFields()
	var body createBatchRequest
	err := decoder.Decode(&body)
	if err == nil {
		err = decoder.Decode(new(json.RawMessage))
		if !errors.Is(err, io.EOF) {
			var tooLarge *http.MaxBytesError
			if !errors.As(err, &tooLarge) {
				err = errors.New("expected a single JSON object")
			}
		} else {
			err = nil
		}
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "batch_too_large"})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		}
		return
	}
	window := defaultBatchWindow
	if body.MaxActiveJobs != nil {
		window = *body.MaxActiveJobs
	}
	if len(body.Jobs) == 0 || len(body.Jobs) > maxBatchItems || window < 1 || window > maxBatchWindow {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_batch_limits"})
		return
	}
	seen := make(map[string]bool, len(body.Jobs))
	batch := &jobBatch{
		id: uuid.NewString(), window: window, context: context.WithoutCancel(req.Context()),
		items: make([]batchItem, len(body.Jobs)), revision: 1, changed: make(chan struct{}),
	}
	for index, descriptor := range body.Jobs {
		ref := strings.TrimSpace(descriptor.ClientReference)
		if ref == "" || len(ref) > maxClientReference || seen[ref] || strings.TrimSpace(descriptor.Type) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_job_descriptor"})
			return
		}
		seen[ref] = true
		descriptor.ClientReference = ref
		batch.items[index] = batchItem{descriptor: descriptor, revision: batch.revision}
	}

	r.mu.Lock()
	if len(r.batches) >= maxBatches {
		r.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "batch_capacity_reached"})
		return
	}
	r.batches[batch.id] = batch
	r.admitBatchJobsLocked(batch)
	r.startBatchIdleTimerLocked(batch)
	view := r.batchViewLocked(batch, 0)
	r.mu.Unlock()
	writeJSON(w, http.StatusAccepted, view)
}

func (r *Registry) handleGetBatch(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	batch := r.batches[chi.URLParam(req, "batch_id")]
	if batch == nil {
		r.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	view := r.batchViewLocked(batch, 0)
	r.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}

func (r *Registry) handleCancelBatch(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	batch := r.batches[chi.URLParam(req, "batch_id")]
	if batch == nil {
		r.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	r.cancelBatchLocked(batch, "client_canceled")
	view := r.batchViewLocked(batch, 0)
	r.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}

func (r *Registry) handleBatchEvents(w http.ResponseWriter, req *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	r.mu.Lock()
	batch := r.batches[chi.URLParam(req, "batch_id")]
	if batch == nil {
		r.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return
	}
	batch.watchers++
	batch.stopIdleTimer()
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		batch.watchers--
		r.startBatchIdleTimerLocked(batch)
		r.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	var revision uint64
	for {
		r.mu.Lock()
		changed := batch.changed
		var view batchView
		if revision != batch.revision {
			view = r.batchViewLocked(batch, revision)
		}
		r.mu.Unlock()
		if view.Revision != 0 {
			kind := "update"
			if revision == 0 {
				kind = "snapshot"
			}
			r.writeEvent(w, Event{Type: kind, Data: view})
			flusher.Flush()
			revision = view.Revision
			if isTerminalStatus(view.Status) {
				return
			}
		}
		select {
		case <-req.Context().Done():
			return
		case <-changed:
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (r *Registry) admitBatchJobsLocked(batch *jobBatch) {
	if batch.canceling || batch.next == len(batch.items) || batch.active >= batch.window {
		return
	}
	revision := batch.notify()
	for batch.next < len(batch.items) && batch.active < batch.window {
		index := batch.next
		item := &batch.items[index]
		job := r.enqueueJobLocked(batch.context, item.descriptor.CreateJobRequest)
		job.BatchID, job.ClientReference, job.batchIndex = batch.id, item.descriptor.ClientReference, index
		item.jobID, item.revision = job.ID, revision
		item.descriptor.Metadata = nil
		batch.next++
		batch.active++
	}
	if batch.next == len(batch.items) {
		batch.context = nil
	}
	r.signalLocked()
}

func (r *Registry) updateBatchJobLocked(job *Job, terminal bool) {
	batch := r.batches[job.BatchID]
	if batch == nil {
		return
	}
	batch.items[job.batchIndex].revision = batch.notify()
	if !terminal {
		return
	}
	batch.active--
	switch job.Status {
	case StatusCompleted:
		batch.completed++
	case StatusFailed:
		batch.failed++
	case StatusCanceled:
		batch.canceled++
	}
	r.admitBatchJobsLocked(batch)
	r.retainFinishedBatchLocked(batch)
}

func (batch *jobBatch) notify() uint64 {
	batch.revision++
	close(batch.changed)
	batch.changed = make(chan struct{})
	return batch.revision
}

func (batch *jobBatch) pending() int {
	if batch.canceling {
		return 0
	}
	return len(batch.items) - batch.next
}

func (batch *jobBatch) status() string {
	if batch.canceling {
		return StatusCanceled
	}
	if batch.active == 0 && batch.pending() == 0 {
		return StatusCompleted
	}
	return StatusRunning
}

func (r *Registry) cancelBatchLocked(batch *jobBatch, code string) {
	if isTerminalStatus(batch.status()) {
		return
	}
	batch.canceling, batch.cancelCode = true, code
	batch.context = nil
	if batch.streams != nil {
		batch.streams.stop()
		batch.streams = nil
	}
	revision := batch.notify()
	for index := batch.next; index < len(batch.items); index++ {
		item := &batch.items[index]
		item.descriptor.Metadata = nil
		item.revision = revision
		batch.canceled++
	}
	now := time.Now()
	for _, item := range batch.items[:batch.next] {
		job := r.jobs[item.jobID]
		if isTerminalStatus(job.Status) {
			continue
		}
		job.Error = &JobError{Code: code, Message: "batch canceled"}
		r.setJobStatusLocked(job, StatusCanceled, now)
		r.publishLocked(job.ID, Event{Type: "status", Data: r.viewLocked(job)})
	}
	r.retainFinishedBatchLocked(batch)
}

func (r *Registry) startBatchIdleTimerLocked(batch *jobBatch) {
	if r.clientTTL <= 0 || batch.watchers > 0 || batch.idleTimer != nil || isTerminalStatus(batch.status()) {
		return
	}
	// Compare timer identity because a stopped callback can already be waiting
	// on the registry lock while a later disconnect arms a replacement.
	var timer *time.Timer
	timer = time.AfterFunc(r.clientTTL, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if batch.idleTimer == timer && batch.watchers == 0 {
			batch.idleTimer = nil
			r.cancelBatchLocked(batch, "client_inactive")
		}
	})
	batch.idleTimer = timer
}

func (batch *jobBatch) stopIdleTimer() {
	if batch.idleTimer != nil {
		batch.idleTimer.Stop()
		batch.idleTimer = nil
	}
}

func (r *Registry) retainFinishedBatchLocked(batch *jobBatch) {
	if batch.retainTimer != nil || !isTerminalStatus(batch.status()) || batch.active != 0 {
		return
	}
	batch.stopIdleTimer()
	batch.retainTimer = time.AfterFunc(batchRetention, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if batch.streams != nil {
			batch.streams.stop()
		}
		delete(r.batches, batch.id)
		for _, item := range batch.items[:batch.next] {
			delete(r.jobs, item.jobID)
		}
	})
}

func (r *Registry) batchViewLocked(batch *jobBatch, since uint64) batchView {
	view := batchView{
		ID: batch.id, Status: batch.status(), MaxActiveJobs: batch.window,
		Total: len(batch.items), Pending: batch.pending(), Active: batch.active,
		Completed: batch.completed, Failed: batch.failed, Canceled: batch.canceled,
		CancelCode: batch.cancelCode, Revision: batch.revision, Items: []batchItemView{},
	}
	for _, item := range batch.items {
		if item.revision <= since {
			continue
		}
		entry := batchItemView{
			ClientReference: item.descriptor.ClientReference, Type: item.descriptor.Type,
			Status: batchPending, JobID: item.jobID,
		}
		if job := r.jobs[item.jobID]; job != nil {
			entry.Status = job.Status
			entry.WorkerID, entry.WorkerGroup = job.ClaimedWorkerID, job.ClaimedWorkerGroup
			entry.Progress, entry.Error = copyMap(job.Progress), copyError(job.Error)
			entry.Payloads, entry.Results = copyTransfers(job.Payloads), copyTransfers(job.Results)
		} else if batch.canceling {
			entry.Status = StatusCanceled
		}
		view.Items = append(view.Items, entry)
	}
	return view
}
