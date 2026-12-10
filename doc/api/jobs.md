# Jobs API

This document describes the Jobs API for submitting work, claiming it from workers, and transferring payloads/results using transfer channels. The API is intentionally small and language-agnostic so you can implement clients and workers in any stack.

## Overview

- **Client** creates a job and listens for updates (SSE or polling).
- **Worker** claims jobs, requests payload/result transfer channels, and posts status updates.
- **Payloads/results** are streamed via `/api/transfer/{channel_id}` (no server persistence).
- Jobs are stored **in memory** (not durable).

## Authentication

Jobs endpoints are split into **client** and **worker** operations:

Client operations (`/api/jobs`, `/api/jobs/{id}`, `/events`, `/cancel`) authorize with:
- `Authorization: Bearer <API_KEY>`
- `X-User-Roles` containing any configured API role

Worker operations (`/api/jobs/claim`, `/payload`, `/result`, `/status`) authorize with:
- `Authorization: Bearer <CLIENT_KEY>`
- `X-User-Roles` containing any configured client role

If no auth is configured, the endpoints are open.

## Job lifecycle (typical)

1) Client creates a job → status `queued`.
2) Worker claims the job → status `claimed`.
3) Worker requests payload channel → status `awaiting_payload`.
4) Client POSTs payload to transfer channel.
5) Worker processes job → status `running` (optional progress).
6) Worker requests result channel → status `awaiting_result`.
7) Worker POSTs result to transfer channel; client GETs it.
8) Worker marks job `completed` (or `failed`).

## Endpoints

### Create job (client)

`POST /api/jobs`

Request body:

```json
{
  "type": "asr.transcribe",
  "metadata": {"filename": "sample.wav"},
  "worker_group": "asr-cache-a"
}
```

Response:

```json
{
  "job_id": "<uuid>",
  "status": "queued"
}
```

curl:

```bash
curl -s -X POST http://localhost:8080/api/jobs \
  -H "Content-Type: application/json" \
  -d '{"type":"asr.transcribe","metadata":{"filename":"sample.wav"}}'
```

Authorization (client):

```
Authorization: Bearer <API_KEY>
```

or

```
X-User-Roles: <api_role>
```

---

### Poll job status (client)

`GET /api/jobs/{job_id}`

Response (example):

```json
{
  "id": "<uuid>",
  "type": "asr.transcribe",
  "status": "awaiting_payload",
  "metadata": {"filename": "sample.wav"},
  "worker_group": "asr-cache-a",
  "claimed_worker_id": "worker-17",
  "claimed_worker_group": "asr-cache-a",
  "payloads": {
    "payload": {
      "key": "payload",
      "channel_id": "<uuid>",
      "method": "POST",
      "url": "/api/transfer/<uuid>",
      "expires_at": "2026-01-31T01:00:00Z"
    }
  },
  "queue_position": 1,
  "created_at": "2026-01-31T01:00:00Z",
  "updated_at": "2026-01-31T01:00:10Z"
}
```

curl:

```bash
curl http://localhost:8080/api/jobs/<job_id>
```

Authorization (client):

```
Authorization: Bearer <API_KEY>
```

or

```
X-User-Roles: <api_role>
```

---

### Stream job events (client SSE)

`GET /api/jobs/{job_id}/events`

SSE event types:

- `status` — full job snapshot (JobView), including `progress` and `error` when present
- `payload` — transfer info for **client to write** payload (POST); includes optional `key`
- `result` — transfer info for **client to read** result (GET); includes optional `key`

SSE format notes:

- Each event is separated by a blank line.
- `event: <type>` is optional; when present it labels the event type.
- `data: <json>` contains a single JSON object.
- The stream is plain UTF-8 text; there is no binary payload in SSE.

Example SSE stream:

```
event: status
data: {"id":"...","status":"queued",...}


event: payload
data: {"key":"payload","channel_id":"...","method":"POST","url":"/api/transfer/...","expires_at":"...","properties":{"protocol":"demo-v1"}}


event: result
data: {"key":"result","channel_id":"...","method":"GET","url":"/api/transfer/...","expires_at":"...","properties":{"protocol":"demo-v1"}}


event: status
data: {"id":"...","status":"completed",...}
```

curl:

```bash
curl -N http://localhost:8080/api/jobs/<job_id>/events
```

Authorization (client):

```
Authorization: Bearer <API_KEY>
```

or

```
X-User-Roles: <api_role>
```

---

### Cancel job (client)

`POST /api/jobs/{job_id}/cancel`

Response:

```json
{"status":"canceled"}
```

If the job is already terminal, cancel remains a successful no-op and returns the
current terminal status (`completed`, `failed`, or `canceled`).

curl:

```bash
curl -X POST http://localhost:8080/api/jobs/<job_id>/cancel
```

Authorization (client):

```
Authorization: Bearer <API_KEY>
```

or

```
X-User-Roles: <api_role>
```

---

### Claim a job (worker)

`POST /api/jobs/claim`

Request body (optional):

```json
{
  "types": ["asr.transcribe", "doc.convert"],
  "max_wait_seconds": 30,
  "worker_id": "worker-17",
  "worker_group": "asr-cache-a"
}
```

- `types` filters which job types the worker will accept. Omit to claim any type.
- `max_wait_seconds` controls long-poll wait; `0` returns immediately.
- `worker_id` identifies the claiming worker for traceability and exact-targeted jobs.
- `worker_group` identifies the affinity pool for group-targeted jobs.

Response (200):

```json
{
  "job_id": "<uuid>",
  "type": "asr.transcribe",
  "metadata": {"filename": "sample.wav"},
  "worker_group": "asr-cache-a",
  "claimed_worker_id": "worker-17",
  "claimed_worker_group": "asr-cache-a"
}
```

Response (204): no jobs available.

curl:

```bash
curl -s -X POST http://localhost:8080/api/jobs/claim \
  -H "Content-Type: application/json" \
  -d '{"types":["asr.transcribe"],"max_wait_seconds":30,"worker_id":"worker-17","worker_group":"asr-cache-a"}'
```

Authorization (worker):

```
Authorization: Bearer <CLIENT_KEY>
```

or

```
X-User-Roles: <client_role>
```

---

### Stream compatible jobs (worker SSE)

`GET /api/jobs/stream`

Query parameters:

- `types` optional comma-separated job types
- `worker_id` optional claiming worker identity
- `worker_group` optional claiming worker affinity group

The server applies the same compatibility rules as `POST /api/jobs/claim`. Each emitted `job` event claims the job immediately for that worker identity.

Example:

```text
event: job
data: {"job_id":"...","type":"asr.transcribe","worker_group":"asr-cache-a","claimed_worker_id":"worker-17","claimed_worker_group":"asr-cache-a"}
```

curl:

```bash
curl -N "http://localhost:8080/api/jobs/stream?types=asr.transcribe&worker_id=worker-17&worker_group=asr-cache-a"
```

Authorization (worker):

```
Authorization: Bearer <CLIENT_KEY>
```

or

```
X-User-Roles: <client_role>
```

---

### Request payload transfer (worker)

`POST /api/jobs/{job_id}/payload`

Request body (optional):

```json
{
  "key": "payload",
  "properties": {
    "protocol": "demo-v1",
    "options": {
      "mode": "header-body",
      "note": "opaque to nfrx"
    }
  }
}
```

Response:

```json
{
  "key": "payload",
  "channel_id": "<uuid>",
  "reader_url": "/api/transfer/<uuid>",
  "expires_at": "2026-01-31T01:00:00Z",
  "properties": {
    "protocol": "demo-v1",
    "options": {
      "mode": "header-body",
      "note": "opaque to nfrx"
    }
  }
}
```

- `key` is optional; if omitted the server defaults to `"payload"`. Explicit empty is allowed.
- `properties` is optional opaque worker-client metadata; nfrx stores and relays it without interpretation.
- Worker should **GET** `reader_url` to receive payload.
- Client receives a `payload` event with a POST URL to send bytes.

curl (worker opens reader):

```bash
curl -v http://localhost:8080/api/transfer/<channel_id> -o /tmp/payload.bin
```

Authorization (worker):

```
Authorization: Bearer <CLIENT_KEY>
```

or

```
X-User-Roles: <client_role>
```

---

### Update job status (worker)

`POST /api/jobs/{job_id}/status`

Progress update:

```json
{
  "state": "running",
  "progress": {"percent": 42, "message": "decoding"}
}
```

Fail:

```json
{
  "state": "failed",
  "error": {"code": "upstream_error", "message": "timeout"}
}
```

Complete:

```json
{ "state": "completed" }
```

curl:

```bash
curl -X POST http://localhost:8080/api/jobs/<job_id>/status \
  -H "Content-Type: application/json" \
  -d '{"state":"running","progress":{"percent":42}}'
```

Authorization (worker):

```
Authorization: Bearer <CLIENT_KEY>
```

or

```
X-User-Roles: <client_role>
```

---

### Request result transfer (worker)

`POST /api/jobs/{job_id}/result`

Request body (optional):

```json
{
  "key": "result",
  "properties": {
    "protocol": "demo-v1",
    "options": {
      "mode": "header-body",
      "note": "opaque to nfrx"
    }
  }
}
```

Response:

```json
{
  "key": "result",
  "channel_id": "<uuid>",
  "writer_url": "/api/transfer/<uuid>",
  "expires_at": "2026-01-31T01:00:00Z",
  "properties": {
    "protocol": "demo-v1",
    "options": {
      "mode": "header-body",
      "note": "opaque to nfrx"
    }
  }
}
```

- `key` is optional; if omitted the server defaults to `"result"`. Explicit empty is allowed.
- `properties` is optional opaque worker-client metadata; nfrx stores and relays it without interpretation.
- Worker should **POST** bytes to `writer_url`.
- Client receives a `result` event with a GET URL to read bytes.

curl (worker writes result):

```bash
curl -v -X POST http://localhost:8080/api/transfer/<channel_id> --data-binary @/tmp/result.bin
```

Authorization (worker):

```
Authorization: Bearer <CLIENT_KEY>
```

or

```
X-User-Roles: <client_role>
```

---

## Batch jobs

Submit a list of ordinary Jobs API descriptors in one request. For example, to
send two already-split PDF pages to OCR workers:

```sh
curl -X POST "$NFRX_BASE_URL/api/jobs/batches" \
  -H "Authorization: Bearer $NFRX_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{
    "max_active_jobs": 8,
    "jobs": [
      {"client_reference": "page-0", "type": "ocr.extract", "metadata": {"content_type": "application/pdf", "page_indices": [0]}},
      {"client_reference": "page-1", "type": "ocr.extract", "metadata": {"content_type": "application/pdf", "page_indices": [1]}}
    ]
  }'
```

The broker returns `202` with a `batch_id` and a snapshot of all items. Each
descriptor needs a unique `client_reference` within the batch. The broker accepts
1 to 1,000 descriptors in a JSON body of up to 1 MiB. The admission window,
`max_active_jobs`, defaults to 8 and can be set from 1 to 64. Queued and claimed
jobs both count toward the window. When a job becomes terminal, the next
descriptor is admitted. Worker claims and affinity rules apply as usual.

For safe submission retries, send a client-generated UUID in the
`Idempotency-Key` header. Retrying with the same bearer credential and identical
request body returns the existing batch and its current snapshot. Reusing the
key with a different body returns `409`. When there is no bearer credential,
use a randomly generated UUID unique to the client request. Keys expire with
their retained batch and do not survive broker restarts.

- `GET /api/jobs/batches/{batch_id}` returns all items and the batch counts.
- `GET /api/jobs/batches/{batch_id}/events` opens one SSE stream for the batch.
  A `snapshot` event contains all items. Later `update` events contain the current
  counts and only changed items. Updates may coalesce. Merge them in order by
  `client_reference`. On reconnect, use the new full snapshot.
- An admitted item has a `job_id` and is also visible through the ordinary Jobs
  endpoints. Its job view contains `batch_id` and `client_reference`. Pending
  items have no job ID.
- Each item's `payloads` and `results` maps describe its existing transfer
  channels. Serve the corresponding page or collect its result using the
  channel's method and URL. Handle transfers concurrently and deduplicate by
  `channel_id` across updates and reconnects. The batch request itself carries
  descriptors only.
- A batch is `completed` once every item is terminal. Inspect the individual
  statuses or counts for failures and cancellations. To retry a failed item,
  submit its descriptor again in a new job or batch.

`POST /api/jobs/batches/{batch_id}/cancel` cancels pending and unfinished items
while preserving terminal outcomes. Canceling an individual job through its
ordinary endpoint affects only that item and frees a place in the window.
Cancellation closes unpaired transfer channels. Paired transfers can finish,
and existing workers see a conflict if they try to advance a canceled job.

The batch SSE stream governs inactivity for its admitted jobs. If the last
watcher disconnects, or none connects after submission, the batch expires after
`JOBS_CLIENT_TTL`. Reconnect within that grace period to resume. A terminal batch
and its jobs remain available for one hour. The broker holds up to 64 batches
in memory, including retained terminal batches. A restart clears them.
In `/api/state` and its SSE stream, `plugins.jobs.batches` reports batch and job
counts plus per-batch progress for active and recent batches. The Jobs
dashboard shows those counts in a Batches table.

### Resumable batch transfers

Clients can transfer batch payloads and results through two long-lived HTTP
requests. Worker code still uses the existing per-job transfer channels.

1. Generate a UUID and use it as `stream_id` on both requests. Open
   `GET /api/jobs/batches/{batch_id}/output?stream_id={uuid}` and
   `POST /api/jobs/batches/{batch_id}/input?stream_id={uuid}`. Set the POST
   Content-Type to `application/vnd.nfrx.batch-transfer.v1`. GET returns the
   same media type.
2. Keep watching batch SSE for each item's transfer channel IDs. Send an open
   frame for each payload or result channel you want to use. For a given
   channel, use either these streams or its individual transfer URL.
3. Keep reading output while writing input. For uploads, send one chunk
   when you receive credit. For downloads, accept each chunk before
   acknowledging it. Transfer frames for different channels may interleave.
4. After acknowledging all results and observing a terminal batch status,
   close the input body and close the output response. A normal input EOF
   returns `204`.

Each frame has a 29-byte header followed by its body. HTTP chunk boundaries are
independent of frame boundaries.

| Bytes | Field |
| --- | --- |
| 1 | Frame type |
| 16 | Channel UUID in RFC 9562 byte order, with all zeros for Ping |
| 8 | Unsigned byte offset, big-endian |
| 4 | Unsigned body length, big-endian, at most 65,536 |
| Variable | Body, empty unless specified below |

| Type | Direction | Meaning |
| --- | --- | --- |
| 1 Open upload | Client to broker | Open a payload channel. Offset zero. |
| 2 Open download | Client to broker | Open a result channel. Offset zero. |
| 3 Data | Both | Nonempty bytes starting at the specified offset. |
| 4 End | Both | Final byte count in the offset. Empty body. |
| 5 Ack data | Client to broker | Acknowledge result bytes through the given exclusive offset. |
| 6 Ack end | Client to broker | Acknowledge the complete result using the final offset from End. |
| 7 Credit | Broker to client | Next upload offset the broker can accept. Send one Data or End at that offset. |
| 8 Upload done | Broker to client | The payload transfer completed. Offset is the total byte count. |
| 9 Transfer error | Broker to client | The channel failed. Body is a UTF-8 error code. |
| 10 Ping | Both | Zero UUID and length. An offset of zero is a keep-alive. The broker echoes a nonzero client probe offset on output so the client can detect a stalled input connection. |

Reopen a dropped request with the **same stream ID**. There may be one active
connection per direction. If a previous connection is still detaching, the
broker responds with `409` and the client can retry. Reopening output replays
current credits, unacknowledged result chunks or End frames, and terminal
upload acknowledgements or transfer errors. Repeating an Open frame likewise
requests the current state of that channel. The client can resend an upload
chunk at the requested offset. Already accepted chunks are ignored. For
downloads, deduplicate complete frames by channel and offset and re-acknowledge
any frame already stored by the client. An incomplete frame is discarded on
disconnect.

The broker retains transfer state in memory for up to one minute while either
connection is absent. While a transfer is active, it can wait up to one minute
for the next chunk or acknowledgement. Keep batch SSE connected to prevent the
separate batch inactivity timer from expiring. Worker channel and request
timeouts still apply. After a session expires or a broker restarts, retry
affected jobs with new transfer channels. The broker buffers at most one
unacknowledged result chunk per transfer. Workers receive a successful result
upload response after the client acknowledges End.

## Status values

Workers should use these job states when calling `/status`:

- `queued` — created, waiting to be claimed
- `claimed` — claimed by a worker
- `awaiting_payload` — worker requested payload channel
- `running` — job is being processed (progress updates may be sent)
- `awaiting_result` — worker requested result channel
- `completed` — job completed successfully
- `failed` — job failed (include `error`)
- `canceled` — job canceled (include `error` optionally)

Clients should expect the server to emit `status` events with these values.

## Transfer channel behavior

Transfer channels are created by `/payload` and `/result` (optional `key`) or directly via `/api/transfer`:

- **One‑time**: exactly one reader and one writer can attach.
- **Time‑limited**: channels expire if the other side does not connect in time.
- **Streaming**: payloads are streamed; no server persistence.
- **Methods**: client uses the URL and method in the `payload`/`result` event (`POST` for payload, `GET` for result).
- **Properties**: jobs-side `/payload` and `/result` requests may attach opaque `properties`, which are relayed via job events and views but are not part of direct `/api/transfer` channels.
## Notes

- Direct `/api/transfer` channels do not carry jobs-side `properties`; those are available only through `/payload`, `/result`, and job events/views.

- Transfer channels are one‑time, time‑limited, and in‑memory only.
- Jobs are in‑memory; a server restart clears the queue.
- Jobs may optionally target a `worker_id`, a `worker_group`, or both. A worker claim is compatible only when it satisfies all requested affinity fields.
- Claimed jobs record `claimed_worker_id` and `claimed_worker_group` for traceability.
- For clients without SSE, poll `GET /api/jobs/{job_id}` and look for `payloads` / `results` fields.
- When no SSE client is connected, jobs are canceled after `JOBS_CLIENT_TTL` (default `30s`).

## Python client usage (minimal)

To use the Python client in your own project, copy these example files into your codebase:

- `examples/python/example_nfrx_jobs_client.py`
- `examples/python/nfrx_sdk/transfer_client.py`

Install dependencies:

```bash
pip install httpx httpx-sse
```

For the secure CMS/X.509 reference examples, also install:

```bash
pip install cryptography
```

Secure example reference implementations:

- `examples/python/example_nfrx_jobs_client_secure.py`
- `examples/python/example_nfrx_jobs_worker_secure.py`
- `examples/dotnet/example-nfrx-jobs-client-secure/Program.cs`
- `examples/dotnet/example-nfrx-jobs-worker-secure/Program.cs`

These examples demonstrate one possible client-worker protocol built on top of opaque job `metadata` and transfer `properties`. They are not built-in `nfrx` protocol features.

Minimal usage with provider/consumer delegates:

```python
import asyncio
from typing import Dict, Any, Optional

from example_nfrx_jobs_client import NfrxJobsRunner


async def payload_provider(key: str, payload: Dict[str, Any]) -> Optional[tuple[bytes, str | None]]:
    _ = key, payload
    return b"hello world", "application/octet-stream"


async def result_consumer(key: str, data: bytes, payload: Dict[str, Any]) -> None:
    _ = key, payload
    print("result:", data.decode("utf-8", errors="replace"))


async def on_status(status: Dict[str, Any]) -> None:
    print("status:", status.get("status"))


async def main() -> None:
    runner = NfrxJobsRunner("http://localhost:8080", api_key=None, timeout=30)
    try:
        session = await runner.create_job_session(
            job_type="asr.transcribe",
            metadata={"language": "en"},
            worker_id=None,
            worker_group=None,
            payload_provider=payload_provider,
            result_consumer=result_consumer,
        )
        await runner.run_session(session, on_status=on_status, timeout=30)
    finally:
        await runner.close()


asyncio.run(main())
```
