package jobs

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	"github.com/google/uuid"
)

func completionType(kind string) bool {
	return kind == "completion.chat" || kind == "completion.response"
}

func (r *Registry) SetCompletionExecutor(executor spi.CompletionJobExecutor) {
	r.completion = executor
}

func (r *Registry) validateCompletion(body CreateJobRequest) string {
	if !completionType(body.Type) {
		return ""
	}
	if r.completion == nil {
		return "completion_unavailable"
	}
	if body.WorkerID != "" || body.WorkerGroup != "" || body.Priority != 0 {
		return "invalid_completion_routing"
	}
	model, _ := body.Metadata["model"].(string)
	if model == "" || model != strings.TrimSpace(model) || len(model) > 1024 {
		return "invalid_completion_model"
	}
	for name, value := range body.Metadata {
		if name == "model" {
			continue
		}
		if key, ok := value.(string); name != "prompt_cache_key" || !ok || len(key) > 1024 {
			return "invalid_completion_metadata"
		}
	}
	return ""
}

func completionLeaseMatches(job *Job, req *http.Request) bool {
	return !completionType(job.Type) || (job.completionLease != "" &&
		subtle.ConstantTimeCompare([]byte(job.completionLease), []byte(req.Header.Get("X-NFRX-Job-Lease"))) == 1)
}

func (r *Registry) startCompletionLocked(parent context.Context, job *Job) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	job.completionCancel = cancel
	key, _ := job.Metadata["prompt_cache_key"].(string)
	spec := spi.CompletionJob{ID: job.ID, Type: job.Type, Model: job.Metadata["model"].(string), PromptCacheKey: key, Lease: uuid.NewString()}
	go func() {
		code := r.completion.ExecuteCompletionJob(ctx, spec, func(worker string, dispatch func() bool) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			if job.Status != StatusQueued || !dispatch() {
				return false
			}
			job.completionLease = spec.Lease
			job.ClaimedWorkerID = worker
			r.setJobStatusLocked(job, StatusClaimed, time.Now())
			r.publishLocked(job.ID, Event{Type: "status", Data: r.viewLocked(job)})
			return true
		})
		r.mu.Lock()
		defer r.mu.Unlock()
		if !isTerminalStatus(job.Status) {
			status := StatusCompleted
			if code != "" {
				job.Error = &JobError{Code: code}
				status = StatusFailed
			}
			r.setJobStatusLocked(job, status, time.Now())
			r.publishLocked(job.ID, Event{Type: "status", Data: r.viewLocked(job)})
		}
	}()
}
