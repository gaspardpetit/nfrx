# .NET Jobs and Transfer samples

Build the samples and shared client SDK with the .NET 10 SDK.

```sh
dotnet build examples/dotnet/NfrxExamples.sln
```

For the privacy and OCR samples, use a broker with workers advertising
`private.filter` and `ocr.extract`, respectively. Set `NFRX_BASE_URL` to the broker
URL (defaults to `http://localhost:8080`) and supply the client API credential
through `NFRX_API_KEY` if required.

## Privacy filtering

```sh
dotnet run --project examples/dotnet/example-nfrx-privacy-filter -- sample.txt
dotnet run --project examples/dotnet/example-nfrx-privacy-filter -- sample.txt mask en
```

The sample uploads UTF-8 text, limited to 1 MiB. The default method is `detect`.
The result contains labels and half-open UTF-16 ranges. Methods such as `mask`
also return `output_text`.

## OCR extraction

```sh
dotnet run --project examples/dotnet/example-nfrx-ocr -- document.pdf
dotnet run --project examples/dotnet/example-nfrx-ocr -- --pages 0,2 document.pdf
dotnet run --project examples/dotnet/example-nfrx-ocr -- page-1.png page-2.jpg
```

Page indices start at zero. With `--pages`, the sample copies the requested PDF
pages locally using the MIT-licensed [Pdfxport.Net](https://github.com/gaspardpetit/Pdfxport.Net) library and uploads only the new PDF. The copies retain
embedded text and vector content, and results carry the original page indices
in the requested order. The client does not need an external PDF tool.

The sample also accepts PNG, JPEG, and WebP files.
Several images are submitted as ordered parts of one job. The worker accepts
up to 1,000 PDF pages or images and a 50 MB payload (50,000,000 bytes),
including multipart delimiters and headers. These limits apply to the PDF or
image bundle actually uploaded.

### Whole-document OCR batch

```sh
dotnet run --project examples/dotnet/example-nfrx-ocr -- --batch 8 long.pdf
dotnet run --project examples/dotnet/example-nfrx-ocr -- --batch 8 --pages 0,2 long.pdf
```

The batch window is 1 to 64 admitted page jobs. Use a window close to the
available OCR capacity. This mode requires a broker with the Jobs batch API.
It opens the source once, copies pages as workers claim them, and collects
the results over two resumable HTTP data streams. The sample retries
submission with the same idempotency key, and reconnects both data directions
using the same stream ID. Batch progress goes to standard error. The combined
JSON keeps the requested page order and original zero-based indices.

The 50 MB limit applies to each uploaded one-page PDF. Use `--pages` if the
source exceeds the 1,000-page batch limit. Completed result bytes are briefly
spooled to local temporary files while the sample runs. Ctrl+C requests batch
cancellation.

Both samples write JSON to standard output and job diagnostics to standard error.
These two samples use standard Jobs transfers. The secure Jobs samples in the
same solution demonstrate CMS encryption with a worker that supports that scheme.

## Inference batch

Use a broker and `nfrx-llm` workers that support inference jobs. Supply the
client API key and broker URL through the same environment variables.

Create `manifest.jsonl` with one descriptor per line:

```jsonl
{"custom_id":"summary","url":"/v1/chat/completions","model":"my-model","input_file":"chat.json"}
{"custom_id":"classify","url":"/v1/responses","model":"my-model","input_file":"response.json"}
```

Use the same model in each descriptor and its native request body.

```sh
echo '{"model":"my-model","messages":[{"role":"user","content":"Summarize the purpose of OCR."}]}' > chat.json
echo '{"model":"my-model","input":"Classify this request as OCR or transcription: extract text from a scan."}' > response.json
```

Body paths are
relative to the manifest. You can include `prompt_cache_key` in a descriptor
to request worker affinity. The sample accepts up to 1,000 items and defaults
to an admission window of four. Use the optional final argument to change it.

```sh
dotnet run --project examples/dotnet/example-nfrx-inference-batch -- manifest.jsonl results 4
```

The sample uses two resumable batch streams. It prints progress on standard
error and a JSON line for each received result on standard output. The line
maps `custom_id` to a numbered JSON file and includes upstream status
metadata. Use a fresh output directory for each run. Results can finish in
any order. The sample saves upstream JSON error bodies and exits nonzero if
any item fails. Ctrl+C requests batch cancellation.
