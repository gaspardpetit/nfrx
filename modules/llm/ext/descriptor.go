package llm

import (
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	baseworker "github.com/gaspardpetit/nfrx/sdk/base/worker"
)

// Descriptor returns the LLM plugin descriptor.
func Descriptor() spi.PluginDescriptor {
	d := spi.PluginDescriptor{
		ID:      "llm",
		Name:    "LLM Gateway",
		Summary: "OpenAI-compatible API over an agent pool",
		Args: []spi.ArgSpec{
			{
				ID:          "max_parallel_embeddings",
				Flag:        "--llm-max-parallel-embeddings",
				Env:         "LLM_MAX_PARALLEL_EMBEDDINGS",
				YAML:        "plugin_options.llm.max_parallel_embeddings",
				Type:        spi.ArgInt,
				Default:     "8",
				Example:     "16",
				Description: "Maximum agents to split embeddings across",
			},
			{
				ID:          "queue_size",
				Flag:        "--llm-queue-size",
				Env:         "LLM_QUEUE_SIZE",
				YAML:        "plugin_options.llm.queue_size",
				Type:        spi.ArgInt,
				Default:     "100",
				Example:     "0",
				Description: "Maximum queued generation requests (0 disables)",
			},
			{
				ID:          "flex_reserve_percent",
				Flag:        "--llm-flex-reserve-percent",
				Env:         "LLM_FLEX_RESERVE_PERCENT",
				YAML:        "plugin_options.llm.flex_reserve_percent",
				Type:        spi.ArgInt,
				Default:     "50",
				Example:     "25",
				Description: "Percentage of each worker's slots that flex requests leave free",
			},
			{
				ID:          "queue_update_seconds",
				Flag:        "--llm-queue-update-seconds",
				Env:         "LLM_QUEUE_UPDATE_SECONDS",
				YAML:        "plugin_options.llm.queue_update_seconds",
				Type:        spi.ArgInt,
				Default:     "10",
				Example:     "5",
				Description: "Interval in seconds for queued status SSE (0 disables)",
			},
		},
	}
	// Append base worker options (shared across worker-style plugins)
	d.Args = append(d.Args, baseworker.ArgSpecs(d.ID)...)
	return d
}
