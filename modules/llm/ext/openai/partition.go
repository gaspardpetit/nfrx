package openai

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	basemetrics "github.com/gaspardpetit/nfrx/sdk/base/metrics"
)

// embeddingUsage and embeddingResponse are defined in embeddings.go; reuse types.

type embeddingPartitionJob struct {
	base   map[string]json.RawMessage
	inputs []json.RawMessage
	final  []json.RawMessage
	usage  embeddingUsage
	model  string
}

func newEmbeddingPartitionJob(payload map[string]json.RawMessage, inputs []json.RawMessage) *embeddingPartitionJob {
	base := make(map[string]json.RawMessage, len(payload))
	for k, v := range payload {
		if k != "input" {
			base[k] = v
		}
	}
	return &embeddingPartitionJob{base: base, inputs: inputs, final: make([]json.RawMessage, len(inputs))}
}

func (j *embeddingPartitionJob) Size() int { return len(j.inputs) }

func (j *embeddingPartitionJob) MakeChunk(start, count int) ([]byte, int) {
	if start >= len(j.inputs) {
		return nil, 0
	}
	end := start + count
	if end > len(j.inputs) {
		end = len(j.inputs)
	}
	b, _ := json.Marshal(j.inputs[start:end])
	mp := make(map[string]json.RawMessage, len(j.base)+1)
	for k, v := range j.base {
		mp[k] = v
	}
	mp["input"] = b
	body, _ := json.Marshal(mp)
	return body, end - start
}

func (j *embeddingPartitionJob) Append(resp []byte, start, count int) error {
	var r embeddingResponse
	if err := json.Unmarshal(resp, &r); err != nil {
		return err
	}
	if len(r.Data) != count {
		return fmt.Errorf("expected %d embeddings, got %d", count, len(r.Data))
	}
	chunk := make([]json.RawMessage, count)
	for _, raw := range r.Data {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			return err
		}
		var index *int
		if err := json.Unmarshal(item["index"], &index); err != nil || index == nil {
			return fmt.Errorf("embedding item requires an integer index")
		}
		local := *index
		if local < 0 || local >= count || chunk[local] != nil {
			return fmt.Errorf("invalid or duplicate embedding index %d", local)
		}
		item["index"], _ = json.Marshal(start + local)
		encoded, err := json.Marshal(item)
		if err != nil {
			return err
		}
		chunk[local] = encoded
	}
	copy(j.final[start:start+count], chunk)
	j.usage.PromptTokens += r.Usage.PromptTokens
	j.usage.TotalTokens += r.Usage.TotalTokens
	if j.model == "" {
		j.model = r.Model
	}
	return nil
}

func (j *embeddingPartitionJob) Result() []byte {
	out := embeddingResponse{Object: "list", Data: j.final, Model: j.model, Usage: j.usage}
	b, _ := json.Marshal(out)
	return b
}

func (j *embeddingPartitionJob) Path() string { return "/embeddings" }

func (j *embeddingPartitionJob) DesiredChunkSize(w spi.WorkerRef) int {
	// Use worker's preferred size; no override at job level for now.
	return w.PreferredBatchSize()
}

type embeddingObserver struct{}

func (embeddingObserver) OnChunkResult(workerID, model string, dur time.Duration, elements int, success bool) {
	// Per-chunk metrics (generic)
	// Generic request chunk metrics
	basemetrics.RecordChunkComplete("llm", "worker", "llm.embedding", model, workerID, "", success, dur)
	if elements > 0 {
		basemetrics.AddChunkSize("llm", "worker", "llm.embedding", model, workerID, "embeddings", uint64(elements))
	}
}

func (embeddingObserver) OnJobResult(model string, dur time.Duration, elements int, success bool) {
	// Record job-level metrics (generic)
	basemetrics.RecordComplete("llm", "worker", "llm.embedding", model, "", success, dur)
	if elements > 0 {
		basemetrics.AddSize("llm", "worker", "llm.embedding", model, "embeddings", uint64(elements))
	}
}

func (j *embeddingPartitionJob) Observer() spi.PartitionObserver { return embeddingObserver{} }
