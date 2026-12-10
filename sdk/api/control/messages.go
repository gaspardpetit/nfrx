package ctrl

import "encoding/json"

type RegisterMessage struct {
	CompletionJobs bool     `json:"completion_jobs,omitempty"`
	Type           string   `json:"type"`
	WorkerID       string   `json:"worker_id"`
	WorkerName     string   `json:"worker_name,omitempty"`
	ClientKey      string   `json:"client_key"`
	Token          string   `json:"token,omitempty"`
	Models         []string `json:"models"`
	MaxConcurrency int      `json:"max_concurrency"`
	Version        string   `json:"version,omitempty"`
	BuildSHA       string   `json:"build_sha,omitempty"`
	BuildDate      string   `json:"build_date,omitempty"`
	// AgentConfig carries optional, extension-specific config values.
	// Prefer snake_case keys; values should be JSON-encodable strings.
	AgentConfig map[string]string `json:"agent_config,omitempty"`
}

type RegisterAckMessage struct {
	Type           string   `json:"type"`
	WorkerID       string   `json:"worker_id"`
	WorkerName     string   `json:"worker_name,omitempty"`
	Models         []string `json:"models,omitempty"`
	MaxConcurrency int      `json:"max_concurrency,omitempty"`
	Status         string   `json:"status,omitempty"`
}

type SessionReplacedMessage struct {
	Type       string `json:"type"`
	WorkerID   string `json:"worker_id"`
	WorkerName string `json:"worker_name,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type StatusUpdateMessage struct {
	Type           string   `json:"type"`
	MaxConcurrency int      `json:"max_concurrency"`
	Models         []string `json:"models,omitempty"`
	Status         string   `json:"status,omitempty"`
	// AgentConfig carries optional, extension-specific config updates.
	AgentConfig map[string]string `json:"agent_config,omitempty"`
}

type HeartbeatMessage struct {
	Type               string   `json:"type"`
	TS                 int64    `json:"ts"`
	HostGPUPercent     *float64 `json:"host_gpu_percent,omitempty"`
	HostCPUPercent     float64  `json:"host_cpu_percent,omitempty"`
	HostRAMUsedPercent float64  `json:"host_ram_used_percent,omitempty"`
}

type ModelsUpdateMessage struct {
	Type   string   `json:"type"`
	Models []string `json:"models"`
}

type JobChunkMessage struct {
	Type  string          `json:"type"`
	JobID string          `json:"job_id"`
	Data  json.RawMessage `json:"data"`
}

type JobResultMessage struct {
	Type  string          `json:"type"`
	JobID string          `json:"job_id"`
	Data  json.RawMessage `json:"data"`
}

type JobErrorMessage struct {
	Type    string `json:"type"`
	JobID   string `json:"job_id"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type JobRequestMessage struct {
	Type     string      `json:"type"`
	JobID    string      `json:"job_id"`
	Endpoint string      `json:"endpoint"`
	Payload  interface{} `json:"payload"`
}

type CancelJobMessage struct {
	Type  string `json:"type"`
	JobID string `json:"job_id"`
}

type HTTPProxyRequestMessage struct {
	CompletionJob *CompletionJobOffer `json:"completion_job,omitempty"`
	Type          string              `json:"type"`
	RequestID     string              `json:"request_id"`
	Method        string              `json:"method"`
	Path          string              `json:"path"`
	Headers       map[string]string   `json:"headers,omitempty"`
	Stream        bool                `json:"stream,omitempty"`
	Body          []byte              `json:"body,omitempty"`
}

type CompletionJobOffer struct {
	Model string `json:"model"`
	Lease string `json:"lease"`
}

type CompletionJobGeneratedMessage struct {
	Type         string `json:"type"`
	RequestID    string `json:"request_id"`
	Status       int    `json:"status"`
	InputTokens  uint64 `json:"input_tokens,omitempty"`
	OutputTokens uint64 `json:"output_tokens,omitempty"`
}

type HTTPProxyResponseHeadersMessage struct {
	Type      string            `json:"type"`
	RequestID string            `json:"request_id"`
	Status    int               `json:"status"`
	Headers   map[string]string `json:"headers,omitempty"`
}

type HTTPProxyResponseChunkMessage struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Data      []byte `json:"data"`
}

type HTTPProxyError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type HTTPProxyResponseEndMessage struct {
	Type      string          `json:"type"`
	RequestID string          `json:"request_id"`
	Error     *HTTPProxyError `json:"error,omitempty"`
}

type HTTPProxyCancelMessage struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
}
