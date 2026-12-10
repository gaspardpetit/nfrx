using System.Collections.Concurrent;
using System.Diagnostics;
using System.Net;
using System.Text.Json;
using System.Threading.Channels;
namespace NfrxSdk;

/// <summary>Submits a Jobs batch and manages its resumable input, output and event streams.</summary>
public sealed class NfrxBatchRunner : IDisposable
{
    private readonly NfrxJobsClient _jobs;
    private Func<string, Stream> _openPayload = null!;
    private Action<string, string, JsonElement> _saveResult = null!;
    private Action<string>? _progress;
    private readonly DirectoryInfo _spool;
    private readonly Guid _streamId = Guid.NewGuid();
    private readonly ConcurrentDictionary<Guid, Transfer> _transfers = new();
    private readonly Channel<BatchFrame> _outgoing = Channel.CreateBounded<BatchFrame>(256);
    private bool _started;
    private string _batchId = "";
    private long _probeSequence;
    private long _probeEcho;

    public NfrxBatchRunner(NfrxJobsClient jobs)
    {
        _jobs = jobs;
        _spool = Directory.CreateTempSubdirectory("nfrx-batch-");
    }

    /// <summary>Runs one batch to its terminal state. The runner owns each opened payload stream.</summary>
    /// <param name="descriptors">The jobs to submit.</param>
    /// <param name="window">The maximum number of active jobs.</param>
    /// <param name="openPayload">Opens a readable, seekable stream for a client reference.</param>
    /// <param name="saveResult">Consumes the temporary result file and transfer properties before acknowledgement.</param>
    /// <param name="progress">Receives optional progress messages.</param>
    /// <param name="cancellationToken">Cancels the run and requests batch cancellation.</param>
    public async Task<bool> RunAsync(
        IReadOnlyList<NfrxBatchJob> descriptors, int window,
        Func<string, Stream> openPayload, Action<string, string, JsonElement> saveResult,
        Action<string>? progress, CancellationToken cancellationToken)
    {
        if (_started)
        {
            throw new InvalidOperationException("A batch runner can be used once.");
        }
        _started = true;
        _openPayload = openPayload;
        _saveResult = saveResult;
        _progress = progress;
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

        _progress?.Invoke($"Submitted batch {_batchId}");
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

        return succeeded;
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
                        var reference = item.GetProperty("client_reference").GetString()!;
                        await OpenChannelsAsync(item, reference, "payloads", token);
                        await OpenChannelsAsync(item, reference, "results", token);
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
                        _progress?.Invoke($"Batch {status} · {finished}/{total} finished · {failed} failed · {canceled} canceled");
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

    private async Task OpenChannelsAsync(JsonElement item, string reference, string field, CancellationToken token)
    {
        if (!item.TryGetProperty(field, out var channels))
        {
            return;
        }
        foreach (var property in channels.EnumerateObject())
        {
            var id = property.Value.GetProperty("channel_id").GetGuid();
            var kind = field == "payloads" ? FrameKind.OpenUpload : FrameKind.OpenDownload;
            if (_transfers.TryAdd(id, new Transfer(reference, kind, property.Value.TryGetProperty("properties", out var properties) ? properties.Clone() : default)))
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
                transfer.Payload ??= _openPayload(transfer.Reference);
                if (frame.Offset > (ulong)transfer.Payload.Length)
                {
                    throw new InvalidDataException("Broker requested an upload offset outside the payload.");
                }
                transfer.Payload.Position = (long)frame.Offset;
                var data = new byte[(int)Math.Min(transfer.Payload.Length - transfer.Payload.Position, BatchFrame.MaxChunkSize)];
                await transfer.Payload.ReadExactlyAsync(data, token);
                await _outgoing.Writer.WriteAsync(new BatchFrame(
                    data.Length == 0 ? FrameKind.End : FrameKind.Data, frame.ChannelId, frame.Offset, data), token);
                break;
            case FrameKind.UploadDone when transfer.Kind == FrameKind.OpenUpload:
                transfer.Payload?.Dispose();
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
                _progress?.Invoke($"Transfer failed for {transfer.Reference}.");
                transfer.Dispose();
                transfer.Finished = true;
                break;
            default:
                throw new InvalidDataException("Unexpected batch transfer frame.");
        }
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
            _saveResult(transfer.Reference, path, transfer.Properties);
            File.Delete(path);
            transfer.Finished = true;
        }
        await _outgoing.Writer.WriteAsync(new BatchFrame(FrameKind.AckEnd, frame.ChannelId, frame.Offset), token);
    }

    private string ResultPath(Guid id) => Path.Combine(_spool.FullName, $"{id}.json");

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

    private sealed class Transfer(string reference, FrameKind kind, JsonElement properties) : IDisposable
    {
        public string Reference { get; } = reference;
        public JsonElement Properties { get; } = properties;
        public FrameKind Kind { get; } = kind;
        public Stream? Payload { get; set; }
        public FileStream? Result { get; set; }
        public ulong Received { get; set; }
        public bool Finished { get; set; }
        public void Dispose()
        {
            Payload?.Dispose();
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

    private sealed class StreamingInput(NfrxBatchRunner batch, CancellationToken token) : HttpContent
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
