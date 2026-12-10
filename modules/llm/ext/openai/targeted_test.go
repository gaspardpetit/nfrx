package openai

import (
	"testing"

	"github.com/gaspardpetit/nfrx/modules/llm/ext/adapters"
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	baseworker "github.com/gaspardpetit/nfrx/sdk/base/worker"
)

type workerCandidateSnapshot struct {
	spi.WorkerRegistry
	candidates []spi.WorkerRef
}

func (r workerCandidateSnapshot) WorkersForLabel(string) []spi.WorkerRef {
	return r.candidates
}

func TestFullTargetedWorkerDoesNotBlockQueue(t *testing.T) {
	registry := baseworker.NewRegistry()
	registry.Add(&baseworker.Worker{ID: "target", Labels: map[string]bool{"target-model": true}, MaxConcurrency: 1})
	reg := adapters.NewWorkerRegistry(registry)
	// Capture a candidate as the registry would while it still has a free slot.
	snapshot := workerCandidateSnapshot{WorkerRegistry: reg, candidates: reg.WorkersForLabel("target-model")}
	scheduler := targetedScheduler{reg: snapshot, targetID: "target"}
	registry.IncInFlight("target")

	q := NewCompletionQueue(nil, 2)
	for _, tier := range []serviceTier{tierPriority, tierDefault} {
		request := queuedRequest{id: "targeted", model: "target-model", tier: tier, canDispatch: func() bool {
			_, err := pickGenerationWorker(scheduler, "target-model", "", "", tier, 50)
			return err == nil
		}}
		if _, ok := q.enter(request); !ok {
			t.Fatal("enqueue targeted request")
		}
		if !q.tryDispatch(queuedRequest{id: "unrelated", model: "other-model", tier: tierDefault}, func() bool { return true }) {
			t.Fatalf("full targeted worker blocked unrelated work at tier %v", tier)
		}
		q.Leave(request.id)
	}
	registry.DecInFlight("target")
	if _, err := scheduler.PickWorker("target-model"); err != nil {
		t.Fatalf("target did not become eligible after releasing capacity: %v", err)
	}
	if _, err := scheduler.PickWorkerWithReserve("target-model", "", "", 50); err == nil {
		t.Fatal("flex should leave the only slot free")
	}
}
