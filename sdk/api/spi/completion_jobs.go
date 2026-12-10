package spi

import "context"

type CompletionJob struct {
	ID, Type, Model, PromptCacheKey, Lease string
}

// CompletionJobExecutor reserves inference capacity and monitors the worker
// until delivery finishes or the owning Jobs registry cancels the job. It
// returns an empty string on success or a public, payload-free error code.
type CompletionJobExecutor interface {
	ExecuteCompletionJob(context.Context, CompletionJob, func(string, func() bool) bool) string
}
