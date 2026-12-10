package openai

import "time"

// Options controls OpenAI-surface specifics.
type Options struct {
	RequestTimeout        time.Duration
	MaxParallelEmbeddings int
	// QueueSize caps the number of queued generation requests (0 disables queuing).
	QueueSize int
	// FlexReservePercent is the share of each worker’s slots that flex leaves free.
	FlexReservePercent int
	// QueueUpdateSeconds controls how often to emit queued status SSE lines (0 disables updates).
	QueueUpdateSeconds int
}
