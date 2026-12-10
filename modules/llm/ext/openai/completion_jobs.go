package openai

import (
	"context"
	"crypto/sha256"
	"net/http"
	"time"

	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	"github.com/gaspardpetit/nfrx/sdk/base/inflight"
	basemetrics "github.com/gaspardpetit/nfrx/sdk/base/metrics"
	baseworker "github.com/gaspardpetit/nfrx/sdk/base/worker"
)

func (q *CompletionQueue) ExecuteCompletionJob(ctx context.Context, job spi.CompletionJob, claim func(string, func() bool) bool, scheduler *baseworker.ScoreThenLeastBusyScheduler, reserve int, timeout time.Duration, state spi.ServerState) string {
	path := "/chat/completions"
	if job.Type == "completion.response" {
		path = "/responses"
	}
	msg := ctrl.HTTPProxyRequestMessage{
		Type: "http_proxy_request", Method: http.MethodPost, Path: path, RequestID: job.ID,
		CompletionJob: &ctrl.CompletionJobOffer{Model: job.Model, Lease: job.Lease},
	}
	key := affinityKey{model: sha256.Sum256([]byte(job.Model)), digest: sha256.Sum256([]byte(job.PromptCacheKey))}
	request := queuedRequest{id: job.ID, model: job.Model, tier: tierFlex}
	ch := make(chan interface{}, 8)
	var worker *baseworker.Worker
	dispatch := func() bool {
		if ctx.Err() != nil || (state != nil && state.IsDraining()) {
			return false
		}
		preferred := ""
		if job.PromptCacheKey != "" {
			preferred = q.affinity.lookup(key, time.Now())
		}
		candidate, err := scheduler.PickCompletionJobWorker(job.Model, preferred, "", reserve)
		if err != nil || !claim(candidate.ID, func() bool {
			active := inflight.Drainable()
			active.Inc()
			if (state != nil && state.IsDraining()) || !candidate.TryDispatchCompletionJob(job.ID, ch, msg, reserve) {
				active.Dec()
				return false
			}
			return true
		}) {
			return false
		}
		worker = candidate
		if job.PromptCacheKey != "" {
			q.affinity.remember(key, worker.ID, time.Now())
		}
		return true
	}
	// Jobs owns the waiting window. Yield to eligible live requests without
	// occupying the live queue's bounded admission capacity.
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for !q.tryDispatch(request, dispatch) {
		select {
		case <-ctx.Done():
			return "completion_canceled"
		case <-ticker.C:
		}
	}
	ticker.Stop()
	defer inflight.Drainable().Dec()
	started := time.Now()
	q.mx.RecordJobStart(worker.ID)
	basemetrics.RecordStart("llm", "worker", job.Type, job.Model)
	released := false
	release := func(status int, input, output uint64, code string) {
		if released {
			return
		}
		released = true
		worker.ReleaseJobSlot()
		duration := time.Since(started)
		success := status >= 200 && status < 300
		q.mx.RecordJobEnd(worker.ID, job.Model, duration, input, output, 0, success, code)
		basemetrics.RecordComplete("llm", "worker", job.Type, job.Model, code, success, duration)
		if input > 0 {
			q.mx.AddWorkerTokens(worker.ID, "in", input)
			basemetrics.AddSize("llm", "worker", job.Type, job.Model, "tokens_in", input)
		}
		if output > 0 {
			q.mx.AddWorkerTokens(worker.ID, "out", output)
			basemetrics.AddSize("llm", "worker", job.Type, job.Model, "tokens_out", output)
		}
	}
	defer release(0, 0, 0, "completion_interrupted")
	defer worker.RemoveJob(job.ID)
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			worker.TrySend(ctrl.HTTPProxyCancelMessage{Type: "http_proxy_cancel", RequestID: job.ID})
			return "completion_canceled"
		case <-timer.C:
			worker.TrySend(ctrl.HTTPProxyCancelMessage{Type: "http_proxy_cancel", RequestID: job.ID})
			return "completion_timeout"
		case event, ok := <-ch:
			if !ok {
				return "completion_worker_disconnected"
			}
			switch m := event.(type) {
			case ctrl.CompletionJobGeneratedMessage:
				code := ""
				if m.Status < 200 || m.Status >= 300 {
					code = "completion_upstream_error"
				}
				release(m.Status, m.InputTokens, m.OutputTokens, code)
				timer.Reset(65 * time.Second)
			case ctrl.HTTPProxyResponseEndMessage:
				if m.Error != nil {
					return m.Error.Code
				}
				return ""
			}
		}
	}
}
