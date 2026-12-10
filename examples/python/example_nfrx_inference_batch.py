#!/usr/bin/env python3
"""Run a file-backed Chat Completions and Responses batch against nfrx."""

import argparse
import asyncio
import json
import os
import shutil
import sys
from pathlib import Path

import httpx

from nfrx_sdk.batch_client import NfrxBatchClient

_ENDPOINTS = {"/v1/chat/completions": "completion.chat", "/v1/responses": "completion.response"}


async def run(args):
    jobs = []
    inputs = {}
    for line in args.manifest.read_text(encoding="utf-8").splitlines():
        if not line.strip():
            continue
        item = json.loads(line)
        reference, model = item["custom_id"], item["model"]
        if not isinstance(reference, str) or not isinstance(model, str):
            raise ValueError("custom_id and model must be strings")
        reference = reference.strip()
        if not reference or not model or reference in inputs or len(jobs) == 1000:
            raise ValueError("Supply 1 to 1,000 items with unique custom_id values and a model")
        path = args.manifest.parent / item["input_file"]
        if not path.is_file():
            raise ValueError(f"Missing input file for {reference!r}")
        inputs[reference] = path, len(jobs) + 1
        metadata = {"model": model}
        if "prompt_cache_key" in item:
            metadata["prompt_cache_key"] = item["prompt_cache_key"]
        jobs.append({"client_reference": reference, "type": _ENDPOINTS[item["url"]], "metadata": metadata})
    if not jobs:
        raise ValueError("The manifest is empty")
    args.output_dir.mkdir(parents=True, exist_ok=True)

    def save_result(reference, path, properties):
        name = f"{inputs[reference][1]:04d}.json"
        with path.open("rb") as src, (args.output_dir / name).open("xb") as dst:
            shutil.copyfileobj(src, dst)
        print(json.dumps({"custom_id": reference, "output_file": name, "properties": properties}), flush=True)

    key = os.getenv("NFRX_API_KEY")
    async with httpx.AsyncClient(
        base_url=os.getenv("NFRX_BASE_URL", "http://localhost:8080"),
        headers={"Authorization": f"Bearer {key}"} if key else {},
        timeout=30,
    ) as client:
        batch = NfrxBatchClient(client)
        succeeded = await batch.run(
            jobs, args.window, lambda ref: inputs[ref][0].open("rb"),
            save_result, lambda message: print(message, file=sys.stderr),
        )
    return 0 if succeeded else 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("manifest", type=Path)
    parser.add_argument("output_dir", type=Path)
    parser.add_argument("window", nargs="?", type=int, default=4, metavar="WINDOW")
    args = parser.parse_args()
    if not 1 <= args.window <= 64:
        parser.error("window must be between 1 and 64")
    try:
        return asyncio.run(run(args))
    except KeyboardInterrupt:
        return 130
    except (httpx.HTTPError, OSError, KeyError, TypeError, ValueError, RuntimeError) as error:
        print(error, file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
