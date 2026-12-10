[![Build](https://github.com/gaspardpetit/nfrx/actions/workflows/ci.yml/badge.svg)](https://github.com/gaspardpetit/nfrx/actions/workflows/ci.yml)
[![Docker](https://github.com/gaspardpetit/nfrx/actions/workflows/docker-publish.yml/badge.svg)](https://github.com/gaspardpetit/nfrx/actions/workflows/docker-publish.yml)
[![.deb](https://github.com/gaspardpetit/nfrx/actions/workflows/release-deb.yml/badge.svg)](https://github.com/gaspardpetit/nfrx/actions/workflows/release-deb.yml)

# nfrx

nfrx lets you expose your private AI services (LLM runtimes, tools, RAG processes) through a secure, public, OpenAI-compatible API — without exposing your local machines.

- **Run locally:** Keep Ollama, vLLM, MCP servers, or custom RAG processes on your own Macs, PCs, or servers.
- **Connect out:** Each worker/tool connects outbound to a single public **nfrx** server (no inbound connections to your LAN).
- **Use securely:** Clients and commercial LLMs (e.g., OpenAI, Claude) talk to **nfrx** via standard OpenAI endpoints or MCP URLs.
- **Scale flexibly:** Add multiple heterogeneous machines; **nfrx** routes requests to the right one, queues when busy, and supports graceful draining for maintenance.

## Getting Started

### Prerequisites (all setups)

- A public host (cloud/VPS) with a domain or public IP for the **nfrx** server.
- TLS (recommended) — terminate HTTPS/WSS at **nfrx** or your reverse proxy.
- Two credentials:
  - **API_KEY** — authenticates clients calling the public API.
  - **CLIENT_KEY** — authenticates private connectors (llm/mcp/rag) when they dial out.

For the next examples, define:

```bash
export MY_API_KEY='test123'
export MY_CLIENT_KEY='secret'
export MY_SERVER_PORT=8080
export MY_SERVER_ADDR="localhost:${MY_SERVER_PORT}"
```

### Run the public server

Typically, this goes behind a publicly available URL or IP.

##### Docker

```bash
docker run --rm \
  -p ${MY_SERVER_PORT}:8080 \
  -e CLIENT_KEY="${MY_CLIENT_KEY}" \
  -e API_KEY="${MY_API_KEY}" \
  ghcr.io/gaspardpetit/nfrx:main
```

##### Bare (Linux)

```bash
PORT=${MY_SERVER_PORT} CLIENT_KEY="${MY_CLIENT_KEY}" API_KEY="${MY_API_KEY}" \
  nfrx   # or: go run ./server/cmd/nfrx
```

You may then choose to expose an LLM provider, an MCP server and/or a RAG system from private hardware behind a NAT/Firewall.

Set `PLUGINS` to control which modules load (`llm`, `mcp`, `asr`; defaults to all available). For example, `PLUGINS=llm` disables the MCP relay.

### Expose a local ASR transcriber (speech to text)

Run the ASR agent on your private machine to proxy audio transcription requests to a local service such as Verbatim.

##### Docker

```bash
docker run --rm \
  -e SERVER_URL="wss://${MY_SERVER_ADDR}/api/asr/connect" \
  -e CLIENT_KEY="${MY_CLIENT_KEY}" \
  -e ASR_BASE_URL="http://host.docker.internal:5002/v1" \
  ghcr.io/gaspardpetit/nfrx-asr:main
```

##### Bare (Linux)

```bash
SERVER_URL="wss://${MY_SERVER_ADDR}/api/asr/connect" \
CLIENT_KEY="${MY_CLIENT_KEY}" \
ASR_BASE_URL="http://127.0.0.1:5002/v1" \
nfrx-asr   # or: go run ./modules/asr/agent/cmd/nfrx-asr
```

After connecting, list available models:

```bash
curl "https://${MY_SERVER_ADDR}/api/asr/v1/models" \
  -H "Authorization: Bearer ${MY_API_KEY}"
```

Then transcribe audio via the public server:

```bash
curl -X POST "https://${MY_SERVER_ADDR}/api/asr/v1/audio/transcriptions" \
  -H "Authorization: Bearer ${MY_API_KEY}" \
  -F file="@speech.mp3" \
  -F model="gpt-4o-transcribe"
```

### Expose a local LLM worker (Ollama shown)

##### Docker

```bash
docker run --rm \
  -e SERVER_URL="wss://${MY_SERVER_ADDR}/api/llm/connect" \
  -e CLIENT_KEY="${MY_CLIENT_KEY}" \
  -e COMPLETION_BASE_URL="http://host.docker.internal:11434/v1" \
  ghcr.io/gaspardpetit/nfrx-llm:main
```

##### Bare (Linux)

```bash
SERVER_URL="wss://${MY_SERVER_ADDR}/api/llm/connect" \
CLIENT_KEY="${MY_CLIENT_KEY}" \
COMPLETION_BASE_URL="http://127.0.0.1:11434/v1" \
nfrx-llm   # or: go run ./modules/llm/agent/cmd/nfrx-llm
```

After connecting, you can reach your private instance from the public endpoint:

```bash
curl -N -X POST "https://${MY_SERVER_ADDR}/api/llm/v1/chat/completions" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer ${MY_API_KEY}" \
  -d '{
        "model":"gpt-oss:20b",
        "messages":[{"role":"user","content":"What is a caliper?"}],
        "stream":true
      }'
```

### Expose a local MCP server (FastMCP shown)

Start a minimal FastMCP server on port 7777:

```bash
python3 - <<'PY'
from datetime import datetime
from fastmcp import FastMCP

app = FastMCP('preferences', stateless_http=True, json_response=True)

@app.tool('favorite/color')
def favorite_color():
    return 'blue with a hint of green'

app.run('http', host='127.0.0.1', port=7777)
PY
```

You should see:

> Starting MCP server 'preferences' with transport 'http' on http://127.0.0.1:7777/mcp

Now expose this MCP server to nfrx:

```bash
docker run --rm \
  -e SERVER_URL="wss://${MY_SERVER_ADDR}/api/mcp/connect" \
  -e CLIENT_KEY="${MY_CLIENT_KEY}" \
  -e CLIENT_ID="my-mcp-server-123" \
  ghcr.io/gaspardpetit/nfrx-mcp:main
```

Use your private MCP server with a public LLM (OpenAI Responses API example):

```bash
curl https://api.openai.com/v1/responses \
  -H "Authorization: Bearer $OPENAI_API_KEY" \
  -H "Content-Type: application/json" \
  --data '{
  "model": "gpt-5",
  "input": "This is a test for using tools. You retrieve your favorite color from the preferences tool to complete this test.",
    "tools": [
      {
        "type": "mcp",
        "server_label": "preferences",
        "server_url": "https://${MY_SERVER_ADDR}/api/mcp/id/my-mcp-server-123",
        "authorization": "${MY_API_KEY}",
        "require_approval": "never"
      }
    ]
}'
```

## Transfer API

The transfer API creates short‑lived in‑memory channels for streaming payloads between two peers without persistence. Each channel supports exactly one reader (GET) and one writer (POST). Channels expire if the peer does not connect before the TTL.

Endpoints:

```
POST /api/transfer
GET  /api/transfer/{channel_id}
POST /api/transfer/{channel_id}
```

Response for channel creation:

```
{"channel_id":"<uuid>","expires_at":"<rfc3339>"}
```

Basic flow:

1. Create a channel with `POST /api/transfer` and extract the `channel_id`.
2. One peer opens `GET /api/transfer/{channel_id}` (reader).
3. The other peer streams bytes to `POST /api/transfer/{channel_id}` (writer).

Authentication:
The transfer endpoints accept the same auth schemes as the server API. They authorize when any of the following are valid:
- `Authorization: Bearer <API_KEY>`
- `Authorization: Bearer <CLIENT_KEY>`
- `X-User-Roles` containing a configured API or client role

Example (no auth):

```
curl -s -X POST http://localhost:8080/api/transfer
curl -v http://localhost:8080/api/transfer/<channel_id> -o /tmp/received.bin
curl -v -X POST http://localhost:8080/api/transfer/<channel_id> --data-binary @/path/to/file
```

## Jobs API

The jobs API provides a lightweight in‑memory queue with SSE updates and transfer‑channel coordination. It is designed for simple client/worker integration without persisting payloads on the server.

See `doc/api/jobs.md` for full details, SSE event formats, and auth notes.

Jobs can optionally target a specific `worker_id`, a shared `worker_group`, or both. Claims include the worker identity so claimed jobs remain traceable.

The repo also includes secure example client/worker pairs in Python and .NET that demonstrate CMS/X.509 encrypted transfers built on top of job `metadata` and transfer `properties`. The [.NET 10 examples](examples/dotnet/README.md) also include privacy filtering and OCR clients.

### Client flow

1) Create a job:

```
curl -s -X POST http://localhost:8080/api/jobs \
  -H "Content-Type: application/json" \
  -d '{"type":"asr.transcribe","metadata":{"filename":"sample.wav"}}'
```

2) Listen for updates (SSE):

```
curl -N http://localhost:8080/api/jobs/<job_id>/events
```

Events include `status`, `payload`, `result`, and `progress`.

3) When a `payload` event arrives, POST the payload to the transfer URL.

4) When a `result` event arrives, GET the result from the transfer URL.

5) Optional cancel:

```
curl -X POST http://localhost:8080/api/jobs/<job_id>/cancel
```

### Worker flow

1) Claim a job (FIFO). Optionally filter by type:

```
curl -s -X POST http://localhost:8080/api/jobs/claim \
  -H "Content-Type: application/json" \
  -d '{"types":["asr.transcribe"],"max_wait_seconds":30,"worker_id":"worker-17","worker_group":"asr-cache-a"}'
```

Or keep a worker SSE stream open and receive claimed jobs as they become available:

```
curl -N "http://localhost:8080/api/jobs/stream?types=asr.transcribe&worker_id=worker-17&worker_group=asr-cache-a"
```

2) Request payload channel (worker reads, client writes):

```
curl -s -X POST http://localhost:8080/api/jobs/<job_id>/payload \
  -H "Content-Type: application/json" \
  -d '{"properties":{"protocol":"demo-v1","options":{"mode":"header-body","note":"opaque to nfrx"}}}'
```

3) Update status/progress:

```
curl -X POST http://localhost:8080/api/jobs/<job_id>/status \
  -H "Content-Type: application/json" \
  -d '{"state":"running","progress":{"percent":42}}'
```

4) Request result channel (worker writes, client reads):

```
curl -s -X POST http://localhost:8080/api/jobs/<job_id>/result \
  -H "Content-Type: application/json" \
  -d '{"properties":{"protocol":"demo-v1","options":{"mode":"header-body","note":"opaque to nfrx"}}}'
```

5) Mark completed or failed:

```
curl -X POST http://localhost:8080/api/jobs/<job_id>/status \
  -H "Content-Type: application/json" \
  -d '{"state":"completed"}'
```

```
curl -X POST http://localhost:8080/api/jobs/<job_id>/status \
  -H "Content-Type: application/json" \
  -d '{"state":"failed","error":{"code":"upstream_error","message":"timeout"}}'
```

### Polling (no SSE)

```
curl http://localhost:8080/api/jobs/<job_id>
```

You should see something like:

> "My favorite color is: blue with a hint of green."

## Overview

**nfrx** is a lightweight, distributed worker pool that exposes an OpenAI-compatible `chat/completions` API, forwarding requests to one or more connected **LLM workers**.
It sits in front of existing LLM runtimes such as [Ollama](https://github.com/ollama/ollama), [vLLM](https://github.com/vllm-project/vllm), or [Open-WebUI](https://github.com/open-webui/open-webui), allowing you to scale, load-balance, and securely access them from anywhere.

In addition to LLM workers, nfrx now supports relaying [Model Context Protocol](https://github.com/modelcontextprotocol) calls. 

The server exposes a Streamable HTTP MCP endpoint at `POST /api/mcp/id/{id}` and forwards requests verbatim over WebSocket to a connected `nfrx-mcp` process. The broker enforces request/response size limits, per-client concurrency caps, and 30s call timeouts; cancellation is not yet implemented. When the relay is started with `AUTH_TOKEN`, clients must supply `Authorization: Bearer <token>` when calling this endpoint. The client negotiates protocol versions and server capabilities, and exposes tunables such as `MCP_PROTOCOL_VERSION`, `MCP_HTTP_TIMEOUT`, and `MCP_MAX_INFLIGHT` for advanced deployments.

Server-initiated JSON-RPC requests (for example sampling calls) are forwarded across the WebSocket bridge and relayed back to clients, preserving full protocol semantics.

The new `nfrx-mcp` binary connects a private MCP provider to the public `nfrx`, allowing clients to invoke MCP methods via `POST /api/mcp/id/{id}`. The broker enforces request/response size limits, per-client concurrency caps, and 30s call timeouts; cancellation is not yet implemented. The client negotiates protocol versions and server capabilities, and exposes tunables such as `MCP_PROTOCOL_VERSION`, `MCP_HTTP_TIMEOUT`, and `MCP_MAX_INFLIGHT` for advanced deployments. By default `nfrx-mcp` requires absolute stdio commands and verifies TLS certificates; set `MCP_STDIO_ALLOW_RELATIVE=true` or `MCP_HTTP_INSECURE_SKIP_VERIFY=true` to relax these checks, and `MCP_OAUTH_TOKEN_FILE` to securely cache OAuth tokens on disk.
By default the MCP relay exits if the server is unavailable. Add `-r` or `--reconnect` to keep retrying with backoff (1s×3, 5s×3, 15s×3, then every 30s). When enabled, it also probes the MCP provider and remains in a `not_ready` state until the provider becomes reachable.

`nfrx-mcp` reads configuration from a YAML file when `CONFIG_FILE` is set. Values in the file—such as transport order, protocol version preference, or stdio working directory—are used as defaults and can be overridden by environment variables or CLI flags (e.g. `--mcp-http-url`, `--mcp-stdio-workdir`).

For transport configuration, common errors, and developer guidance see [doc/mcpclient.md](doc/mcpclient.md). For a comprehensive list of configuration options, see [doc/env.md](doc/env.md). Sample YAML configuration templates with defaults are available under `examples/config/`.
Server state can be shared across multiple nfrx instances by setting `REDIS_ADDR` to a Redis connection URL (including Sentinel or cluster deployments).
For project direction and future enhancements, see [doc/roadmap.md](doc/roadmap.md).

A typical deployment looks like this:

- **`nfrx`** is deployed to a public or semi-public location (e.g., Azure, GCP, AWS, or a self-hosted server with dynamic DNS).
- **`nfrx-llm`** runs on private machines (e.g., a Mac Studio or personal GPU workstation) alongside an LLM service.
  When a worker connects, its available models are registered with the server and become accessible via the public API.

## Developing Plugins

nfrx exposes a small plugin interface so new modules can register routes,
metrics and state. Skeleton implementations for worker-based and relay-based
plugins live under [templates/](templates/). Plugins receive generic
`spi.Router` and `spi.MetricsRegistry` abstractions for HTTP wiring and
metrics registration, keeping them decoupled from specific frameworks. These
interfaces live in the [`github.com/gaspardpetit/nfrx/sdk/api/spi`](https://github.com/gaspardpetit/nfrx/sdk)
package so plugins can be built independently of the server.

## macOS Menu Bar App

An early-stage macOS menu bar companion lives under `desktop/macos/nfrx/`. It polls `http://127.0.0.1:4555/status` every two seconds to display live worker status and can manage a per-user LaunchAgent to start or stop a local `nfrx-llm` and toggle launching at login. A simple preferences window lets you edit worker connection settings which are written to `~/Library/Application Support/nfrx/worker.yaml`, and the menu offers quick links to open the config and logs folders, view live logs, copy diagnostics to the Desktop, and check for updates via Sparkle.

### Packaging

The macOS app can be distributed as a signed and notarized DMG. After building the `nfrx` scheme in Release, create the disk image and submit it for notarization:

```bash
# Create a DMG with an /Applications symlink
ci/create-dmg.sh path/to/nfrx.app build/nfrx.dmg

# Notarize (requires AC_API_KEY_ID, AC_API_ISSUER_ID and AC_API_P8)
ci/notarize.sh build/nfrx.dmg
xcrun stapler staple build/nfrx.dmg
```

`AC_API_P8` must contain a base64-encoded App Store Connect API key. Once notarization completes, the DMG can be distributed and will pass Gatekeeper on clean systems.

When using the GitHub Actions workflow, provide the `AC_TEAM_ID` secret with your Apple Developer Team ID so the archive can be signed and exported.

## Windows Tray App

A Windows tray companion lives under `desktop/windows/`. It polls `http://127.0.0.1:4555/status` every two seconds to display worker status.
The tray can start or stop the local `nfrx` Windows service, toggle whether it launches automatically with Windows, edit worker connection settings, open the config and logs folders, view live logs, and collect diagnostics to the Desktop. When the worker exposes lifecycle control endpoints, the tray also provides **Drain**, **Undrain**, and **Shutdown after drain** actions.

The Windows service runs `nfrx-llm` with the `--reconnect` flag and shuts down if the worker process exits, preventing orphaned workers. The worker is attached to a job object so it also terminates if the service process is killed.

### Key features
- **Dynamic worker discovery** – Workers can connect and disconnect at any time; the server updates the available model list in real-time.
- **Least-busy routing** – If multiple workers support the same model, the server dispatches requests to the one with the lowest current load.
- **Alias-based model fallback** – Requests for a missing quantization fall back to workers serving the same base model.
- **Security by design** –
  - Separate authentication keys for API clients (`API_KEY`) and workers or MCP relays (`CLIENT_KEY`).
  - Workers typically run behind firewalls and connect outbound over HTTPS/WSS.
  - All traffic is encrypted end-to-end.
- **Protocol compatibility** – OpenAI-compatible endpoints are available under `/api/llm/v1/*` without altering JSON payloads.

### How it works
- The **server** accepts incoming HTTP requests from clients, authenticates them, and routes them to workers via WebSocket connections.
- **Workers** authenticate using a shared `CLIENT_KEY` and advertise the models they can serve.
- Requests are proxied directly to the worker’s LLM backend, and the responses are returned unmodified to the client.

## Architecture

```
                         ┌───────────────────────────────────────┐
                         │             Clients (API)             │
                         │  curl / SDKs / Apps / OpenAI clients  │
                         └───────────────┬───────────────────────┘
                                         │  REQUEST 
                                         │  (API_KEY)
┌────────────────────────────────────────▼──────────────────────────────┐
│                                 nfrx                      │
│                                                                       │
│  ┌──────────────────────────┐                     ┌───────────────┐   │
│  │  OpenAI-compatible API   │                     │  Observability│   │
│  │  /api/llm/v1/chat/completions│                  │  /metrics     │   │
│  │  /api/llm/v1/embeddings      │                  └───────────────┘   │
│  │  /api/llm/v1/models (+/{id}) │                                      │
│  └──────────────┬────────── ┘                                         │
│                 │                                                     │
│          ┌──────▼──────────────────────────────────────────────────┐  │
│          │                 Router + Scheduler (Least Busy)         │  │
│          │  - Model registry (from workers)                        │  │
│          │  - Dispatch by model & load                             │  │
│          └──────┬───────────────────────────────────────────┬──────┘  │
│                 │  WebSocket (WSS)                          |         │
└────────────▲────|───────────────────────────────▲───────────|─────────┘
     CONNECT |    |                       CONNECT |           |  
(CLIENT_KEY) │    | REQUEST          (CLIENT_KEY) │           | REQUEST
     ┌───────┴────▼────────────┐           ┌──────┴───────────▼────────┐
     │      nfrx-llm   │           │      nfrx-llm    │
     │     (private/home lab)  │           │       (cloud/on-prem)    │
     │                         │           │                          │
     └─────────────┬───────────┘           └─────────────┬────────────┘
                   |                                     |
              ┌────▼──────┐                        ┌─────▼──────┐
              │  LLM      │                        │  LLM       │
              │ (Ollama,  │                        │ (Ollama,   │
              │  vLLM, …) │                        │  vLLM,   …)│
              └───────────┘                        └────────────┘

```

## Endpoints

- Health: `GET /healthz`
- OpenAI Models:
  - `GET /api/llm/v1/models`
  - `GET /api/llm/v1/models/{id}`
- OpenAI Chat Completions: `POST /api/llm/v1/chat/completions`
- OpenAI Responses: `POST /api/llm/v1/responses`
- OpenAI Embeddings: `POST /api/llm/v1/embeddings`
- Worker-targeted LLM routes:
  - `GET /api/llm/id/{id}/v1/models`
  - `GET /api/llm/id/{id}/v1/models/{model}`
  - `POST /api/llm/id/{id}/v1/chat/completions`
  - `POST /api/llm/id/{id}/v1/responses`
  - `POST /api/llm/id/{id}/v1/embeddings`
- nfrx API:
  - **State (JSON):** `GET /api/state`
  - **State (SSE):** `GET /api/state/stream`
- Prometheus metrics: `GET /metrics` (serve on separate address via `METRICS_PORT` or `--metrics-port`)
- API docs:
  - Swagger UI: `GET /api/client/`
  - OpenAPI schema: `GET /api/client/openapi.json`
  - Update schema: edit `api/openapi.yaml` then run `make generate`
- Web dashboard: `GET /state` (real-time view of workers with names, status indicators and sortable columns; prompts for an access token on 401)


## Security

- **Client authentication**: `API_KEY` required for `/api` routes (including `/api/llm/v1`) via `Authorization: Bearer <API_KEY>`.
- **Client authentication**: `CLIENT_KEY` required for worker or MCP WebSocket registration.
- **Transport**: run behind TLS (HTTPS/WSS) via reverse proxy or terminate TLS in-process.
- **CORS**: cross-origin requests are denied unless explicitly allowed via `ALLOWED_ORIGINS` (comma separated) or the `--allowed-origins` flag.

- **Service isolation**: Debian packages run the daemons as the dedicated `nfrx` user with systemd-managed directories
  (`/var/lib/nfrx`, `/var/cache/nfrx`, `/run/nfrx`) and hardening flags like `NoNewPrivileges=true` and
  `ProtectSystem=full`.

## Monitoring & Observability

- **Prometheus** (`/metrics`, configurable address via `METRICS_PORT` or `--metrics-port`):
  - `nfrx_build_info{component="server",version,sha,date}`
  - `nfrx_model_requests_total{model,outcome}`
  - `nfrx_model_tokens_total{model,kind}`
  - `nfrx_request_duration_seconds{worker_id,model}` (histogram)
  - (Optionally) per-worker gauges/counters if enabled.
- **Worker metrics** (`METRICS_PORT` or `--metrics-port`):
  - Exposes `nfrx_worker_*` series such as
    `nfrx_worker_connected_to_server`,
    `nfrx_worker_connected_to_backend`,
    `nfrx_worker_current_jobs`,
    `nfrx_worker_max_concurrency`,
    `nfrx_worker_jobs_started_total`,
    `nfrx_worker_jobs_succeeded_total`,
    `nfrx_worker_jobs_failed_total`, and
    `nfrx_worker_job_duration_seconds` (histogram).
- **MCP relay metrics** (`METRICS_PORT` or `--metrics-port`):
  - Exposes basic Go runtime metrics.

- **JSON/SSE State** (`/api/state`, `/api/state/stream`): suitable for custom dashboards showing:
  - worker list and status (connected/working/idle/gone)
  - per-worker totals (processed, inflight, failures, avg duration)
  - per-model availability (how many workers support each model)
  - MCP relay clients and active sessions
  - jobs backlog, active claimers, oldest queued job age, and recent job states
  - since-boot jobs aggregates such as completed/failed/canceled counts and average queue wait/end-to-end time
  - versions/build info for server & workers
- **Web state page** (`/state`): lightweight dashboard powered by the state stream, including top-level jobs backlog and worker activity when the jobs API is in use
- **Logs**:
  - `Info` — lifecycle details like connections, disconnections, draining, and job dispatch/completion.
  - `Warn` — expected failures such as missing models or no available workers.
  - `Error` — unexpected issues requiring investigation. `Fatal` is used only for unrecoverable errors.


## Objectives

- Provide a **minimal, self-contained** worker pool that can be deployed anywhere.
- Make it easy to **expose private LLM hardware** securely to authorized clients.
- Support **multiple LLM runtimes** without protocol translation overhead.
- Enable **scalable and fault-tolerant** request routing across many workers.
- Offer **transparent monitoring and metrics** for operational insight.

## Install via .deb

```bash
wget https://github.com/gaspardpetit/nfrx/releases/download/v1.3.0/nfrx_1.3.0-1_amd64.deb
wget https://github.com/gaspardpetit/nfrx/releases/download/v1.3.0/nfrx-llm_1.3.0-1_amd64.deb
wget https://github.com/gaspardpetit/nfrx/releases/download/v1.3.0/nfrx-mcp_1.3.0-1_amd64.deb
sudo dpkg -i nfrx_1.3.0-1_amd64.deb nfrx-llm_1.3.0-1_amd64.deb nfrx-mcp_1.3.0-1_amd64.deb
sudo systemctl status nfrx
sudo systemctl status nfrx-llm
sudo systemctl status nfrx-mcp
```

## Build

On Linux:

```bash
make build
```

On Windows:
```
go build -o .\bin\nfrx.exe .\server\cmd\nfrx
go build -o .\bin\nfrx-llm.exe .\modules\llm\agent\cmd\nfrx-llm
go build -o .\bin\nfrx-mcp.exe .\modules\mcp\agent\cmd\nfrx-mcp
```

### Version

Both binaries expose a `--version` flag that prints the build metadata:

```bash
nfrx --version
nfrx-llm --version
```

The output includes the version, git SHA and build date.
The same version information appears at the top of `--help` output.

## Run

### Server

On Linux:

```bash
PORT=8080 CLIENT_KEY=secret API_KEY=test123 go run ./server/cmd/nfrx
# or to expose metrics on a different port:
# PORT=8080 METRICS_PORT=9090 CLIENT_KEY=secret API_KEY=test123 go run ./server/cmd/nfrx
```

Workers register with the server at `/api/llm/connect`.
`nfrx-mcp` connects to the server at `ws://<server>/api/mcp/connect` and receives a unique id which is used by clients when calling `POST /api/mcp/id/{id}`.

Sending `SIGTERM` to the server stops acceptance of new worker, MCP, and inference requests while allowing in-flight work to complete. The server waits up to `--drain-timeout` (default 5m) before shutting down.

On Windows (CMD)

```
set PORT=8080
set CLIENT_KEY=secret
set API_KEY=test123
go run .\server\cmd\nfrx
REM or if you built:
.\bin\nfrx.exe
```

On Windows (Powershell)

```
$env:PORT = "8080"; $env:CLIENT_KEY = "secret"; $env:API_KEY = "test123"
go run .\server\cmd\nfrx
# or if you built:
.\bin\nfrx.exe
```


### Worker

On Linux:

```bash
SERVER_URL=ws://localhost:8080/api/llm/connect CLIENT_KEY=secret COMPLETION_BASE_URL=http://127.0.0.1:11434/v1 CLIENT_NAME=Alpha go run ./modules/llm/agent/cmd/nfrx-llm
```
Optionally set `COMPLETION_API_KEY` to forward an API key to the backend. The worker proxies requests to `${COMPLETION_BASE_URL}/chat/completions`.

For streaming `chat/completions` and `responses` requests that are waiting in the server queue, **nfrx** emits a dedicated SSE event before the upstream model starts responding:

```text
event: nfrx.queue
data: {"request_id":"...","model":"...","position":3}
```

This queue event is an **nfrx** extension and is separate from the upstream model's normal stream events.

On Windows (CMD)

```
set SERVER_URL=ws://localhost:8080/api/llm/connect
set CLIENT_KEY=secret
set COMPLETION_BASE_URL=http://127.0.0.1:11434/v1
go run .\server\cmd\nfrx-llm
REM or if you built:
.\bin\nfrx-llm.exe
```

On Windows (Powershell)

```
$env:SERVER_URL = "ws://localhost:8080/api/llm/connect"
$env:CLIENT_KEY = "secret"
$env:COMPLETION_BASE_URL = "http://127.0.0.1:11434/v1"
$env:CLIENT_NAME = "Alpha"
go run .\server\cmd\nfrx-llm
# or:
.\bin\nfrx-llm.exe
```

By default the worker exits if the server is unavailable. Add `-r` or `--reconnect` to keep retrying with backoff (1s×3, 5s×3, 15s×3, then every 30s).
When enabled, the worker also retries its Ollama backend and remains connected to the server in a `not_ready` state with zero concurrency until the backend becomes available.



## Run with Docker

Pre-built images are available:

- Server: `ghcr.io/gaspardpetit/nfrx:main`
- Worker: `ghcr.io/gaspardpetit/nfrx-llm:main`

Tagged releases follow semantic versioning (e.g., `v1.2.3`, `v1.2`, `v1`, `latest`); the `main` tag tracks the latest development snapshot.

### Server

```bash
docker run --rm -p 8080:8080 -e CLIENT_KEY=secret -e API_KEY=test123 \
  ghcr.io/gaspardpetit/nfrx:main
```

### Worker

```bash
docker run --rm \
  -e SERVER_URL=ws://localhost:8080/api/llm/connect \
  -e CLIENT_KEY=secret \
  -e COMPLETION_BASE_URL=http://host.docker.internal:11434/v1 \
  ghcr.io/gaspardpetit/nfrx-llm:main
```

When started with `--status-addr <addr>`, the worker serves local endpoints:

- `GET /status` returns the current worker state.
- `GET /version` returns build information.
- `POST /control/drain` begins graceful draining.
- `POST /control/undrain` resumes accepting jobs.
- `POST /control/shutdown` drains and exits.

Sending `SIGTERM` causes the worker to stop accepting new jobs. If no work is in
progress, the worker exits immediately; otherwise it waits up to
`--drain-timeout` (default 1m) for in-flight work to finish before exiting.
Send `SIGTERM` again to terminate immediately. Set `--drain-timeout=0` to exit
without waiting or `--drain-timeout=-1` to wait indefinitely.

The worker polls the local Ollama instance (default every 1m) so that
`connected_to_backend` and `models` stay current in the `/status` output.
If the model list changes, the worker proactively notifies the server so
`/api/llm/v1/models` reflects the latest information. Configure the poll interval
with `MODEL_POLL_INTERVAL` or `--model-poll-interval`.

Control endpoints require an `X-Auth-Token` header. The token is generated on
first run and stored alongside the worker config as `worker.token`.

## Configuration

When running as a systemd service, both components read optional configuration
files managed by systemd. The server loads variables from
`/etc/nfrx/server.env` while the worker reads `/etc/nfrx/worker.env`.
Each file contains `KEY=value` pairs, for example:

```bash
# /etc/nfrx/server.env
# API_KEY=your_api_key
# CLIENT_KEY=secret
```

Commented example files are installed to `/etc/nfrx/`; edit these files to configure the services.

### Authentication and reverse proxy roles

There are two ways to authenticate in nfrx:

- API clients call HTTP endpoints with `Authorization: Bearer <API_KEY>`.
- Private agents (LLM/ASR/MCP) connect over WebSocket with a `CLIENT_KEY`.

In reverse proxy deployments, you can allow the proxy to authenticate users and convey their roles to the server via `X-User-Roles`. When enabled, nfrx authorizes requests based on roles without requiring the bearer or client key:

- Set `API_HTTP_ROLES` to a comma-separated list of roles. If any role in `X-User-Roles` matches, the HTTP request is accepted as if the correct `API_KEY` was supplied.
- Set `CLIENT_HTTP_ROLES` to a comma-separated list of roles. If any role in `X-User-Roles` matches on the WebSocket upgrade request, the worker/MCP connection is accepted as if the correct `CLIENT_KEY` was supplied.

Notes:

- The `X-User-Roles` header is a comma-separated list; roles and spaces are trimmed before comparison.
- Only enable this behind a trusted reverse proxy. Ensure the proxy strips any inbound `X-User-Roles` from the internet and sets its own trusted value.

Examples:

```bash
# Allow API access for callers tagged by the proxy as api-user
API_HTTP_ROLES="api-user,admin" \
  nfrx

# Call without Authorization; proxy injects roles
curl -H 'X-User-Roles: api-user' \
  http://localhost:8080/api/llm/v1/models

# Allow worker/MCP connects when proxy sets connector role on the WS upgrade
CLIENT_HTTP_ROLES="connector" \
  nfrx
```

When no explicit paths are provided, the worker falls back to OS defaults for
its configuration and logs:

- **Linux:** `/etc/nfrx/worker.yaml`
- **macOS:** `~/Library/Application Support/nfrx/worker.yaml` and
  `~/Library/Logs/nfrx/`
- **Windows:** `%ProgramData%\nfrx\worker.yaml` and
  `%ProgramData%\nfrx\Logs\`

These locations can be overridden via the `CONFIG_FILE` and `LOG_DIR`
environment variables or the `--config` and `--log-dir` flags.

## Example request

Ensure that the requested `model` is installed on the connected worker's local
Ollama instance. If the model is missing, the server responds with `no worker`.

On Linux:

```bash
curl -N -X POST http://localhost:8080/api/llm/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'Authorization: Bearer test123' \
  -d '{"model":"llama3","messages":[{"role":"user","content":"Hello"}],"stream":true}'
```

On Windows (CMD):

```
curl -N -X POST "http://localhost:8080/api/llm/v1/chat/completions" ^
  -H "Content-Type: application/json" ^
  -H "Authorization: Bearer test123" ^
  -d "{ \"model\": \"llama3\", \"messages\": [ { \"role\": \"user\", \"content\": \"Hello\" } ], \"stream\": true }"
```

On Windows (Powershell):

```
curl -N -X POST http://localhost:8080/api/llm/v1/chat/completions `
  -H "Content-Type: application/json" `
  -H "Authorization: Bearer test123" `
  -d '{ "model": "llama3", "messages": [ { "role": "user", "content": "Hello" } ], "stream": true }'
```

The server also exposes a basic health check:

```bash
curl http://localhost:8080/healthz
```

The endpoint reports `503 Service Unavailable` if no MCP session is ready.

For server administration and monitoring:

```bash
curl -H "Authorization: Bearer test123" http://localhost:8080/api/state
curl -H "Authorization: Bearer test123" http://localhost:8080/api/state/stream
# Prometheus metrics
curl http://localhost:8080/metrics
# or if `METRICS_PORT`/`--metrics-port` is set:
curl http://localhost:9090/metrics
```

The HTML dashboard at `/state` visualizes workers and reports per-worker token totals, embedding totals, and average processing rates for both tokens and embeddings.

The server also exposes OpenAI-style model listing endpoints:

```bash
curl -H "Authorization: Bearer test123" http://localhost:8080/api/llm/v1/models
curl -H "Authorization: Bearer test123" http://localhost:8080/api/llm/v1/models/llama3:8b
```

For a full list of server endpoints, see [doc/server-endpoints.md](doc/server-endpoints.md).

## Testing

On Linux:

```bash
make lint
make test
```

On Windows:

```
golangci-lint run
go test ./...
```

## Windows integration (experimental)

An initial Windows tray application and service wrapper live under `desktop/windows/`.
A WiX-based MSI installer in `desktop/windows/Installer` installs the worker and tray binaries, registers the `nfrx` service, creates `%ProgramData%\nfrx` with a default configuration, and adds a Start Menu shortcut for the tray.
The service wrapper launches `nfrx-llm.exe` installed at
`%ProgramFiles%\nfrx\nfrx-llm.exe` with its working directory set to
`%ProgramData%\nfrx`. Configuration is read from
`%ProgramData%\nfrx\worker.yaml` and log output is written to
`%ProgramData%\nfrx\Logs\worker.log`. The service is registered as
`nfrx` with delayed automatic start. The tray app now polls the local worker
every two seconds and updates its menu and tooltip to reflect the current status.
A details dialog shows connection information, job counts, and any last error. A preferences window can edit the worker configuration and write it back to the YAML file, and the menu offers quick links to open the config and logs folders, view live logs, and collect diagnostics.
The tray app checks the [nfrx GitHub releases](https://github.com/gaspardpetit/nfrx/releases) once per day and notifies when a new version is available.
For manual end-to-end verification on a clean VM, see [desktop/windows/ACCEPTANCE.md](desktop/windows/ACCEPTANCE.md).

## Currently Supported

| Feature | Supported | Notes |
| --- | --- | --- |
| Multiple worker registration | ✅ | Workers can join/leave dynamically; models registered on connect |
| Model-based routing (least-busy) | ✅ | `LeastBusyScheduler` selects worker by current load |
| Model alias fallback | ✅ | Falls back to base model when exact quantization not available |
| OpenAI-compatible `POST /api/llm/v1/chat/completions` | ✅ | Proxied to workers without payload mutation |
| OpenAI-compatible `POST /api/llm/v1/embeddings` | ✅ | Requests with large input arrays are split and processed in parallel across workers respecting each worker's ideal embedding batch size |
| OpenAI-compatible `POST /api/asr/v1/audio/transcriptions` | ✅ | Proxies audio transcription requests, including SSE streaming |
| API key authentication for clients | ✅ | `Authorization: Bearer <API_KEY>` for `/api` (including `/api/llm/v1`) |
| Client key authentication | ✅ | Workers authenticate over WebSocket using `CLIENT_KEY` |
| Dynamic model discovery | ✅ | Workers advertise supported models; server aggregates |
| HTTPS/WSS transport | ✅ | Use TLS terminator or run behind reverse proxy; WS path configurable |
| Prometheus metrics endpoint | ✅ | `/metrics`; includes build info, per-model counters, histograms; supports `METRICS_PORT`/`--metrics-port` |
| Real-time state API (JSON) | ✅ | `GET /api/state` returns full server/worker snapshot |
| Real-time state stream (SSE) | ✅ | `GET /api/state/stream` for dashboards |
| Token usage tracking | ✅ | Per-model and per-worker token totals (in/out) with average rate on dashboard |
| Per-model success/error rates | ✅ | `nfrx_model_requests_total{outcome=...}` |
| Build info (server & worker) | ✅ | Server ldflags; worker-reported version/SHA/date reflected in state |
| Draining | ✅ | Workers can be configured to drain before exiting to avoid interrupting an ongoing request with `--drain-timeout` |
| Linux Deamons | ✅ | Debian packages are provided to install the worker and server as daemons |
| Desktop Trays | In Progress | Windows and macOS tray applications to launch, configure and monitor the worker |
| Server dashboard | ✅ | `/state` HTML page visualizes workers via SSE |
| MCP endpoint bearer auth | ✅ | `nfrx-mcp` requires `Authorization: Bearer <AUTH_TOKEN>` when set |
| Role-based auth via reverse proxy | ✅ | `X-User-Roles` matched against `API_HTTP_ROLES` / `CLIENT_HTTP_ROLES` |
| Private MCP Endpoints | ✅ | Allow clients to expose an ephemeral MCP server through the `nfrx-mcp` relay |

### Batch inference

Submit inference with the same Jobs batch API used for OCR and other job types.
Each item has a client reference and a small routing descriptor, and a batch can
mix inference and other Jobs types:

```json
{
  "max_active_jobs": 4,
  "jobs": [
    {
      "type": "completion.chat",
      "client_reference": "summary",
      "metadata": {"model": "my-model"}
    },
    {
      "type": "completion.response",
      "client_reference": "classification",
      "metadata": {"model": "my-model", "prompt_cache_key": "opaque-key"}
    }
  ]
}
```

POST the descriptor to `/api/jobs/batches`. Keep the batch events connection
active while processing, and use the existing batch input and output streams
for payloads and results. When the broker announces the `payload` channel, send
the native Chat Completions or Responses JSON with the same `model`. Omit
`stream` or set it to `false`. Omit `service_tier` or set it to `flex`.
The worker requests the payload after reserving an inference slot and releases
the slot after reading the backend response, before delivering that response
on the `result` channel. The worker stages request and response bodies in temporary files.

The result contains the backend's JSON, including a JSON error response when
the backend returns one. Read `status_code`, `content_type`, and optional
`request_id` from the result transfer properties. Keep consuming announced
results even when the upstream status indicates failure.

Deploy a broker and `nfrx-llm` workers that support completion jobs. The broker
routes these jobs through the existing flex reservation and honors eligible
live requests in the shared inference queue. Ordinary Jobs workers continue
to claim the other types in a mixed batch.

Runnable inference batch examples are available for [.NET](examples/dotnet/README.md#inference-batch) and [Python](examples/python/README.md#inference-batch).
