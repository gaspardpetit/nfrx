# Configuration reference

This document lists configuration options for the nfrx tools. Settings can be supplied via environment variables, command line flags, or configuration files. Sample config templates with defaults live under `examples/config/`. Logging is controlled globally via `LOG_LEVEL`.

## Common

| Variable | Config key | Purpose | Default | CLI flag |
|----------|------------|---------|---------|----------|
| `LOG_LEVEL` | `log_level` | set logging verbosity (`all`, `debug`, `info`, `warn`, `error`, `fatal`, `none`) | `info` | `--log-level` |

## nfrx

The server optionally reads settings from a YAML config file. Defaults:

- macOS: `~/Library/Application Support/nfrx/server.yaml`
- Windows: `%ProgramData%\\nfrx\\server.yaml`
- Linux: `/etc/nfrx/server.yaml`

| Variable | Config key | Purpose | Default | CLI flag |
|----------|------------|---------|---------|----------|
| `CONFIG_FILE` | — | server config file path | OS-specific | `--config` |
| `PORT` | — | HTTP listen port for the public API | `8080` | `--port` |
| `METRICS_PORT` | `metrics_addr` | Prometheus metrics listen address or port | same as `PORT` | `--metrics-port` |
| `API_KEY` | — | client API key required for HTTP requests | unset (auth disabled) | `--api-key` |
| `CLIENT_KEY` | — | shared key clients must present when registering | unset | `--client-key` |
| `API_HTTP_ROLES` | `api_http_roles` | comma separated roles that grant API access via `X-User-Roles` | unset | `--api-http-roles` |
| `CLIENT_HTTP_ROLES` | `client_http_roles` | comma separated roles that grant client connect via `X-User-Roles` | unset | `--client-http-roles` |
| `ACTIVITY_API_KEY` | `activity_api_key` | optional bearer key for viewing caller IDs and IP addresses | unset | – |
| `ACTIVITY_HTTP_ROLES` | `activity_http_roles` | optional roles allowed to view caller IDs and IP addresses via trusted proxies | unset | – |
| `ACTIVITY_TRUSTED_PROXIES` | `activity_trusted_proxies` | comma-separated peer IPs or CIDRs allowed to supply dashboard viewer identity, activity identity, and operator role headers | unset | – |
| `REQUEST_TIMEOUT` | — | seconds without worker or MCP activity before timing out a request | `120` | `--request-timeout` |
| `DRAIN_TIMEOUT` | — | time to wait for in-flight requests on shutdown | `5m` | `--drain-timeout` |
| `JOBS_SSE_CLOSE_DELAY` | `jobs_sse_close_delay` | delay before closing job SSE after terminal status | `5s` | `--jobs-sse-close-delay` |
| `JOBS_CLIENT_TTL` | `jobs_client_ttl` | client inactivity TTL for standalone jobs and batches when their SSE stream has no watcher (0 disables) | `30s` | `--jobs-client-ttl` |
| `ALLOWED_ORIGINS` | — | comma separated list of allowed CORS origins | unset (deny all) | `--allowed-origins` |
| `REDIS_ADDR` | `redis_addr` | Redis connection URL for server state (e.g. `redis://:pass@host:6379/0`, `redis-sentinel://host:26379/mymaster`) | unset | `--redis-addr` |
| `PLUGINS` | `plugins` | comma separated list of plugins to enable (`llm`, `mcp`, `asr`, or `*` for all) | `*` | `--plugins` |
| `BROKER_MAX_REQ_BYTES` | — | maximum MCP request size in bytes | `10485760` | — |
| `BROKER_MAX_RESP_BYTES` | — | maximum MCP response size in bytes | `10485760` | — |
| `BROKER_WS_HEARTBEAT_MS` | — | MCP WebSocket heartbeat interval in milliseconds | `15000` | — |
| `BROKER_WS_DEAD_AFTER_MS` | — | MCP WebSocket idle timeout in milliseconds | `45000` | — |
| `BROKER_MAX_CONCURRENCY_PER_CLIENT` | — | maximum concurrent MCP sessions per client | `16` | — |

Plugin-specific options can be supplied in YAML under `plugin_options.<plugin>.<key>` and are passed directly to that plugin.

## nfrx-llm

The worker optionally reads settings from a YAML config file. Defaults:

- macOS: `~/Library/Application Support/nfrx/worker.yaml`
- Windows: `%ProgramData%\\nfrx\\worker.yaml`
- Linux: `/etc/nfrx/worker.yaml`

| Variable | Config key | Purpose | Default | CLI flag |
|----------|------------|---------|---------|----------|
| `CONFIG_FILE` | — | worker config file path | OS-specific | `--config` |
| `LOG_DIR` | — | directory for worker log files | OS-specific (none on Linux) | `--log-dir` |
| `SERVER_URL` | `server_url` | server WebSocket URL for registration | `ws://localhost:8080/api/llm/connect` | `--server-url` |
| `CLIENT_KEY` | `client_key` | shared secret for authenticating with the server | unset | `--client-key` |
| `COMPLETION_BASE_URL` | `completion_base_url` | base URL of the completion API | `http://127.0.0.1:11434/v1` | `--completion-base-url` |
| `COMPLETION_API_KEY` | — | API key for the completion API | unset | `--completion-api-key` |
| `COMPLETION_AGENT_VERSION` | `completion_agent_version` | backend completion agent version to advertise to the server; overrides backend-probe discovery from `/props` or `/api/version` when set | unset | `--completion-agent-version` |
| `API_STYLE` | `api_style` | backend API style for model discovery (`openai` or `ollama`) | `openai` | `--api-style` |
| `MAX_CONCURRENCY` | `max_concurrency` | maximum number of jobs processed concurrently | `2` | `--max-concurrency` |
| `NORMALIZE_EMBEDDING_NFC` | `normalize_embedding_nfc` | normalize embedding text to Unicode NFC before forwarding it to the backend | `true` | `--normalize-embedding-nfc=false` to disable |
| `EMBEDDING_BATCH_SIZE` | `embedding_batch_size` | ideal number of inputs per embeddings call | `0` | `--embedding-batch-size` |
| `CLIENT_ID` | — | client identifier (random if unset) | unset | `--client-id` |
| `STATUS_ADDR` | `status_addr` | local status HTTP listen address | unset (disabled) | `--status-addr` |
| `METRICS_PORT` | `metrics_addr` | Prometheus metrics listen address or port | unset (disabled) | `--metrics-port` |
| `DRAIN_TIMEOUT` | — | time to wait for in-flight jobs on shutdown | `1m` | `--drain-timeout` |
| `MODEL_POLL_INTERVAL` | — | interval for polling Ollama for model changes | `1m` | `--model-poll-interval` |
| `CLIENT_NAME` | — | worker display name | hostname (or random) | `--client-name` |
| `RECONNECT` | — | reconnect to server on failure | `false` | `--reconnect`, `-r` |
| `REQUEST_TIMEOUT` | — | seconds without backend feedback before failing a job | `300` | `--request-timeout` |

## nfrx (LLM plugin options)

These apply to the `llm` plugin surface under `/api/llm/*` and are configured via the server config (not the worker).

| Variable | Config key | Purpose | Default | CLI flag |
|----------|------------|---------|---------|----------|
| `LLM_MAX_PARALLEL_EMBEDDINGS` | `plugin_options.llm.max_parallel_embeddings` | maximum agents to split embeddings across | `8` | `--llm-max-parallel-embeddings` |
| `LLM_QUEUE_SIZE` | `plugin_options.llm.queue_size` | maximum queued generation requests (0 disables queueing) | `100` | `--llm-queue-size` |
| `LLM_FLEX_RESERVE_PERCENT` | `plugin_options.llm.flex_reserve_percent` | minimum percentage of a worker’s slots left free after flex admission, rounded up and clamped to 0–100 | `50` | `--llm-flex-reserve-percent` |
| `LLM_QUEUE_UPDATE_SECONDS` | `plugin_options.llm.queue_update_seconds` | interval in seconds between SSE status updates for queued streaming requests (0 disables updates) | `10` | `--llm-queue-update-seconds` |

## nfrx-asr

The worker optionally reads settings from a YAML config file. Defaults:

- macOS: `~/Library/Application Support/nfrx/asr.yaml`
- Windows: `%ProgramData%\\nfrx\\asr.yaml`
- Linux: `/etc/nfrx/asr.yaml`

| Variable | Config key | Purpose | Default | CLI flag |
|----------|------------|---------|---------|----------|
| `CONFIG_FILE` | — | worker config file path | OS-specific | `--config` |
| `SERVER_URL` | `server_url` | server WebSocket URL for registration | `ws://localhost:8080/api/asr/connect` | `--server-url` |
| `CLIENT_KEY` | `client_key` | shared secret for authenticating with the server | unset | `--client-key` |
| `ASR_BASE_URL` | `asr_base_url` | base URL of the ASR service | `http://127.0.0.1:5002/v1` | `--asr-base-url` |
| `ASR_API_KEY` | `asr_api_key` | API key for the ASR service | unset | `--asr-api-key` |
| `MAX_CONCURRENCY` | `max_concurrency` | maximum number of jobs processed concurrently | `2` | `--max-concurrency` |
| `CLIENT_ID` | — | client identifier | unset | `--client-id` |
| `CLIENT_NAME` | — | worker display name | hostname (or random) | `--client-name` |
| `STATUS_ADDR` | `status_addr` | local status HTTP listen address | unset (disabled) | `--status-addr` |
| `METRICS_PORT` | `metrics_addr` | Prometheus metrics listen address or port | unset (disabled) | `--metrics-port` |
| `DRAIN_TIMEOUT` | — | time to wait for in-flight jobs on shutdown | `1m` | `--drain-timeout` |
| `REQUEST_TIMEOUT` | — | seconds without backend feedback before failing a job | `300` | `--request-timeout` |
| `RECONNECT` | — | reconnect to server on failure | `false` | `--reconnect`, `-r` |

## nfrx-mcp

`nfrx-mcp` reads additional settings from a YAML file when `CONFIG_FILE` is set. Defaults:

- macOS: `~/Library/Application Support/nfrx/mcp.yaml`
- Windows: `%ProgramData%\\nfrx\\mcp.yaml`
- Linux: `/etc/nfrx/mcp.yaml`

| Variable | Config key | Purpose | Default | CLI flag |
|----------|------------|---------|---------|----------|
| `RECONNECT` | — | reconnect to server on failure | `false` | `--reconnect`, `-r` |
| `SERVER_URL` | — | broker WebSocket URL | `ws://localhost:8080/api/mcp/connect` | — |
| `CLIENT_ID` | — | client identifier (assigned when empty) | unset | `--client-id` |
| `CLIENT_NAME` | — | client display name | hostname (or random) | `--client-name` |
| `MCP_STDIO_COMMAND` | — | Absolute MCP subprocess command. When set, the relay uses stdio. | — | — |
| `PROVIDER_URL` | — | MCP provider URL | `http://127.0.0.1:7777/` | — |
| `AUTH_TOKEN` | — | authorization token for broker requests | unset | — |
| `MCP_HTTP_ALLOW_STREAMING` | — | include `text/event-stream` in `Accept` header when calling providers (auto-fallback to JSON on 406) | `true` | `--mcp-http-allow-streaming` |
| `CLIENT_KEY` | — | shared secret for authenticating with the server | unset | `--client-key` |
| `CONFIG_FILE` | — | path to YAML config file | OS-specific | `--config` |
| `METRICS_PORT` | `metrics_addr` | Prometheus metrics listen address or port | unset (disabled) | `--metrics-port` |
| `REQUEST_TIMEOUT` | — | seconds to wait for MCP provider responses | `300` | `--request-timeout` |
| `MCP_TRANSPORT_ORDER` | `order` | comma separated transport order | `stdio,http,oauth` | `--mcp-transport-order` |
| `MCP_INIT_TIMEOUT` | `initTimeout` | timeout for transport startup | `5s` | `--mcp-init-timeout` |
| `MCP_PROTOCOL_VERSION` | `protocolVersion` | preferred MCP protocol version | negotiated automatically | `--mcp-protocol-version` |
| `MCP_MAX_INFLIGHT` | `maxInFlight` | maximum concurrent MCP RPCs | `0` (unlimited) | `--mcp-max-inflight` |
| `MCP_STDIO_COMMAND` | `stdio.command` | command for stdio transport | unset | `--mcp-stdio-command` |
| `MCP_STDIO_ARGS` | `stdio.args` | stdio command arguments | unset | `--mcp-stdio-args` |
| `MCP_STDIO_ENV` | `stdio.env` | stdio environment variables | unset | `--mcp-stdio-env` |
| `MCP_STDIO_WORKDIR` | `stdio.workDir` | stdio working directory | unset | `--mcp-stdio-workdir` |
| `MCP_STDIO_ALLOW_RELATIVE` | `stdio.allowRelative` | allow relative stdio command path | `false` | `--mcp-stdio-allow-relative` |
| `MCP_HTTP_URL` | `http.url` | HTTP MCP server base URL | unset | `--mcp-http-url` |
| `MCP_HTTP_TIMEOUT` | `http.timeout` | HTTP client timeout | `30s` | `--mcp-http-timeout` |
| `MCP_HTTP_ENABLE_PUSH` | `http.enablePush` | enable server-push SSE channel | `false` | `--mcp-http-enable-push` |
| `MCP_HTTP_INSECURE_SKIP_VERIFY` | `http.insecureSkipVerify` | skip TLS certificate verification | `false` | `--mcp-http-insecure-skip-verify` |
| `MCP_OAUTH_ENABLED` | `oauth.enabled` | enable OAuth for HTTP transport | `false` | `--mcp-oauth-enabled` |
| `MCP_OAUTH_TOKEN_URL` | `oauth.tokenURL` | OAuth token endpoint | unset | `--mcp-oauth-token-url` |
| `MCP_OAUTH_CLIENT_ID` | `oauth.clientID` | OAuth client ID | unset | `--mcp-oauth-client-id` |
| `MCP_OAUTH_CLIENT_SECRET` | `oauth.clientSecret` | OAuth client secret | unset | `--mcp-oauth-client-secret` |
| `MCP_OAUTH_SCOPES` | `oauth.scopes` | OAuth scopes | unset | `--mcp-oauth-scopes` |
| `MCP_OAUTH_TOKEN_FILE` | `oauth.tokenFile` | path to OAuth token cache file | unset | `--mcp-oauth-token-file` |
| `MCP_ENABLE_LEGACY_SSE` | `enableLegacySSE` | enable legacy SSE transport | `false` | `--mcp-enable-legacy-sse` |

### Consistency notes

`SERVER_URL`, `CLIENT_KEY`, and `RECONNECT` remain shared between tools, providing predictable behavior.

### MCP stdio upstream

Set `--mcp-stdio-command /absolute/path/to/launcher` or `MCP_STDIO_COMMAND` to select a local MCP subprocess. The command is configured by the relay operator. With a YAML config, use `stdio.command` and optionally `stdio.args`, `stdio.workDir`, or `stdio.env`. The latter accepts environment names to copy or explicit `NAME=value` entries. The child gets a small baseline environment plus the configured entries.

The relay initializes the child once and reuses it for successive RPCs. If the child fails during a request, the relay returns a provider error and starts a fresh child on a later request. HTTP remains the default. Set a relay auth token when exposing the MCP endpoint to callers who must authenticate.
