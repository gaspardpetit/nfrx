using System.Collections.Concurrent;
using System.Diagnostics;
using System.Globalization;
using System.Net;
using System.Text.Json;
using System.Threading.Channels;
using NfrxSdk;
using PdfSharp.Pdf;

internal sealed class OcrBatch : IDisposable
{
    private const int MaxPageBytes = 50_000_000;
    private readonly NfrxJobsClient _jobs;
    private readonly PdfDocument _source;
    private readonly DirectoryInfo _spool;
    private readonly Guid _streamId = Guid.NewGuid();
    private readonly ConcurrentDictionary<Guid, Transfer> _transfers = new();
    private readonly ConcurrentDictionary<int, string> _results = new();
    private readonly Channel<BatchFrame> _outgoing = Channel.CreateBounded<BatchFrame>(256);
    private string _batchId = "";
    private long _probeSequence;
    private long _probeEcho;

    public OcrBatch(NfrxJobsClient jobs, PdfDocument source)
    {
        _jobs = jobs;
        _source = source;
        _spool = Directory.CreateTempSubdirectory("nfrx-ocr-");
    }

    public async Task<bool> RunAsync(IReadOnlyList<int> pages, int window, long documentBytes, CancellationToken cancellationToken)
    {
        var descriptors = pages.Select(page => new NfrxBatchJob(
            page.ToString(CultureInfo.InvariantCulture), "ocr.extract",
            new Dictionary<string, object> { ["content_type"] = "application/pdf", ["page_indices"] = new[] { page } }))
            .ToArray();
        var key = Guid.NewGuid();
        var submit = new Reconnect(TimeSpan.FromSeconds(20));
        while (true)
        {
            try
            {
                using var request = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
                request.CancelAfter(TimeSpan.FromSeconds(8));
                _batchId = await _jobs.CreateBatchAsync(descriptors, window, key, request.Token);
                break;
            }
            catch (Exception error) when (IsTransient(error, cancellationToken))
            {
                await submit.WaitAsync(error, cancellationToken);
            }
        }

        Console.Error.WriteLine($"Submitted OCR batch {_batchId}");
        var succeeded = false;
        var terminal = false;
        using var stop = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        var input = WriteInputAsync(stop.Token);
        var output = ReadOutputAsync(stop.Token);
        var events = WatchAsync(stop.Token);
        try
        {
            var first = await Task.WhenAny(events, input, output);
            if (first != events)
            {
                await first;
                throw new IOException("A batch data stream ended before the batch finished.");
            }

            succeeded = await events;
            terminal = true;
            _outgoing.Writer.TryComplete();
            await input;
        }
        finally
        {
            stop.Cancel();
            _outgoing.Writer.TryComplete();
            await Task.WhenAll(ObserveAsync(input), ObserveAsync(output), ObserveAsync(events));
            if (!terminal)
            {
                using var cleanup = new CancellationTokenSource(TimeSpan.FromSeconds(3));
                await ObserveAsync(_jobs.CancelBatchAsync(_batchId, cleanup.Token));
            }
        }

        if (!succeeded || pages.Any(page => !_results.ContainsKey(page)))
        {
            Console.Error.WriteLine($"Batch {_batchId} did not return all requested pages.");
            return false;
        }

        WriteDocumentResult(pages, documentBytes);
        return true;
    }

    private async Task<bool> WatchAsync(CancellationToken token)
    {
        var reconnect = new Reconnect(TimeSpan.FromSeconds(20));
        var previousTerminal = -1;
        var lastUpdate = Stopwatch.GetTimestamp();
        while (true)
        {
            try
            {
                await foreach (var (_, view) in _jobs.StreamBatchEventsAsync(_batchId, token))
                {
                    reconnect.Reset();
                    foreach (var item in view["items"].EnumerateArray())
                    {
                        if (item.GetProperty("status").GetString() is "failed" or "canceled")
                        {
                            continue;
                        }
                        var page = int.Parse(item.GetProperty("client_reference").GetString()!, CultureInfo.InvariantCulture);
                        await OpenChannelsAsync(item, page, "payloads", token);
                        await OpenChannelsAsync(item, page, "results", token);
                    }

                    var total = view["total"].GetInt32();
                    var completed = view["completed"].GetInt32();
                    var failed = view["failed"].GetInt32();
                    var canceled = view["canceled"].GetInt32();
                    var finished = completed + failed + canceled;
                    var status = view["status"].GetString();
                    if (previousTerminal < 0 || status != "running" ||
                        (previousTerminal != finished && Stopwatch.GetElapsedTime(lastUpdate) >= TimeSpan.FromSeconds(1)))
                    {
                        Console.Error.WriteLine($"OCR batch {status} · {finished}/{total} finished · {failed} failed · {canceled} canceled");
                        previousTerminal = finished;
                        lastUpdate = Stopwatch.GetTimestamp();
                    }
                    if (status != "running")
                    {
                        return status == "completed" && completed == total;
                    }
                }
                throw new EndOfStreamException("Batch event stream ended before completion.");
            }
            catch (Exception error) when (IsTransient(error, token))
            {
                await reconnect.WaitAsync(error, token);
            }
        }
    }

    private async Task OpenChannelsAsync(JsonElement item, int page, string field, CancellationToken token)
    {
        if (!item.TryGetProperty(field, out var channels))
        {
            return;
        }
        foreach (var property in channels.EnumerateObject())
        {
            var id = property.Value.GetProperty("channel_id").GetGuid();
            var kind = field == "payloads" ? FrameKind.OpenUpload : FrameKind.OpenDownload;
            if (_transfers.TryAdd(id, new Transfer(page, kind)))
            {
                await _outgoing.Writer.WriteAsync(new BatchFrame(kind, id), token);
            }
        }
    }

    private async Task WriteInputAsync(CancellationToken token)
    {
        var reconnect = new Reconnect(TimeSpan.FromSeconds(45));
        while (true)
        {
            var attempt = Stopwatch.GetTimestamp();
            try
            {
                using var content = new StreamingInput(this, token);
                await _jobs.WriteBatchInputAsync(_batchId, _streamId, content, token);
                return;
            }
            catch (Exception error) when (IsTransient(error, token))
            {
                if (Stopwatch.GetElapsedTime(attempt) >= TimeSpan.FromSeconds(5))
                {
                    reconnect.Reset();
                }
                await reconnect.WaitAsync(error, token);
            }
        }
    }

    private async Task ReadOutputAsync(CancellationToken token)
    {
        var reconnect = new Reconnect(TimeSpan.FromSeconds(45));
        while (true)
        {
            try
            {
                using var connect = CancellationTokenSource.CreateLinkedTokenSource(token);
                connect.CancelAfter(TimeSpan.FromSeconds(10));
                using var response = await _jobs.ReadBatchOutputAsync(_batchId, _streamId, connect.Token);
                connect.CancelAfter(Timeout.InfiniteTimeSpan);
                await using var stream = await response.Content.ReadAsStreamAsync(token);
                while (true)
                {
                    using var read = CancellationTokenSource.CreateLinkedTokenSource(token);
                    read.CancelAfter(TimeSpan.FromSeconds(30));
                    var frame = await BatchFrame.ReadAsync(stream, read.Token);
                    reconnect.Reset();
                    await HandleFrameAsync(frame, token);
                }
            }
            catch (Exception error) when (IsTransient(error, token))
            {
                await reconnect.WaitAsync(error, token);
            }
        }
    }

    private async Task HandleFrameAsync(BatchFrame frame, CancellationToken token)
    {
        if (frame.Kind == FrameKind.Ping)
        {
            var echo = (long)frame.Offset;
            if (echo > Volatile.Read(ref _probeEcho))
            {
                Volatile.Write(ref _probeEcho, echo);
            }
            return;
        }
        if (!_transfers.TryGetValue(frame.ChannelId, out var transfer))
        {
            throw new InvalidDataException("Unknown batch transfer channel.");
        }

        switch (frame.Kind)
        {
            case FrameKind.Credit when transfer.Kind == FrameKind.OpenUpload:
                if (transfer.Finished)
                {
                    return;
                }
                transfer.Payload ??= CopyPage(transfer.Page);
                if (frame.Offset > (ulong)transfer.Payload.Length)
                {
                    throw new InvalidDataException("Broker requested an upload offset outside the page PDF.");
                }
                var remaining = transfer.Payload.AsMemory((int)frame.Offset);
                var kind = remaining.IsEmpty ? FrameKind.End : FrameKind.Data;
                await _outgoing.Writer.WriteAsync(new BatchFrame(kind, frame.ChannelId,
                    frame.Offset, remaining[..Math.Min(remaining.Length, BatchFrame.MaxChunkSize)]), token);
                break;
            case FrameKind.UploadDone when transfer.Kind == FrameKind.OpenUpload:
                transfer.Payload = null;
                transfer.Finished = true;
                break;
            case FrameKind.Data when transfer.Kind == FrameKind.OpenDownload:
                await SaveResultChunkAsync(transfer, frame, token);
                break;
            case FrameKind.End when transfer.Kind == FrameKind.OpenDownload:
                await FinishResultAsync(transfer, frame, token);
                break;
            case FrameKind.Error:
                Console.Error.WriteLine($"OCR transfer failed for page {transfer.Page + 1}.");
                transfer.Dispose();
                transfer.Finished = true;
                break;
            default:
                throw new InvalidDataException("Unexpected batch transfer frame.");
        }
    }

    private byte[] CopyPage(int page)
    {
        using var pdf = new PdfDocument();
        pdf.AddPage(_source.Pages[page]);
        using var buffer = new MemoryStream();
        pdf.Save(buffer, closeStream: false);
        if (buffer.Length > MaxPageBytes)
        {
            throw new InvalidDataException($"Page {page + 1} exceeds the 50 MB OCR payload limit.");
        }
        return buffer.ToArray();
    }

    private async Task SaveResultChunkAsync(Transfer transfer, BatchFrame frame, CancellationToken token)
    {
        var end = checked(frame.Offset + (ulong)frame.Data.Length);
        if (!transfer.Finished && frame.Offset == transfer.Received)
        {
            transfer.Result ??= new FileStream(ResultPath(frame.ChannelId), FileMode.CreateNew, FileAccess.Write,
                FileShare.None, BatchFrame.MaxChunkSize, FileOptions.Asynchronous);
            await transfer.Result.WriteAsync(frame.Data, token);
            transfer.Received = end;
        }
        else if (end > transfer.Received)
        {
            throw new InvalidDataException("Result arrived with a gap or overlapping bytes.");
        }
        await _outgoing.Writer.WriteAsync(new BatchFrame(FrameKind.AckData, frame.ChannelId, end), token);
    }

    private async Task FinishResultAsync(Transfer transfer, BatchFrame frame, CancellationToken token)
    {
        if (frame.Offset != transfer.Received || transfer.Received == 0)
        {
            throw new InvalidDataException("Result ended at an unexpected offset.");
        }
        if (!transfer.Finished)
        {
            await transfer.Result!.DisposeAsync();
            transfer.Result = null;
            var path = ResultPath(frame.ChannelId);
            using var document = ReadDocument(path);
            var pages = document.RootElement.GetProperty("pages");
            if (pages.GetArrayLength() != 1 || pages[0].GetProperty("index").GetInt32() != transfer.Page)
            {
                throw new InvalidDataException($"Result does not match page {transfer.Page + 1}.");
            }
            if (!_results.TryAdd(transfer.Page, path))
            {
                throw new InvalidDataException($"Received multiple results for page {transfer.Page + 1}.");
            }
            transfer.Finished = true;
        }
        await _outgoing.Writer.WriteAsync(new BatchFrame(FrameKind.AckEnd, frame.ChannelId, frame.Offset), token);
    }

    private string ResultPath(Guid id) => Path.Combine(_spool.FullName, $"{id}.json");

    private static JsonDocument ReadDocument(string path)
    {
        using var stream = File.OpenRead(path);
        return JsonDocument.Parse(stream);
    }

    private void WriteDocumentResult(IReadOnlyList<int> pages, long documentBytes)
    {
        using var first = ReadDocument(_results[pages[0]]);
        using var writer = new Utf8JsonWriter(Console.OpenStandardOutput());
        writer.WriteStartObject();
        writer.WriteString("model", first.RootElement.GetProperty("model").GetString());
        writer.WriteStartArray("pages");
        foreach (var page in pages)
        {
            using var item = ReadDocument(_results[page]);
            item.RootElement.GetProperty("pages")[0].WriteTo(writer);
        }
        writer.WriteEndArray();
        writer.WriteNull("document_annotation");
        writer.WriteStartObject("usage_info");
        writer.WriteNumber("pages_processed", pages.Count);
        writer.WriteNumber("doc_size_bytes", documentBytes);
        writer.WriteEndObject();
        writer.WriteEndObject();
        writer.Flush();
    }

    private static bool IsTransient(Exception error, CancellationToken token) =>
        !token.IsCancellationRequested && error switch
        {
            InvalidDataException => false,
            IOException or OperationCanceledException => true,
            HttpRequestException http => http.StatusCode is null or HttpStatusCode.Conflict
                or HttpStatusCode.BadGateway or HttpStatusCode.ServiceUnavailable or HttpStatusCode.GatewayTimeout,
            _ => false,
        };

    private static async Task ObserveAsync(Task task)
    {
        try { await task; }
        catch (Exception) { /* The caller observes the primary operation's error. */ }
    }

    public void Dispose()
    {
        foreach (var transfer in _transfers.Values)
        {
            transfer.Dispose();
        }
        _spool.Delete(recursive: true);
    }

    private sealed class Transfer(int page, FrameKind kind) : IDisposable
    {
        public int Page { get; } = page;
        public FrameKind Kind { get; } = kind;
        public byte[]? Payload { get; set; }
        public FileStream? Result { get; set; }
        public ulong Received { get; set; }
        public bool Finished { get; set; }
        public void Dispose()
        {
            Payload = null;
            Result?.Dispose();
            Result = null;
        }
    }

    private sealed class Reconnect(TimeSpan budget)
    {
        private long? _failedAt;
        public void Reset() => _failedAt = null;
        public async Task WaitAsync(Exception error, CancellationToken token)
        {
            _failedAt ??= Stopwatch.GetTimestamp();
            if (Stopwatch.GetElapsedTime(_failedAt.Value) >= budget)
            {
                throw new IOException("Could not reconnect to the batch within its grace period.", error);
            }
            await Task.Delay(TimeSpan.FromMilliseconds(500), token);
        }
    }

    private sealed class StreamingInput(OcrBatch batch, CancellationToken token) : HttpContent
    {
        protected override bool TryComputeLength(out long length)
        {
            length = 0;
            return false;
        }

        protected override Task SerializeToStreamAsync(Stream stream, TransportContext? context)
            => SerializeToStreamAsync(stream, context, token);

        protected override async Task SerializeToStreamAsync(Stream stream, TransportContext? context, CancellationToken cancellationToken)
        {
            foreach (var (id, transfer) in batch._transfers)
            {
                await new BatchFrame(transfer.Kind, id).WriteAsync(stream, cancellationToken);
            }
            long probe = 0;
            while (true)
            {
                BatchFrame frame;
                using var idle = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
                idle.CancelAfter(TimeSpan.FromSeconds(5));
                try
                {
                    frame = await batch._outgoing.Reader.ReadAsync(idle.Token);
                }
                catch (ChannelClosedException)
                {
                    return;
                }
                catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
                {
                    if (probe > Volatile.Read(ref batch._probeEcho))
                    {
                        throw new IOException("The broker did not acknowledge the batch input heartbeat.");
                    }
                    probe = Interlocked.Increment(ref batch._probeSequence);
                    frame = new BatchFrame(FrameKind.Ping, Guid.Empty, (ulong)probe);
                }
                using var write = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
                write.CancelAfter(TimeSpan.FromSeconds(10));
                await frame.WriteAsync(stream, write.Token);
            }
        }
    }
}
