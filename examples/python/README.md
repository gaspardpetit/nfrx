# Python Jobs and Transfer examples

Install the example dependencies using Python 3.10 or newer.

```sh
python -m pip install -r examples/python/requirements.txt
```

The directory includes plain and encrypted individual Jobs client and worker
examples, a transfer example, and an inference batch client.

## Inference batch

Use a broker and `nfrx-llm` workers that support inference jobs. Set
`NFRX_BASE_URL` if the broker is not at `http://localhost:8080` and supply
`NFRX_API_KEY` if authentication is required.

Use the [same JSONL manifest and native request files as the .NET example](../dotnet/README.md#inference-batch).

```sh
python examples/python/example_nfrx_inference_batch.py manifest.jsonl results 4
```

The final argument sets the admission window and defaults to four. The batch
uses resumable input and output streams. Standard output maps each
`custom_id` to its numbered result file and upstream status metadata. Progress
goes to standard error. Use a fresh output directory. The sample saves
upstream JSON error bodies and exits nonzero when any item fails. Ctrl+C
requests batch cancellation.
