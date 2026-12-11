package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/gaspardpetit/nfrx/core/logx"
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	"github.com/gaspardpetit/nfrx/sdk/base/activity"
	"github.com/gaspardpetit/nfrx/server/internal/transfer"
)

const (
	StatusQueued          = "queued"
	StatusClaimed         = "claimed"
	StatusAwaitingPayload = "awaiting_payload"
	StatusRunning         = "running"
	StatusAwaitingResult  = "awaiting_result"
	StatusCompleted       = "completed"
	StatusFailed          = "failed"
	StatusCanceled        = "canceled"

	workerActiveWindow = time.Minute
	workerRetention    = 10 * time.Minute
	maxStateJobs       = 12
	maxTrackedJobTypes = 4096
)

type Registry struct {
	completion    spi.CompletionJobExecutor
	mu            sync.Mutex
	jobs          map[string]*Job
	queue         []string
	notify        chan struct{}
	subs          map[string]map[chan Event]struct{}
	transfer      *transfer.Registry
	sseCloseDelay time.Duration
	clientTTL     time.Duration
	clientTimers  map[string]*time.Timer
	workers       map[string]*WorkerActivity
	stats         jobStats
	typeStats     map[string]*jobStats
	batches       map[string]*jobBatch
	batchRequests map[batchRequestKey]*jobBatch
}

type Job struct {
	completionLease    string
	completionCancel   context.CancelFunc
	BatchID            string
	ClientReference    string
	batchIndex         int
	activity           *activity.Request
	ID                 string
	Type               string
	Status             string
	Metadata           map[string]any
	WorkerID           string
	WorkerGroup        string
	ClaimedWorkerID    string
	ClaimedWorkerGroup string
	Progress           map[string]any
	Error              *JobError
	Payloads           map[string]*TransferInfo
	Results            map[string]*TransferInfo
	CreatedAt          time.Time
	ClaimedAt          time.Time
	UpdatedAt          time.Time
}

type JobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type WorkerActivity struct {
	Key            string
	WorkerID       string
	WorkerGroup    string
	LastSeenAt     time.Time
	LastClaimAt    time.Time
	lastTerminalAt time.Time
	LastClaimMode  string
	LastJobID      string
	Types          []string
	StreamCount    int
	InFlight       int
	FailuresTotal  uint64
	AbandonedJobs  uint64
}

type jobStats struct {
	CompletedJobs uint64
	FailedJobs    uint64
	CanceledJobs  uint64

	QueueWaitTotal   time.Duration
	QueueWaitSamples uint64
	ServiceTotal     time.Duration
	ServiceSamples   uint64
	EndToEndTotal    time.Duration
	EndToEndSamples  uint64
	LastCompletedAt  time.Time
	LastFailedAt     time.Time
	LastCanceledAt   time.Time
}

type TransferInfo struct {
	ChannelID  string         `json:"channel_id"`
	Method     string         `json:"method"`
	URL        string         `json:"url"`
	ExpiresAt  string         `json:"expires_at"`
	Key        string         `json:"key,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

type Event struct {
	Type string
	Data any
}

type CreateJobRequest struct {
	Type        string         `json:"type"`
	Priority    int            `json:"priority,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	WorkerID    string         `json:"worker_id,omitempty"`
	WorkerGroup string         `json:"worker_group,omitempty"`
}

type ClaimRequest struct {
	Types          []string `json:"types,omitempty"`
	MaxWaitSeconds int      `json:"max_wait_seconds,omitempty"`
	WorkerID       string   `json:"worker_id,omitempty"`
	WorkerGroup    string   `json:"worker_group,omitempty"`
}

type StatusUpdateRequest struct {
	State    string         `json:"state"`
	Progress map[string]any `json:"progress,omitempty"`
	Error    *JobError      `json:"error,omitempty"`
}

type TransferRequest struct {
	Key        *string        `json:"key,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

type JobView struct {
	BatchID            string                   `json:"batch_id,omitempty"`
	ClientReference    string                   `json:"client_reference,omitempty"`
	ID                 string                   `json:"id"`
	Type               string                   `json:"type"`
	Status             string                   `json:"status"`
	Metadata           map[string]any           `json:"metadata,omitempty"`
	WorkerID           string                   `json:"worker_id,omitempty"`
	WorkerGroup        string                   `json:"worker_group,omitempty"`
	ClaimedWorkerID    string                   `json:"claimed_worker_id,omitempty"`
	ClaimedWorkerGroup string                   `json:"claimed_worker_group,omitempty"`
	Progress           map[string]any           `json:"progress,omitempty"`
	Error              *JobError                `json:"error,omitempty"`
	Payloads           map[string]*TransferInfo `json:"payloads,omitempty"`
	Results            map[string]*TransferInfo `json:"results,omitempty"`
	QueuePosition      int                      `json:"queue_position,omitempty"`
	CreatedAt          string                   `json:"created_at"`
	UpdatedAt          string                   `json:"updated_at"`
}

type WorkerActivityView struct {
	Key           string   `json:"key"`
	WorkerID      string   `json:"worker_id,omitempty"`
	WorkerGroup   string   `json:"worker_group,omitempty"`
	LastSeenAt    string   `json:"last_seen_at"`
	LastClaimAt   string   `json:"last_claim_at,omitempty"`
	LastClaimMode string   `json:"last_claim_mode,omitempty"`
	LastJobID     string   `json:"last_job_id,omitempty"`
	Types         []string `json:"types,omitempty"`
	StreamCount   int      `json:"stream_count,omitempty"`
	InFlight      int      `json:"inflight"`
	FailuresTotal uint64   `json:"failures_total"`
	AbandonedJobs uint64   `json:"abandoned_jobs"`
	Active        bool     `json:"active"`
}

type JobsSummary struct {
	TotalJobs             int    `json:"total_jobs"`
	QueuedJobs            int    `json:"queued_jobs"`
	ClaimedJobs           int    `json:"claimed_jobs"`
	RunningJobs           int    `json:"running_jobs"`
	AwaitingTransfers     int    `json:"awaiting_transfers"`
	TerminalJobs          int    `json:"terminal_jobs"`
	ActiveWorkers         int    `json:"active_workers"`
	RecentWorkers         int    `json:"recent_workers"`
	StreamingWorkers      int    `json:"streaming_workers"`
	CompletedJobs         uint64 `json:"completed_jobs"`
	FailedJobs            uint64 `json:"failed_jobs"`
	CanceledJobs          uint64 `json:"canceled_jobs"`
	OldestQueuedSeconds   int64  `json:"oldest_queued_seconds"`
	OldestInflightSeconds int64  `json:"oldest_inflight_seconds"`
	AvgQueueWaitMS        int64  `json:"avg_queue_wait_ms"`
	AvgServiceMS          int64  `json:"avg_service_ms"`
	AvgEndToEndMS         int64  `json:"avg_end_to_end_ms"`
	LastCompletedAt       string `json:"last_completed_at,omitempty"`
	LastFailedAt          string `json:"last_failed_at,omitempty"`
	LastCanceledAt        string `json:"last_canceled_at,omitempty"`
}

type JobTypeSummary struct {
	Type              string `json:"type"`
	ActiveWorkers     int    `json:"active_workers"`
	QueuedJobs        int    `json:"queued_jobs"`
	ClaimedJobs       int    `json:"claimed_jobs"`
	RunningJobs       int    `json:"running_jobs"`
	AwaitingTransfers int    `json:"awaiting_transfers"`
	CompletedJobs     uint64 `json:"completed_jobs"`
	FailedJobs        uint64 `json:"failed_jobs"`
	CanceledJobs      uint64 `json:"canceled_jobs"`
	AvgQueueWaitMS    int64  `json:"avg_queue_wait_ms"`
	AvgEndToEndMS     int64  `json:"avg_end_to_end_ms"`
}

type StateView struct {
	Batches BatchState           `json:"batches"`
	Types   []JobTypeSummary     `json:"types"`
	Summary JobsSummary          `json:"summary"`
	Workers []WorkerActivityView `json:"workers"`
	Jobs    []JobView            `json:"jobs"`
}

func NewRegistry(tr *transfer.Registry, sseCloseDelay time.Duration, clientTTL time.Duration) *Registry {
	return &Registry{
		jobs:          make(map[string]*Job),
		queue:         []string{},
		notify:        make(chan struct{}),
		subs:          make(map[string]map[chan Event]struct{}),
		transfer:      tr,
		sseCloseDelay: sseCloseDelay,
		clientTTL:     clientTTL,
		clientTimers:  make(map[string]*time.Timer),
		workers:       make(map[string]*WorkerActivity),
		typeStats:     make(map[string]*jobStats),
		batches:       make(map[string]*jobBatch),
		batchRequests: make(map[batchRequestKey]*jobBatch),
	}
}

func (r *Registry) RegisterRoutes(router chi.Router) {
	r.RegisterClientRoutes(router)
	r.RegisterWorkerRoutes(router)
}

func (r *Registry) RegisterClientRoutes(router chi.Router) {
	router.Post("/jobs", r.HandleCreateJob)
	router.Post("/jobs/batches", r.handleCreateBatch)
	router.Get("/jobs/batches/{batch_id}", r.handleGetBatch)
	router.Get("/jobs/batches/{batch_id}/events", r.handleBatchEvents)
	router.Post("/jobs/batches/{batch_id}/cancel", r.handleCancelBatch)
	router.Post("/jobs/batches/{batch_id}/input", r.handleBatchInput)
	router.Get("/jobs/batches/{batch_id}/output", r.handleBatchOutput)
	router.Get("/jobs/{job_id}", r.HandleGetJob)
	router.Get("/jobs/{job_id}/events", r.HandleJobEvents)
	router.Post("/jobs/{job_id}/cancel", r.HandleCancelJob)
}

func (r *Registry) RegisterWorkerRoutes(router chi.Router) {
	router.Post("/jobs/claim", r.HandleClaimJob)
	router.Get("/jobs/stream", r.HandleClaimStream)
	router.Post("/jobs/{job_id}/payload", r.HandlePayloadRequest)
	router.Post("/jobs/{job_id}/result", r.HandleResultRequest)
	router.Post("/jobs/{job_id}/status", r.HandleStatusUpdate)
}

func (r *Registry) HandleCreateJob(w http.ResponseWriter, req *http.Request) {
	var body CreateJobRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	if strings.TrimSpace(body.Type) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing_type"})
		return
	}
	if completionType(body.Type) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "completion_requires_batch"})
		return
	}
	r.mu.Lock()
	job := r.enqueueJobLocked(req.Context(), body)
	r.signalLocked()
	view := r.viewLocked(job)
	r.publishLocked(job.ID, Event{Type: "status", Data: view})
	r.mu.Unlock()
	r.startClientTimerIfIdle(job.ID)
	writeJSON(w, http.StatusOK, map[string]any{"job_id": view.ID, "status": view.Status})
}

func (r *Registry) enqueueJobLocked(ctx context.Context, body CreateJobRequest) *Job {
	now := time.Now()
	job := &Job{
		ID:          uuid.NewString(),
		Type:        body.Type,
		Status:      StatusQueued,
		Metadata:    body.Metadata,
		WorkerID:    strings.TrimSpace(body.WorkerID),
		WorkerGroup: strings.TrimSpace(body.WorkerGroup),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	record := activity.Record{
		ID: job.ID, Service: "jobs", Operation: job.Type, TargetWorker: job.WorkerID, TargetGroup: job.WorkerGroup,
	}
	if completionType(job.Type) {
		record.Model, _ = job.Metadata["model"].(string)
		record.Tier = "flex"
	}
	job.activity = activity.Start(ctx, record)
	job.activity.Set(activity.Queued, "")
	r.jobs[job.ID] = job
	if completionType(job.Type) {
		r.startCompletionLocked(ctx, job)
	} else {
		r.queue = append(r.queue, job.ID)
	}
	return job
}

func (r *Registry) HandleGetJob(w http.ResponseWriter, req *http.Request) {
	view, pos, ok := r.snapshot(chi.URLParam(req, "job_id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	view.QueuePosition = pos
	writeJSON(w, http.StatusOK, view)
}

func (r *Registry) HandleJobEvents(w http.ResponseWriter, req *http.Request) {
	jobID := chi.URLParam(req, "job_id")
	view, _, ok := r.snapshot(jobID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := r.subscribe(jobID)
	defer r.onClientDisconnect(jobID)
	defer r.unsubscribe(jobID, ch)
	r.onClientConnect(jobID)

	// send initial status
	r.writeEvent(w, Event{Type: "status", Data: view})
	flusher.Flush()

	ctx := req.Context()
	var closeTimer *time.Timer
	var closeCh <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-closeCh:
			return
		case ev := <-ch:
			r.writeEvent(w, ev)
			flusher.Flush()
			if r.sseCloseDelay >= 0 && shouldCloseAfter(ev) {
				if r.sseCloseDelay == 0 {
					return
				}
				if closeTimer == nil {
					closeTimer = time.NewTimer(r.sseCloseDelay)
					closeCh = closeTimer.C
				}
			}
		}
	}
}

func shouldCloseAfter(ev Event) bool {
	if ev.Type != "status" {
		return false
	}
	switch v := ev.Data.(type) {
	case JobView:
		return isTerminalStatus(v.Status)
	case *JobView:
		if v == nil {
			return false
		}
		return isTerminalStatus(v.Status)
	case map[string]any:
		if status, ok := v["status"].(string); ok {
			return isTerminalStatus(status)
		}
	}
	return false
}

func isTerminalStatus(status string) bool {
	switch status {
	case StatusCompleted, StatusFailed, StatusCanceled:
		return true
	default:
		return false
	}
}

func (r *Registry) HandleCancelJob(w http.ResponseWriter, req *http.Request) {
	jobID := chi.URLParam(req, "job_id")
	var view JobView
	var status string
	r.mu.Lock()
	job := r.jobs[jobID]
	if job == nil {
		r.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	if isTerminalStatus(job.Status) {
		status = job.Status
		view = r.viewLocked(job)
	} else {
		r.setJobStatusLocked(job, StatusCanceled, time.Now())
		status = job.Status
		view = r.viewLocked(job)
	}
	r.mu.Unlock()
	r.clearClientTimer(jobID)
	r.publish(jobID, Event{Type: "status", Data: view})
	writeJSON(w, http.StatusOK, map[string]any{"status": status})
}

func (r *Registry) HandleClaimJob(w http.ResponseWriter, req *http.Request) {
	var body ClaimRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	wait := time.Duration(body.MaxWaitSeconds) * time.Second
	deadline := time.Now().Add(wait)
	workerID := strings.TrimSpace(body.WorkerID)
	workerGroup := strings.TrimSpace(body.WorkerGroup)
	r.recordWorkerSeen(workerID, workerGroup, "poll", body.Types, "")
	for {
		job, wake := r.claimNext(body.Types, workerID, workerGroup)
		if job != nil {
			r.recordWorkerSeen(workerID, workerGroup, "poll", body.Types, job.ID)
			writeJSON(w, http.StatusOK, r.claimResponse(job))
			return
		}
		if wait <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-wake:
		case <-time.After(remaining):
			w.WriteHeader(http.StatusNoContent)
			return
		case <-req.Context().Done():
			return
		}
	}
}

func (r *Registry) HandleClaimStream(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	types := parseListQuery(req.URL.Query()["types"])
	workerID := strings.TrimSpace(req.URL.Query().Get("worker_id"))
	workerGroup := strings.TrimSpace(req.URL.Query().Get("worker_group"))
	r.addWorkerStream(workerID, workerGroup, types)
	defer r.removeWorkerStream(workerID, workerGroup)
	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()

	ctx := req.Context()
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		job, wake := r.claimNext(types, workerID, workerGroup)
		if job != nil {
			r.recordWorkerSeen(workerID, workerGroup, "stream", types, job.ID)
			r.writeEvent(w, Event{Type: "job", Data: r.claimResponse(job)})
			flusher.Flush()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
			r.recordWorkerSeen(workerID, workerGroup, "stream", types, "")
		case <-keepAlive.C:
			r.recordWorkerSeen(workerID, workerGroup, "stream", types, "")
			_, _ = w.Write([]byte(": keep-alive\n\n"))
			flusher.Flush()
		}
	}
}

func (r *Registry) HandlePayloadRequest(w http.ResponseWriter, req *http.Request) {
	jobID := chi.URLParam(req, "job_id")
	var view JobView
	var body TransferRequest
	r.mu.Lock()
	job := r.jobs[jobID]
	if job == nil || !completionLeaseMatches(job, req) {
		r.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	if !canRequestTransfer(job.Status) || (completionType(job.Type) && job.Status != StatusClaimed) {
		r.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "invalid_state"})
		return
	}
	r.mu.Unlock()
	if completionType(job.Type) {
		req.Body = http.MaxBytesReader(w, req.Body, 8<<10)
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	key := "payload"
	if body.Key != nil {
		key = strings.TrimSpace(*body.Key)
	}
	r.mu.Lock()
	if !canRequestTransfer(job.Status) || (completionType(job.Type) && job.Status != StatusClaimed) {
		r.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "invalid_state"})
		return
	}
	channelID, expires := r.transfer.Create()
	readerURL := "/api/transfer/" + channelID
	writerURL := "/api/transfer/" + channelID

	info := &TransferInfo{
		ChannelID:  channelID,
		Method:     http.MethodPost,
		URL:        writerURL,
		ExpiresAt:  expires.UTC().Format(time.RFC3339),
		Key:        key,
		Properties: copyMap(body.Properties),
	}
	if job.Payloads == nil {
		job.Payloads = make(map[string]*TransferInfo)
	}
	job.Payloads[key] = info
	r.setJobStatusLocked(job, StatusAwaitingPayload, time.Now())
	view = r.viewLocked(job)
	r.mu.Unlock()

	r.publish(jobID, Event{Type: "payload", Data: info})
	r.publish(jobID, Event{Type: "status", Data: view})
	resp := map[string]any{
		"key":        key,
		"channel_id": channelID,
		"reader_url": readerURL,
		"expires_at": expires.UTC().Format(time.RFC3339),
	}
	if props := copyMap(body.Properties); props != nil {
		resp["properties"] = props
	}
	writeJSON(w, http.StatusOK, resp)
}

func (r *Registry) HandleResultRequest(w http.ResponseWriter, req *http.Request) {
	jobID := chi.URLParam(req, "job_id")
	var view JobView
	var body TransferRequest
	r.mu.Lock()
	job := r.jobs[jobID]
	if job == nil || !completionLeaseMatches(job, req) {
		r.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	if !canRequestTransfer(job.Status) || (completionType(job.Type) && job.Status != StatusRunning) {
		r.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "invalid_state"})
		return
	}
	r.mu.Unlock()
	if completionType(job.Type) {
		req.Body = http.MaxBytesReader(w, req.Body, 8<<10)
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	key := "result"
	if body.Key != nil {
		key = strings.TrimSpace(*body.Key)
	}
	r.mu.Lock()
	if !canRequestTransfer(job.Status) || (completionType(job.Type) && job.Status != StatusRunning) {
		r.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "invalid_state"})
		return
	}
	channelID, expires := r.transfer.Create()
	readerURL := "/api/transfer/" + channelID
	writerURL := "/api/transfer/" + channelID

	info := &TransferInfo{
		ChannelID:  channelID,
		Method:     http.MethodGet,
		URL:        readerURL,
		ExpiresAt:  expires.UTC().Format(time.RFC3339),
		Key:        key,
		Properties: copyMap(body.Properties),
	}
	if job.Results == nil {
		job.Results = make(map[string]*TransferInfo)
	}
	job.Results[key] = info
	r.setJobStatusLocked(job, StatusAwaitingResult, time.Now())
	view = r.viewLocked(job)
	r.mu.Unlock()

	r.publish(jobID, Event{Type: "result", Data: info})
	r.publish(jobID, Event{Type: "status", Data: view})
	resp := map[string]any{
		"key":        key,
		"channel_id": channelID,
		"writer_url": writerURL,
		"expires_at": expires.UTC().Format(time.RFC3339),
	}
	if props := copyMap(body.Properties); props != nil {
		resp["properties"] = props
	}
	writeJSON(w, http.StatusOK, resp)
}

func (r *Registry) HandleStatusUpdate(w http.ResponseWriter, req *http.Request) {
	jobID := chi.URLParam(req, "job_id")
	var view JobView
	r.mu.Lock()
	job := r.jobs[jobID]
	if job == nil || !completionLeaseMatches(job, req) {
		r.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "not_found"})
		return
	}
	if isTerminalStatus(job.Status) {
		r.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "invalid_state"})
		return
	}
	var body StatusUpdateRequest
	r.mu.Unlock()
	if completionType(job.Type) {
		req.Body = http.MaxBytesReader(w, req.Body, 8<<10)
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	state := strings.TrimSpace(body.State)
	if state == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing_state"})
		return
	}
	r.mu.Lock()
	if isTerminalStatus(job.Status) {
		r.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "invalid_state"})
		return
	}
	if completionType(job.Type) && (job.Status != StatusAwaitingPayload || state != StatusRunning) {
		r.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "invalid_state"})
		return
	}
	if body.Error != nil {
		job.Error = body.Error
	}
	now := time.Now()
	if !completionType(job.Type) {
		key := workerKey(job.ClaimedWorkerID, job.ClaimedWorkerGroup)
		if worker := r.workers[key]; worker != nil {
			worker.LastSeenAt = now
		}
	}
	r.setJobStatusLocked(job, state, now)
	if body.Progress != nil {
		job.Progress = body.Progress
	}
	view = r.viewLocked(job)
	r.mu.Unlock()

	if isTerminalStatus(state) {
		r.clearClientTimer(jobID)
	}
	r.publish(jobID, Event{Type: "status", Data: view})
	writeJSON(w, http.StatusOK, map[string]any{"status": view.Status})
}

// claimNext returns a queue-change notification when no compatible job is
// available. Capture it under the same lock as the queue scan so an enqueue
// between the scan and the caller's wait cannot be missed.
func (r *Registry) claimNext(types []string, workerID, workerGroup string) (*Job, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, id := range r.queue {
		job := r.jobs[id]
		if job == nil {
			continue
		}
		if len(types) > 0 && !contains(types, job.Type) {
			continue
		}
		if !isCompatibleClaim(job, workerID, workerGroup) {
			continue
		}
		r.queue = append(r.queue[:i], r.queue[i+1:]...)
		job.ClaimedWorkerID = workerID
		job.ClaimedWorkerGroup = workerGroup
		now := time.Now()
		if worker := r.ensureWorkerLocked(workerID, workerGroup); worker != nil {
			worker.InFlight++
			worker.LastSeenAt = now
		}
		r.setJobStatusLocked(job, StatusClaimed, now)
		r.publishLocked(job.ID, Event{Type: "status", Data: r.viewLocked(job)})
		claimed := *job
		return &claimed, nil
	}
	return nil, r.notify
}

func (r *Registry) removeFromQueue(jobID string) {
	for i, id := range r.queue {
		if id == jobID {
			r.queue = append(r.queue[:i], r.queue[i+1:]...)
			return
		}
	}
}

// signalLocked wakes every current waiter, including those whose job types
// or affinity differ from the first waiter to resume.
func (r *Registry) signalLocked() {
	close(r.notify)
	r.notify = make(chan struct{})
}

func (r *Registry) subscribe(jobID string) chan Event {
	ch := make(chan Event, 8)
	r.mu.Lock()
	if r.subs[jobID] == nil {
		r.subs[jobID] = make(map[chan Event]struct{})
	}
	r.subs[jobID][ch] = struct{}{}
	r.mu.Unlock()
	return ch
}

func (r *Registry) unsubscribe(jobID string, ch chan Event) {
	r.mu.Lock()
	if subs := r.subs[jobID]; subs != nil {
		delete(subs, ch)
		if len(subs) == 0 {
			delete(r.subs, jobID)
		}
	}
	r.mu.Unlock()
	close(ch)
}

func (r *Registry) publish(jobID string, ev Event) {
	r.mu.Lock()
	r.publishLocked(jobID, ev)
	r.mu.Unlock()
}

func (r *Registry) publishLocked(jobID string, ev Event) {
	subs := r.subs[jobID]
	for ch := range subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (r *Registry) onClientConnect(jobID string) {
	if r.clientTTL <= 0 {
		return
	}
	r.mu.Lock()
	if timer := r.clientTimers[jobID]; timer != nil {
		timer.Stop()
		delete(r.clientTimers, jobID)
	}
	r.mu.Unlock()
}

func (r *Registry) onClientDisconnect(jobID string) {
	r.startClientTimerIfIdle(jobID)
}

func (r *Registry) startClientTimerIfIdle(jobID string) {
	if r.clientTTL <= 0 {
		return
	}
	r.mu.Lock()
	job := r.jobs[jobID]
	if job == nil || job.BatchID != "" || isTerminalStatus(job.Status) || len(r.subs[jobID]) > 0 {
		r.mu.Unlock()
		return
	}
	if r.clientTimers[jobID] != nil {
		r.mu.Unlock()
		return
	}
	ttl := r.clientTTL
	timer := time.AfterFunc(ttl, func() {
		r.expireJobIfIdle(jobID)
	})
	r.clientTimers[jobID] = timer
	r.mu.Unlock()
}

func (r *Registry) clearClientTimer(jobID string) {
	r.mu.Lock()
	if timer := r.clientTimers[jobID]; timer != nil {
		timer.Stop()
		delete(r.clientTimers, jobID)
	}
	r.mu.Unlock()
}

func (r *Registry) expireJobIfIdle(jobID string) {
	r.mu.Lock()
	subs := r.subs[jobID]
	if len(subs) > 0 {
		r.mu.Unlock()
		return
	}
	if r.clientTimers[jobID] == nil {
		r.mu.Unlock()
		return
	}
	delete(r.clientTimers, jobID)
	job := r.jobs[jobID]
	if job == nil {
		r.mu.Unlock()
		return
	}
	if isTerminalStatus(job.Status) {
		r.mu.Unlock()
		return
	}
	job.Error = &JobError{Code: "client_inactive", Message: "client inactive"}
	r.setJobStatusLocked(job, StatusCanceled, time.Now())
	view := r.viewLocked(job)
	r.mu.Unlock()

	logx.Log.Warn().Str("job_id", jobID).Msg("canceled job due to client inactivity")
	r.publish(jobID, Event{Type: "status", Data: view})
}

func (r *Registry) writeEvent(w http.ResponseWriter, ev Event) {
	data, err := json.Marshal(ev.Data)
	if err != nil {
		logx.Log.Warn().Err(err).Str("event", ev.Type).Msg("serialize job event")
		return
	}
	if ev.Type != "" {
		_, _ = w.Write([]byte("event: " + ev.Type + "\n"))
	}
	_, _ = w.Write([]byte("data: "))
	_, _ = w.Write(data)
	_, _ = w.Write([]byte("\n\n"))
}

func (r *Registry) snapshot(jobID string) (JobView, int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job := r.jobs[jobID]
	if job == nil {
		return JobView{}, 0, false
	}
	pos := 0
	if job.Status == StatusQueued {
		for i, id := range r.queue {
			if id == jobID {
				pos = i + 1
				break
			}
		}
	}
	return r.viewLocked(job), pos, true
}

func (r *Registry) viewLocked(job *Job) JobView {
	if job == nil {
		return JobView{}
	}
	return JobView{
		ID:                 job.ID,
		BatchID:            job.BatchID,
		ClientReference:    job.ClientReference,
		Type:               job.Type,
		Status:             job.Status,
		Metadata:           copyMap(job.Metadata),
		WorkerID:           job.WorkerID,
		WorkerGroup:        job.WorkerGroup,
		ClaimedWorkerID:    job.ClaimedWorkerID,
		ClaimedWorkerGroup: job.ClaimedWorkerGroup,
		Progress:           copyMap(job.Progress),
		Error:              copyError(job.Error),
		Payloads:           copyTransfers(job.Payloads),
		Results:            copyTransfers(job.Results),
		CreatedAt:          job.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:          job.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func (r *Registry) claimResponse(job *Job) map[string]any {
	if job == nil {
		return map[string]any{}
	}
	return map[string]any{
		"job_id":               job.ID,
		"type":                 job.Type,
		"metadata":             copyMap(job.Metadata),
		"worker_id":            job.WorkerID,
		"worker_group":         job.WorkerGroup,
		"claimed_worker_id":    job.ClaimedWorkerID,
		"claimed_worker_group": job.ClaimedWorkerGroup,
	}
}

func (r *Registry) setJobStatusLocked(job *Job, status string, now time.Time) {
	if job == nil {
		return
	}
	prev := job.Status
	if status == StatusClaimed && job.ClaimedAt.IsZero() {
		job.ClaimedAt = now
	}
	terminal := !isTerminalStatus(prev) && isTerminalStatus(status)
	if terminal {
		if !completionType(job.Type) {
			key := workerKey(job.ClaimedWorkerID, job.ClaimedWorkerGroup)
			if worker := r.workers[key]; worker != nil && worker.InFlight > 0 {
				worker.InFlight--
				worker.lastTerminalAt = now
				if status == StatusFailed {
					worker.FailuresTotal++
				}
				if status == StatusCanceled && job.Error != nil && job.Error.Code == "client_inactive" {
					worker.AbandonedJobs++
				}
			}
		}
		if job.completionCancel != nil {
			job.completionCancel()
			job.completionCancel = nil
			job.completionLease = ""
		}
		if prev == StatusQueued {
			r.removeFromQueue(job.ID)
		}
		if (status == StatusCanceled || (status == StatusFailed && completionType(job.Type))) && r.transfer != nil {
			for _, channels := range []map[string]*TransferInfo{job.Payloads, job.Results} {
				for _, info := range channels {
					r.transfer.CancelPending(info.ChannelID)
				}
			}
		}
		r.stats.recordTerminal(job, status, now)
		stats := r.typeStats[job.Type]
		if stats == nil && len(r.typeStats) < maxTrackedJobTypes && len(job.Type) <= 1024 {
			stats = &jobStats{}
			r.typeStats[job.Type] = stats
		}
		if stats != nil {
			stats.recordTerminal(job, status, now)
		}
	}
	switch status {
	case StatusClaimed, StatusAwaitingPayload, StatusRunning, StatusAwaitingResult:
		worker := job.ClaimedWorkerID
		if worker == "" {
			worker = job.ClaimedWorkerGroup
		}
		job.activity.Set(activity.Processing, worker)
	case StatusCompleted, StatusFailed, StatusCanceled:
		code := ""
		if status == StatusFailed {
			code = "job_failed"
			if completionType(job.Type) && job.Error != nil && job.Error.Code != "" {
				code = job.Error.Code
			}
		}
		job.activity.Finish(activity.Status(status), code)
		job.activity = nil
	}
	job.Status = status
	job.UpdatedAt = now
	r.updateBatchJobLocked(job, terminal)
}

func (stats *jobStats) recordTerminal(job *Job, status string, now time.Time) {
	switch status {
	case StatusCompleted:
		stats.CompletedJobs++
		stats.LastCompletedAt = now
	case StatusFailed:
		stats.FailedJobs++
		stats.LastFailedAt = now
	case StatusCanceled:
		stats.CanceledJobs++
		stats.LastCanceledAt = now
	default:
		return
	}
	if !job.CreatedAt.IsZero() && !now.Before(job.CreatedAt) {
		stats.EndToEndTotal += now.Sub(job.CreatedAt)
		stats.EndToEndSamples++
	}
	if !job.ClaimedAt.IsZero() && !now.Before(job.ClaimedAt) {
		stats.QueueWaitTotal += job.ClaimedAt.Sub(job.CreatedAt)
		stats.QueueWaitSamples++
		stats.ServiceTotal += now.Sub(job.ClaimedAt)
		stats.ServiceSamples++
	} else if status == StatusCanceled && !job.CreatedAt.IsZero() && !now.Before(job.CreatedAt) {
		stats.QueueWaitTotal += now.Sub(job.CreatedAt)
		stats.QueueWaitSamples++
	}
}

func formatOptionalTime(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339)
}

func averageDurationMS(total time.Duration, count uint64) int64 {
	if count == 0 {
		return 0
	}
	return total.Milliseconds() / int64(count)
}

func inflightStart(job *Job) time.Time {
	if job == nil {
		return time.Time{}
	}
	if !job.ClaimedAt.IsZero() {
		return job.ClaimedAt
	}
	if !job.UpdatedAt.IsZero() {
		return job.UpdatedAt
	}
	return job.CreatedAt
}

func ageSeconds(now, ts time.Time) int64 {
	if ts.IsZero() || now.Before(ts) {
		return 0
	}
	return int64(now.Sub(ts) / time.Second)
}

func (r *Registry) StateSnapshot() StateView {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	r.pruneWorkersLocked(now)

	types := make(map[string]*JobTypeSummary)
	getType := func(name string) *JobTypeSummary {
		if types[name] == nil {
			types[name] = &JobTypeSummary{Type: name}
		}
		return types[name]
	}
	for name, stats := range r.typeStats {
		row := getType(name)
		row.CompletedJobs = stats.CompletedJobs
		row.FailedJobs = stats.FailedJobs
		row.CanceledJobs = stats.CanceledJobs
		row.AvgQueueWaitMS = averageDurationMS(stats.QueueWaitTotal, stats.QueueWaitSamples)
		row.AvgEndToEndMS = averageDurationMS(stats.EndToEndTotal, stats.EndToEndSamples)
	}
	unrestrictedWorkers := 0

	state := StateView{
		Batches: r.batchStateLocked(),
		Workers: make([]WorkerActivityView, 0, len(r.workers)),
		Jobs:    make([]JobView, 0, minInt(len(r.jobs), maxStateJobs)),
	}
	state.Summary.CompletedJobs = r.stats.CompletedJobs
	state.Summary.FailedJobs = r.stats.FailedJobs
	state.Summary.CanceledJobs = r.stats.CanceledJobs
	state.Summary.AvgQueueWaitMS = averageDurationMS(r.stats.QueueWaitTotal, r.stats.QueueWaitSamples)
	state.Summary.AvgServiceMS = averageDurationMS(r.stats.ServiceTotal, r.stats.ServiceSamples)
	state.Summary.AvgEndToEndMS = averageDurationMS(r.stats.EndToEndTotal, r.stats.EndToEndSamples)
	state.Summary.LastCompletedAt = formatOptionalTime(r.stats.LastCompletedAt)
	state.Summary.LastFailedAt = formatOptionalTime(r.stats.LastFailedAt)
	state.Summary.LastCanceledAt = formatOptionalTime(r.stats.LastCanceledAt)
	workerKeys := make([]string, 0, len(r.workers))
	for key := range r.workers {
		workerKeys = append(workerKeys, key)
	}
	sort.Strings(workerKeys)
	for _, key := range workerKeys {
		w := r.workers[key]
		if w == nil {
			continue
		}
		active := w.InFlight > 0 || now.Sub(w.LastSeenAt) <= workerActiveWindow
		if active {
			state.Summary.ActiveWorkers++
			if len(w.Types) == 0 {
				unrestrictedWorkers++
			}
			seen := make(map[string]bool, len(w.Types))
			for _, name := range w.Types {
				if !seen[name] {
					getType(name).ActiveWorkers++
					seen[name] = true
				}
			}
		}
		state.Summary.RecentWorkers++
		if w.StreamCount > 0 {
			state.Summary.StreamingWorkers++
		}
		view := WorkerActivityView{
			Key:           w.Key,
			WorkerID:      w.WorkerID,
			WorkerGroup:   w.WorkerGroup,
			LastSeenAt:    w.LastSeenAt.UTC().Format(time.RFC3339),
			LastClaimMode: w.LastClaimMode,
			LastJobID:     w.LastJobID,
			Types:         append([]string(nil), w.Types...),
			StreamCount:   w.StreamCount,
			InFlight:      w.InFlight,
			FailuresTotal: w.FailuresTotal,
			AbandonedJobs: w.AbandonedJobs,
			Active:        active,
		}
		if !w.LastClaimAt.IsZero() {
			view.LastClaimAt = w.LastClaimAt.UTC().Format(time.RFC3339)
		}
		state.Workers = append(state.Workers, view)
	}

	ids := make([]string, 0, len(r.jobs))
	for id := range r.jobs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return r.jobs[ids[i]].UpdatedAt.After(r.jobs[ids[j]].UpdatedAt)
	})
	for _, id := range ids {
		job := r.jobs[id]
		if job == nil {
			continue
		}
		state.Summary.TotalJobs++
		row := getType(job.Type)
		switch job.Status {
		case StatusQueued:
			state.Summary.QueuedJobs++
			row.QueuedJobs++
			if age := ageSeconds(now, job.CreatedAt); age > state.Summary.OldestQueuedSeconds {
				state.Summary.OldestQueuedSeconds = age
			}
		case StatusClaimed:
			state.Summary.ClaimedJobs++
			row.ClaimedJobs++
			if age := ageSeconds(now, inflightStart(job)); age > state.Summary.OldestInflightSeconds {
				state.Summary.OldestInflightSeconds = age
			}
		case StatusRunning:
			state.Summary.RunningJobs++
			row.RunningJobs++
			if age := ageSeconds(now, inflightStart(job)); age > state.Summary.OldestInflightSeconds {
				state.Summary.OldestInflightSeconds = age
			}
		case StatusAwaitingPayload, StatusAwaitingResult:
			state.Summary.AwaitingTransfers++
			row.AwaitingTransfers++
			if age := ageSeconds(now, inflightStart(job)); age > state.Summary.OldestInflightSeconds {
				state.Summary.OldestInflightSeconds = age
			}
		case StatusCompleted, StatusFailed, StatusCanceled:
			state.Summary.TerminalJobs++
		}
		if len(state.Jobs) < maxStateJobs {
			view := r.viewLocked(job)
			if job.Status == StatusQueued {
				for i, qid := range r.queue {
					if qid == id {
						view.QueuePosition = i + 1
						break
					}
				}
			}
			state.Jobs = append(state.Jobs, view)
		}
	}
	state.Types = make([]JobTypeSummary, 0, len(types))
	for _, row := range types {
		row.ActiveWorkers += unrestrictedWorkers
		state.Types = append(state.Types, *row)
	}
	sort.Slice(state.Types, func(i, j int) bool { return state.Types[i].Type < state.Types[j].Type })
	return state
}

func (r *Registry) StateHTML() string {
	return `
<div class="jobs-view">
  <style>
    .jobs-view h3 { margin: 0 0 .75rem; }
    .jobs-view .jobs-queue { margin-bottom: 1.25rem; }
    .jobs-worker-scroll { max-height: min(55vh, 36rem); }
    .jobs-worker-scroll thead th { position: sticky; top: 0; z-index: 1; }
  </style>
  <h3 id="jobs-types-title">Job types</h3>
  <div class="table-scroll jobs-worker-scroll jobs-queue" tabindex="0" role="region" aria-labelledby="jobs-types-title">
    <table class="overview-table">
      <thead><tr>
        <th scope="col">Job type</th><th scope="col" class="numeric">Active workers</th>
        <th scope="col" class="numeric">Queued</th><th scope="col" class="numeric">Claimed</th>
        <th scope="col" class="numeric">Running</th><th scope="col" class="numeric">Awaiting transfer</th>
        <th scope="col" class="numeric">Completed</th><th scope="col" class="numeric">Failed</th>
        <th scope="col" class="numeric">Canceled</th><th scope="col" class="numeric">Avg. queue wait</th>
        <th scope="col" class="numeric">Avg. end-to-end</th>
      </tr></thead>
      <tbody class="jobs-types"></tbody>
    </table>
    <p class="empty jobs-types-empty" hidden>No job types recorded.</p>
  </div>
  <h3 id="jobs-queue-title">Queue health</h3>
  <div class="table-scroll jobs-queue" tabindex="0" role="region" aria-labelledby="jobs-queue-title">
    <table class="overview-table">
      <thead><tr>
        <th scope="col" class="numeric">Queued jobs</th><th scope="col" class="numeric">Oldest queued</th>
        <th scope="col" class="numeric">Running</th><th scope="col" class="numeric">Awaiting transfer</th>
        <th scope="col" class="numeric">Avg. queue wait</th><th scope="col" class="numeric">Avg. end-to-end</th>
        <th scope="col" class="numeric">Completed</th><th scope="col" class="numeric">Failed</th>
      </tr></thead>
      <tbody><tr class="jobs-summary"></tr></tbody>
    </table>
  </div>
  <h3 id="jobs-batches-title">Batches</h3>
  <p class="muted jobs-batch-summary"></p>
  <div class="table-scroll jobs-worker-scroll jobs-queue" tabindex="0" role="region" aria-labelledby="jobs-batches-title">
    <table class="overview-table">
      <thead><tr>
        <th scope="col">Batch</th><th scope="col">Status</th><th scope="col">Progress</th>
        <th scope="col" class="numeric">Pending</th><th scope="col" class="numeric">Admitted</th>
        <th scope="col" class="numeric">Completed</th><th scope="col" class="numeric">Failed</th>
        <th scope="col" class="numeric">Canceled</th>
      </tr></thead>
      <tbody class="jobs-batches"></tbody>
    </table>
    <p class="empty jobs-batches-empty" hidden>No batches retained.</p>
  </div>
  <h3 id="jobs-worker-title">Workers</h3>
  <div class="table-scroll jobs-worker-scroll" tabindex="0" role="region" aria-labelledby="jobs-worker-title">
    <table class="overview-table">
      <thead><tr>
        <th scope="col">Worker</th><th scope="col">Status</th><th scope="col">Group</th>
        <th scope="col">Job types</th><th scope="col">Claim mode</th>
        <th scope="col" class="numeric">In flight</th><th scope="col" class="numeric" title="Failed and abandoned jobs">Errors</th><th scope="col" class="numeric">Claim streams</th><th scope="col">Last seen</th>
      </tr></thead>
      <tbody class="jobs-workers"></tbody>
    </table>
  </div>
  <p class="empty jobs-empty" hidden>No recent worker claim activity.</p>
  <script>(function(){
    const root = document.currentScript.closest('.jobs-view');
    const summary = root.querySelector('.jobs-summary');
    const workers = root.querySelector('.jobs-workers');
    const types = root.querySelector('.jobs-types');
    const typesEmpty = root.querySelector('.jobs-types-empty');
    const batches = root.querySelector('.jobs-batches');
    const batchSummary = root.querySelector('.jobs-batch-summary');
    const batchesEmpty = root.querySelector('.jobs-batches-empty');
    const empty = root.querySelector('.jobs-empty');
    const number = new Intl.NumberFormat();
    function duration(ms) {
      if (ms < 1000) return number.format(Math.round(ms)) + ' ms';
      if (ms < 60000) return (ms / 1000).toFixed(1) + ' s';
      if (ms < 3600000) return (ms / 60000).toFixed(1) + ' min';
      return (ms / 3600000).toFixed(1) + ' h';
    }
    function cell(row, value, className, heading) {
      const node = document.createElement(heading ? 'th' : 'td');
      if (heading) node.scope = 'row';
      if (className) node.className = className;
      node.textContent = value;
      row.append(node);
      return node;
    }
    window.NFRX.registerRenderer('jobs', state => {
      const health = state.summary || {};
      const queued = health.queued_jobs || 0;
      summary.replaceChildren();
      for (const value of [number.format(queued), queued ? duration((health.oldest_queued_seconds || 0) * 1000) : '—',
        number.format(health.running_jobs || 0), number.format(health.awaiting_transfers || 0),
        duration(health.avg_queue_wait_ms || 0), duration(health.avg_end_to_end_ms || 0),
        number.format(health.completed_jobs || 0), number.format(health.failed_jobs || 0)]) {
        cell(summary, value, 'numeric');
      }
      const typeRows = document.createDocumentFragment();
      for (const type of state.types || []) {
        const row = document.createElement('tr');
        cell(row, type.type, 'name', true);
        for (const value of [type.active_workers, type.queued_jobs, type.claimed_jobs, type.running_jobs,
          type.awaiting_transfers, type.completed_jobs, type.failed_jobs, type.canceled_jobs]) {
          cell(row, number.format(value), 'numeric');
        }
        const hasHistory = type.completed_jobs + type.failed_jobs + type.canceled_jobs > 0;
        cell(row, hasHistory ? duration(type.avg_queue_wait_ms) : '—', 'numeric');
        cell(row, hasHistory ? duration(type.avg_end_to_end_ms) : '—', 'numeric');
        typeRows.append(row);
      }
      types.replaceChildren(typeRows);
      typesEmpty.hidden = types.children.length > 0;
      const batchState = state.batches || {};
      batchSummary.textContent = number.format(batchState.running || 0) + ' running · ' +
        number.format(batchState.completed || 0) + ' finished · ' + number.format(batchState.canceled || 0) + ' canceled';
      const batchRows = document.createDocumentFragment();
      for (const batch of batchState.recent || []) {
        const row = document.createElement('tr');
        const label = cell(row, batch.batch_id, 'name', true);
        label.title = new Date(batch.created_at).toLocaleString();
        cell(row, batch.status[0].toUpperCase() + batch.status.slice(1));
        const terminal = batch.completed + batch.failed + batch.canceled;
        cell(row, number.format(terminal) + ' / ' + number.format(batch.total));
        cell(row, number.format(batch.pending), 'numeric');
        cell(row, number.format(batch.active) + ' / ' + number.format(batch.max_active_jobs), 'numeric');
        for (const value of [batch.completed, batch.failed, batch.canceled]) cell(row, number.format(value), 'numeric');
        batchRows.append(row);
      }
      batches.replaceChildren(batchRows);
      batchesEmpty.hidden = batches.children.length > 0;
      const rows = document.createDocumentFragment();
      for (const worker of state.workers || []) {
        const row = document.createElement('tr');
        cell(row, worker.worker_id || 'Group only', 'name', true);
        const status = document.createElement('span');
        status.className = 'status';
        status.dataset.tone = worker.active ? 'live' : 'warn';
        status.textContent = worker.inflight > 0 ? 'Working' : worker.active ? 'Idle' : 'Recent';
        cell(row, '').append(status);
        cell(row, worker.worker_group || '—');
        cell(row, worker.types?.join(', ') || '—', 'name');
        cell(row, worker.last_claim_mode || '—');
        cell(row, number.format(worker.inflight || 0), 'numeric');
        const failed = worker.failures_total || 0;
        const abandoned = worker.abandoned_jobs || 0;
        cell(row, number.format(failed + abandoned), 'numeric').title =
          number.format(failed) + ' failed, ' + number.format(abandoned) + ' abandoned';
        cell(row, number.format(worker.stream_count || 0), 'numeric');
        cell(row, worker.last_seen_at ? new Date(worker.last_seen_at).toLocaleString() : '—');
        rows.append(row);
      }
      workers.replaceChildren(rows);
      empty.hidden = workers.children.length > 0;
    });
  })();</script>
</div>`
}

func isCompatibleClaim(job *Job, workerID, workerGroup string) bool {
	if job == nil {
		return false
	}
	if job.WorkerID != "" && job.WorkerID != workerID {
		return false
	}
	if job.WorkerGroup != "" && job.WorkerGroup != workerGroup {
		return false
	}
	return true
}

func parseListQuery(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	res := make([]string, 0, len(values))
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				res = append(res, part)
			}
		}
	}
	if len(res) == 0 {
		return nil
	}
	return res
}

func (r *Registry) recordWorkerSeen(workerID, workerGroup, mode string, types []string, jobID string) {
	key := workerKey(workerID, workerGroup)
	if key == "" {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneWorkersLocked(now)
	w := r.ensureWorkerLocked(workerID, workerGroup)
	w.LastSeenAt = now
	if mode != "" {
		w.LastClaimMode = mode
	}
	if len(types) > 0 {
		w.Types = append([]string(nil), types...)
	}
	if jobID != "" {
		w.LastClaimAt = now
		w.LastJobID = jobID
	}
}

func (r *Registry) addWorkerStream(workerID, workerGroup string, types []string) {
	key := workerKey(workerID, workerGroup)
	if key == "" {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneWorkersLocked(now)
	w := r.ensureWorkerLocked(workerID, workerGroup)
	w.LastSeenAt = now
	w.LastClaimMode = "stream"
	if len(types) > 0 {
		w.Types = append([]string(nil), types...)
	}
	w.StreamCount++
}

func (r *Registry) removeWorkerStream(workerID, workerGroup string) {
	key := workerKey(workerID, workerGroup)
	if key == "" {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneWorkersLocked(now)
	if w := r.workers[key]; w != nil && w.StreamCount > 0 {
		w.StreamCount--
		w.LastSeenAt = now
	}
}

func (r *Registry) ensureWorkerLocked(workerID, workerGroup string) *WorkerActivity {
	key := workerKey(workerID, workerGroup)
	if key == "" {
		return nil
	}
	w := r.workers[key]
	if w == nil {
		w = &WorkerActivity{
			Key:         key,
			WorkerID:    workerID,
			WorkerGroup: workerGroup,
		}
		r.workers[key] = w
	}
	return w
}

func (r *Registry) pruneWorkersLocked(now time.Time) {
	for key, w := range r.workers {
		if w == nil {
			delete(r.workers, key)
			continue
		}
		if w.StreamCount > 0 || w.InFlight > 0 {
			continue
		}
		if !w.LastSeenAt.IsZero() && now.Sub(w.LastSeenAt) > workerRetention &&
			now.Sub(w.lastTerminalAt) > workerRetention {
			delete(r.workers, key)
		}
	}
}

func workerKey(workerID, workerGroup string) string {
	workerID = strings.TrimSpace(workerID)
	workerGroup = strings.TrimSpace(workerGroup)
	if workerID == "" && workerGroup == "" {
		return ""
	}
	return workerID + "::" + workerGroup
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func contains(list []string, v string) bool {
	for _, it := range list {
		if it == v {
			return true
		}
	}
	return false
}

func canRequestTransfer(state string) bool {
	switch state {
	case StatusClaimed, StatusRunning, StatusAwaitingPayload, StatusAwaitingResult:
		return true
	default:
		return false
	}
}

func copyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func copyError(err *JobError) *JobError {
	if err == nil {
		return nil
	}
	cp := *err
	return &cp
}

func copyTransfer(info *TransferInfo) *TransferInfo {
	if info == nil {
		return nil
	}
	cp := *info
	cp.Properties = copyMap(info.Properties)
	return &cp
}

func copyTransfers(src map[string]*TransferInfo) map[string]*TransferInfo {
	if src == nil {
		return nil
	}
	dst := make(map[string]*TransferInfo, len(src))
	for k, v := range src {
		dst[k] = copyTransfer(v)
	}
	return dst
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
