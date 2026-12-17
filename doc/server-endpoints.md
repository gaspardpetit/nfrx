# Server Endpoints

Endpoints are grouped by functional area.

## System & Documentation

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `GET /healthz` | – | Basic health check. | Public |
| `GET /metrics` | – | Prometheus metrics (`METRICS_PORT` env or `--metrics-port` flag for separate address). | Public |
| `GET /api/client/openapi.json` | – | OpenAPI schema. | Public |
| `GET /api/client/*` | – | Swagger UI. | Public |

## State API

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `GET /state` | – | HTML status dashboard (requests an API token when needed). | API key |
| `GET /api/state` | – | Server state snapshot (JSON envelope). | API key |
| `GET /api/state/stream` | – | Server state stream (SSE of JSON envelope). | API key |
| `GET /api/state/activity` | optional `finished_offset` | Current and recent generation requests and Jobs. Up to 100 per group per response. | State API access for request rows. Operator key or trusted proxy role for full client identity |
| `GET /api/state/view/{id}.html` | Path `{id}` | Returns plugin-provided HTML fragment for state view. | API key |

JSON envelope shape:

```
{
  "plugins": {
    "llm": { ... plugin-defined state ... },
    "mcp": { ... plugin-defined state ... },
    ...
  }
}
```

- Each plugin contributes its own state under its ID. The server does not enforce a schema for plugin state.
- The dashboard opens on Workers, with service totals and a searchable worker table. Service tabs load `/api/state/view/{id}.html` on demand. Broker diagnostics are expandable. The raw envelope remains available from `/api/state`.
- The dashboard header shows the current viewer's name and roles when a peer
  in `ACTIVITY_TRUSTED_PROXIES` supplies `X-User-Name` and `X-User-Roles`.
  Configure the proxy to overwrite both headers with the authenticated session's
  values. Viewer identity is rendered in the uncached page.
- Request Log rows follow the `/api/state` access policy by default. They
  include request timing, routing, status, and a masked client network. If nginx supplies the access
  policy, keep the broker port private to the proxy.
- The broker only captures caller IDs and full IP addresses when
  `ACTIVITY_API_KEY` or `ACTIVITY_HTTP_ROLES` is configured. Only viewers
  authorized by a distinct operator key or a matching role from
  `ACTIVITY_TRUSTED_PROXIES` receive those fields. Other dashboard viewers
  receive those same rows with user IDs omitted and client IPs reduced to
  IPv4 /24 (for example `192.0.2.xxx`) or IPv6 /48. When nginx
  forwards over IPv4 loopback, set `ACTIVITY_TRUSTED_PROXIES=127.0.0.1` for
  trusted operator roles and forwarded client identity headers.
- Activity is kept locally in memory. The broker tracks up to 10,000 ongoing records and retains up to 10,000 finished records for at most 24 hours. It records status transitions for Chat Completions, Responses, and Jobs, and excludes payloads, response content, credentials, and cache keys. One scrolling table lists ongoing requests first, newest received first, followed by finished requests ordered by most recent finish. A broker restart clears the feed.

Notes:
- The jobs state includes current queue/running/transfer counts, recent worker claim activity, per-worker `inflight` counts for claimed jobs through completion (including transfers), per-worker failure and client-inactivity abandonment counts for retained worker records, oldest queued/inflight job age, and since-boot aggregates such as completed/failed/canceled counts and average queue/service/end-to-end timing. Queue-wait averages include jobs that were canceled before claim so queued backlog is not underreported.
- Worker state can include `host_gpu_percent` (0–100). On macOS, the worker proxy reports the highest device utilization across detected GPUs. An idle GPU reports zero. Unsupported hosts, older agents, and unavailable readings omit the field. This metric is for reporting.
- The LLM plugin’s state includes server status (`ready`, `not_ready`, `draining`), workers, models, and aggregates. Other plugins (e.g., MCP) expose their own structures.

## Inference API

These endpoints are present when the `llm` plugin is enabled.

### Worker Registration

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `GET /api/llm/connect` (WS) | Initial message `{ type: "register", client_key?: string, worker_id?: string, worker_name?: string, models?: [string], max_concurrency?: int, completion_jobs?: bool, embedding_batch_size?: int }` | Worker connects to server. | Client key |

### Client Usage

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `POST /api/llm/v1/chat/completions` | Body `{ model: string, messages: [{role: string, content: string}], stream?: bool, service_tier?: string, ... }` | Proxy OpenAI chat completions. | API key |
| `POST /api/llm/v1/responses` | Body `{ model: string, input: any, stream?: bool, service_tier?: string, prompt_cache_key?: string, ... }` | Proxy OpenAI responses. | API key |
| `POST /api/llm/v1/embeddings` | Body `{ model: string, input: any, ... }` | Proxy OpenAI embeddings; large input arrays are automatically batched per worker. | API key |
| `GET /api/llm/v1/models` | – | List models. | API key |
| `GET /api/llm/v1/models/{id}` | Path `{id}` | Get model details. | API key |
| `POST /api/llm/id/{id}/v1/chat/completions` | Path `{id}`; Body `{ model: string, messages: [{role: string, content: string}], stream?: bool, service_tier?: string, ... }` | Proxy OpenAI chat completions to a specific connected worker. | API key |
| `POST /api/llm/id/{id}/v1/responses` | Path `{id}`; Body `{ model: string, input: any, stream?: bool, service_tier?: string, ... }` | Proxy OpenAI responses to a specific connected worker. | API key |
| `POST /api/llm/id/{id}/v1/embeddings` | Path `{id}`; Body `{ model: string, input: any, ... }` | Proxy OpenAI embeddings to a specific connected worker. | API key |
| `GET /api/llm/id/{id}/v1/models` | Path `{id}` | List models advertised by a specific connected worker. | API key |
| `GET /api/llm/id/{id}/v1/models/{model}` | Path `{id}`, `{model}` | Get model details from a specific connected worker. | API key |

The `nfrx-llm` worker normalizes embedding text inputs to Unicode NFC by default.
Token ID arrays and generation requests pass through unchanged. Set
`NORMALIZE_EMBEDDING_NFC=false` on the worker to preserve the text used by an
existing index. Apply the same normalization policy to documents and queries.

### Service tiers

Chat Completions and Responses share a generation queue. `service_tier` accepts
`priority`, `default`, and `flex`. `fast` is an alias for `priority`. Omission,
`null`, and `auto` use `default`. Unsupported values return HTTP 400. nfrx
forwards the original request body to the worker.

The broker dispatches eligible requests in tier order and preserves arrival order
within each tier. An earlier request that cannot currently dispatch does not
block a later eligible request. Active jobs run to completion. Explicitly
targeted requests use the same tier rules with eligibility limited to their
chosen worker.

A `flex` dispatch must leave at least
`ceil(max_concurrency × flex_reserve_percent / 100)` slots free on its worker.
All active requests count toward occupancy. By default the reserve is 50%, so a
two-slot worker must be idle before admitting one flex request. Priority and
default requests can use all available slots. At 0% there is no flex reserve.
At 100% no worker can admit flex. Flex requests that cannot dispatch use the
normal bounded queue, or receive the usual busy response when queueing is
disabled or the queue is full.

For pooled Responses requests, `prompt_cache_key` is an optional opaque routing hint.
For each requested model and key, the broker prefers the last worker that accepted a
dispatch when it has capacity and is among the best model matches. Otherwise, the
broker uses its normal scheduler. Worker-targeted routes retain their explicit target.

Affinity is local to one broker process and shared by callers using the same model
and key. Use application-scoped opaque keys to separate affinity groups. The broker
stores a digest, accepts keys up to 1,024 bytes for affinity, and keeps at most 4,096
entries. Each successful dispatch refreshes its entry for 24 hours. A broker restart
or capacity eviction can remove entries sooner. The broker forwards the original
request body. Backend prompt-cache lifetime and actual cache hits are independent.

## Audio Transcription API

These endpoints are present when the `asr` plugin is enabled.

### Worker Registration

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `GET /api/asr/connect` (WS) | Initial message `{ type: "register", client_key?: string, worker_id?: string, worker_name?: string, models?: [string], max_concurrency?: int }` | Worker connects to server. | Client key |

### Client Usage

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `GET /api/asr/v1/models` | – | List models. | API key |
| `GET /api/asr/v1/models/{id}` | Path `{id}` | Get model details. | API key |
| `POST /api/asr/v1/audio/transcriptions` | Multipart form data: `file`, `model`, optional fields; `stream=true` for SSE | Proxy audio transcription requests. | API key |

## MCP API

These endpoints are present when the `mcp` plugin is enabled.

### MCP Registration

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `GET /api/mcp/connect` (WS) | Initial message `{ id?: string, client_name?: string, client_key?: string }` | MCP relay connects and receives an id. | Client key |

### Client (LLM) Usage

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `POST /api/mcp/id/{id}` | Path `{id}`; Body `{ jsonrpc: "2.0", id: number\|string, method: string, params?: object }` | Forward MCP JSON-RPC request to relay. | MCP token (optional) |

### Authentication schemes
- **Public** – No authentication required.
- **API key** – `Authorization: Bearer <API_KEY>`.
- **Client key** – WebSocket `register` message must include `client_key` matching server configuration. Providing a key when the server is configured without one results in an immediate failure.
- **MCP token** – Optional `Authorization: Bearer <AUTH_TOKEN>` forwarded to the MCP relay. The server neither validates nor requires this header; if the relay is configured with a token it will reject missing or invalid tokens. Future improvements may allow the relay to signal this requirement so the server can reject unauthenticated requests early.

## Transfer API

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `POST /api/transfer` | – | Create a new transfer channel; returns `channel_id` and `expires_at`. | API key or client key or roles |
| `GET /api/transfer/{channel_id}` | Path `{channel_id}` | Initiate downstream transfer (reader). | API key or client key or roles |
| `POST /api/transfer/{channel_id}` | Path `{channel_id}` | Initiate upstream transfer (writer). | API key or client key or roles |

Notes:
- Channels are in-memory and time-limited; they expire if the other side does not connect before the TTL.
- Only one reader and one writer can attach to a channel; reuse returns `409`.

## Jobs API

| Verb & Endpoint | Parameters | Description | Auth |
| --- | --- | --- | --- |
| `POST /api/jobs` | Body `{ type: string, metadata?: object }` | Create a new job. | API key or API roles |
| `POST /api/jobs/batches` | Body `{ jobs: [{ client_reference, type, metadata?, worker_id?, worker_group? }], max_active_jobs?: int }` | Submit up to 1,000 jobs with a bounded admission window. Optional UUID `Idempotency-Key`. | API key or API roles |
| `GET /api/jobs/batches/{batch_id}` | Path `{batch_id}` | Get the complete batch snapshot. | API key or API roles |
| `GET /api/jobs/batches/{batch_id}/events` | Path `{batch_id}` | Stream an initial snapshot and changed items over SSE. | API key or API roles |
| `POST /api/jobs/batches/{batch_id}/cancel` | Path `{batch_id}` | Cancel pending and unfinished items. | API key or API roles |
| `POST /api/jobs/batches/{batch_id}/input?stream_id={uuid}` | Framed binary request body | Upload payload chunks and acknowledge result chunks. | API key or API roles |
| `GET /api/jobs/batches/{batch_id}/output?stream_id={uuid}` | Path `{batch_id}`, query `stream_id` | Stream result chunks, credits, and transfer outcomes. | API key or API roles |
| `GET /api/jobs/{job_id}` | Path `{job_id}` | Fetch current job status (polling). | API key or API roles |
| `GET /api/jobs/{job_id}/events` | Path `{job_id}` | SSE stream of job events. | API key or API roles |
| `POST /api/jobs/{job_id}/cancel` | Path `{job_id}` | Cancel a job. | API key or API roles |
| `POST /api/jobs/claim` | Body `{ types?: [string], max_wait_seconds?: int }` | Claim the next queued job. | Client key or client roles |
| `POST /api/jobs/{job_id}/payload` | Path `{job_id}`; Body `{ key?: string, properties?: object }` | Request a payload transfer channel (worker reads, client writes). | Client key or client roles |
| `POST /api/jobs/{job_id}/result` | Path `{job_id}`; Body `{ key?: string, properties?: object }` | Request a result transfer channel (worker writes, client reads). | Client key or client roles |
| `POST /api/jobs/{job_id}/status` | Path `{job_id}` | Update job status/progress/error. | Client key or client roles |

Notes:
- Jobs and batches are stored in memory for the lifetime of the broker process.
- Batch descriptors can include `completion.chat` and `completion.response` with
  `metadata.model` and optional `metadata.prompt_cache_key`. They can coexist
  with ordinary Jobs types and wait for a compatible `nfrx-llm` worker with
  available flex capacity. The request body is sent on the payload channel,
  and the upstream JSON is returned on the result channel. The worker stages both bodies in temporary files.
  Completion transfer requests use a per-job
  `X-NFRX-Job-Lease` provided by the broker in the worker offer.
- `payload` and `result` endpoints create transfer channels (optional `key`, defaulting to `payload`/`result`) and emit events to the client.
- `POST /api/jobs/{job_id}/status` returns `409` with `{ "error": "invalid_state" }` if the job is in a terminal state.
