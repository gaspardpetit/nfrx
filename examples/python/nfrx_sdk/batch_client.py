"""Resumable Jobs batch transport backed by seekable input and output files."""

from __future__ import annotations

import asyncio
import contextlib
import struct
import tempfile
import time
import uuid
from dataclasses import dataclass
from pathlib import Path
from typing import BinaryIO, Callable

import httpx
from httpx_sse import aconnect_sse

_MEDIA_TYPE = "application/vnd.nfrx.batch-transfer.v1"
_HEADER = struct.Struct("!B16sQI")
_CHUNK = 64 * 1024
_OPEN_UPLOAD, _OPEN_DOWNLOAD, _DATA, _END, _ACK_DATA, _ACK_END, _CREDIT, _UPLOAD_DONE, _ERROR, _PING = range(1, 11)
_ZERO = bytes(16)


def _frame(kind: int, channel: bytes, offset: int = 0, data: bytes = b"") -> bytes:
    return _HEADER.pack(kind, channel, offset, len(data)) + data


@dataclass
class _Transfer:
    kind: int
    reference: str
    properties: dict
    file: BinaryIO | None = None
    offset: int = 0
    finished: bool = False


class NfrxBatchClient:
    """Run one batch. Callbacks receive each result before its final acknowledgement."""

    def __init__(self, client: httpx.AsyncClient):
        self._client = client
        self._started = False
        self._outgoing: asyncio.Queue[bytes | None] = asyncio.Queue(maxsize=256)
        self._transfers: dict[bytes, _Transfer] = {}
        self._stream_id = str(uuid.uuid4())
        self._probe = self._echo = 0
        self._input_finished = False

    async def run(
        self,
        descriptors: list[dict],
        window: int,
        open_payload: Callable[[str], BinaryIO],
        save_result: Callable[[str, Path, dict], None],
        progress: Callable[[str], None],
    ) -> bool:
        if self._started:
            raise RuntimeError("A batch client can be used once")
        self._started = True
        key = str(uuid.uuid4())

        async def submit():
            response = await self._client.post(
                "/api/jobs/batches", headers={"Idempotency-Key": key},
                json={"jobs": descriptors, "max_active_jobs": window},
            )
            response.raise_for_status()
            return response.json()["batch_id"]

        batch_id = await self._retry(submit, 20)
        self._path = f"/api/jobs/batches/{batch_id}"
        progress(f"Submitted batch {batch_id}")
        terminal = False
        with tempfile.TemporaryDirectory(prefix="nfrx-batch-") as spool:
            self._spool = Path(spool)
            upload = asyncio.create_task(self._retry(self._write_input, 45))
            download = asyncio.create_task(self._retry(
                lambda: self._read_output(open_payload, save_result, progress), 45))
            watch = asyncio.create_task(self._retry(lambda: self._watch(progress), 20))
            tasks = (upload, download, watch)
            try:
                done, _ = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
                if watch not in done:
                    for task in done:
                        task.result()
                    raise RuntimeError("A batch data stream closed before completion")
                succeeded = watch.result()
                terminal = True
                await self._outgoing.put(None)
                await upload
                return succeeded
            finally:
                for task in tasks:
                    task.cancel()
                await asyncio.gather(*tasks, return_exceptions=True)
                for transfer in self._transfers.values():
                    if transfer.file is not None:
                        transfer.file.close()
                if not terminal:
                    with contextlib.suppress(httpx.HTTPError):
                        await self._client.post(self._path + "/cancel", timeout=3)

    async def _retry(self, operation, budget):
        failed_at = None
        while True:
            started = time.monotonic()
            try:
                return await operation()
            except (httpx.TransportError, httpx.HTTPStatusError, EOFError) as error:
                if isinstance(error, httpx.HTTPStatusError) and error.response.status_code not in {409, 502, 503, 504}:
                    raise
                now = time.monotonic()
                if failed_at is None or now - started >= 5:
                    failed_at = now
                if now - failed_at >= budget:
                    raise RuntimeError("Could not reconnect to the batch within its grace period") from error
                await asyncio.sleep(0.5)

    async def _watch(self, progress):
        previous = None
        async with aconnect_sse(self._client, "GET", self._path + "/events") as source:
            source.response.raise_for_status()
            async for event in source.aiter_sse():
                view = event.json()
                for item in view["items"]:
                    if item["status"] in {"completed", "failed", "canceled"}:
                        continue
                    for field, kind in (("payloads", _OPEN_UPLOAD), ("results", _OPEN_DOWNLOAD)):
                        for info in item.get(field, {}).values():
                            channel = uuid.UUID(info["channel_id"]).bytes
                            if channel not in self._transfers:
                                self._transfers[channel] = _Transfer(kind, item["client_reference"], info.get("properties") or {})
                                await self._outgoing.put(_frame(kind, channel))
                status = view["status"]
                finished = view["completed"] + view["failed"] + view["canceled"]
                if previous != (status, finished):
                    progress(f"Batch {status}: {finished}/{view['total']} finished, {view['failed']} failed")
                    previous = status, finished
                if status != "running":
                    return status == "completed" and view["completed"] == view["total"]
        raise EOFError("Batch event stream closed before completion")

    async def _write_input(self):
        async def frames():
            if self._input_finished:
                return
            for channel, transfer in tuple(self._transfers.items()):
                yield _frame(transfer.kind, channel)
            last_probe = 0
            while True:
                try:
                    frame = await asyncio.wait_for(self._outgoing.get(), 5)
                except asyncio.TimeoutError:
                    if last_probe > self._echo:
                        raise EOFError("Batch input heartbeat was not acknowledged")
                    self._probe += 1
                    last_probe = self._probe
                    frame = _frame(_PING, _ZERO, last_probe)
                if frame is None:
                    self._input_finished = True
                    return
                yield frame

        response = await self._client.post(
            self._path + "/input", params={"stream_id": self._stream_id},
            headers={"Content-Type": _MEDIA_TYPE}, content=frames(), timeout=None,
        )
        response.raise_for_status()

    async def _read_output(self, open_payload, save_result, progress):
        async with self._client.stream(
            "GET", self._path + "/output", params={"stream_id": self._stream_id},
            headers={"Accept": _MEDIA_TYPE},
        ) as response:
            response.raise_for_status()
            buffer = bytearray()
            async for chunk in response.aiter_bytes():
                buffer.extend(chunk)
                while len(buffer) >= _HEADER.size:
                    kind, channel, offset, length = _HEADER.unpack_from(buffer)
                    if length > _CHUNK:
                        raise ValueError("Oversized transfer frame")
                    end = _HEADER.size + length
                    if len(buffer) < end:
                        break
                    data = bytes(buffer[_HEADER.size:end])
                    del buffer[:end]
                    await self._handle(kind, channel, offset, data, open_payload, save_result, progress)
        raise EOFError("Batch output stream closed before completion")

    async def _handle(self, kind, channel, offset, data, open_payload, save_result, progress):
        if kind == _PING:
            self._echo = max(self._echo, offset)
            return
        transfer = self._transfers[channel]
        path = self._spool / channel.hex()
        if kind == _CREDIT and transfer.kind == _OPEN_UPLOAD:
            if transfer.finished:
                return
            if transfer.file is None:
                transfer.file = open_payload(transfer.reference)
            transfer.file.seek(offset)
            data = transfer.file.read(_CHUNK)
            await self._outgoing.put(_frame(_DATA if data else _END, channel, offset, data))
        elif kind in {_UPLOAD_DONE, _ERROR}:
            if transfer.file is not None:
                transfer.file.close()
                transfer.file = None
            transfer.finished = True
            if kind == _ERROR:
                progress(f"Transfer failed for {transfer.reference}")
        elif kind == _DATA and transfer.kind == _OPEN_DOWNLOAD:
            end = offset + len(data)
            if not transfer.finished and offset == transfer.offset:
                if transfer.file is None:
                    transfer.file = path.open("xb")
                transfer.file.write(data)
                transfer.offset = end
            elif end > transfer.offset:
                raise ValueError("Batch result contains a gap or overlap")
            await self._outgoing.put(_frame(_ACK_DATA, channel, end))
        elif kind == _END and transfer.kind == _OPEN_DOWNLOAD:
            if offset != transfer.offset:
                raise ValueError("Batch result ended at an unexpected offset")
            if not transfer.finished:
                if transfer.file is None:
                    path.touch(exist_ok=False)
                else:
                    transfer.file.close()
                    transfer.file = None
                save_result(transfer.reference, path, transfer.properties)
                path.unlink()
                transfer.finished = True
            await self._outgoing.put(_frame(_ACK_END, channel, offset))
        else:
            raise ValueError("Unexpected batch transfer frame")
