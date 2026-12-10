package openai

import (
	"net/http"

	"github.com/gaspardpetit/nfrx/sdk/api/spi"
)

// ResponsesHandler handles POST /api/llm/v1/responses with the same dispatch and queue semantics as chat completions.
func ResponsesHandler(reg spi.WorkerRegistry, sched spi.Scheduler, metrics spi.Metrics, opts Options, queue *CompletionQueue) http.HandlerFunc {
	spec := generationProxySpec{
		endpointPath:      "/responses",
		operationName:     "llm.response",
		queueStatusWriter: queueStatusWriter,
	}
	if _, ok := sched.(affinityScheduler); ok {
		spec.affinity = &promptAffinity{}
		if queue != nil {
			spec.affinity = &queue.affinity
		}
	}
	return generationProxyHandler(reg, sched, metrics, opts, queue, spec)
}
