using System;
using System.Collections.Generic;
using System.IO;
using System.Net.Http;
using System.Net.Http.Headers;
using System.Text;
using System.Text.Json;
using System.Text.Json.Serialization;
using System.Threading;
using System.Threading.Tasks;

namespace NfrxSdk;

public sealed class NfrxJobsClient
{
    private readonly string _baseUrl;
    private readonly string? _apiKey;
    private readonly HttpClient _http;

    public NfrxJobsClient(string baseUrl, string? apiKey, HttpClient httpClient)
    {
        _baseUrl = baseUrl.TrimEnd('/');
        _apiKey = apiKey;
        _http = httpClient;
    }

    public async Task<JobCreateResponse> CreateJobAsync(
        string jobType,
        Dictionary<string, object>? metadata,
        string? workerId = null,
        string? workerGroup = null)
    {
        var payload = new Dictionary<string, object>
        {
            { "type", jobType },
            { "metadata", metadata ?? new Dictionary<string, object>() }
        };
        if (!string.IsNullOrWhiteSpace(workerId))
        {
            payload["worker_id"] = workerId;
        }
        if (!string.IsNullOrWhiteSpace(workerGroup))
        {
            payload["worker_group"] = workerGroup;
        }
        using var req = new HttpRequestMessage(HttpMethod.Post, _baseUrl + "/api/jobs");
        AddAuth(req);
        req.Content = new StringContent(JsonSerializer.Serialize(payload), Encoding.UTF8, "application/json");
        using var resp = await _http.SendAsync(req).ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();
        var json = await resp.Content.ReadAsStringAsync().ConfigureAwait(false);
        return JsonSerializer.Deserialize<JobCreateResponse>(json, JsonOptions.Default)
               ?? throw new InvalidOperationException("Invalid create job response");
    }

    public async Task<Dictionary<string, JsonElement>> GetJobAsync(string jobId)
    {
        using var req = new HttpRequestMessage(HttpMethod.Get, _baseUrl + $"/api/jobs/{jobId}");
        AddAuth(req);
        using var resp = await _http.SendAsync(req).ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();
        var json = await resp.Content.ReadAsStringAsync().ConfigureAwait(false);
        return DeserializeData(json);
    }

    public async Task CancelJobAsync(string jobId)
    {
        using var req = new HttpRequestMessage(HttpMethod.Post, _baseUrl + $"/api/jobs/{jobId}/cancel");
        AddAuth(req);
        using var resp = await _http.SendAsync(req).ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();
    }

    public IAsyncEnumerable<(string Type, Dictionary<string, JsonElement> Data)> StreamEventsAsync(
        string jobId, CancellationToken cancellationToken)
        => ReadEventsAsync($"/api/jobs/{jobId}/events", cancellationToken);

    public IAsyncEnumerable<(string Type, Dictionary<string, JsonElement> Data)> StreamBatchEventsAsync(
        string batchId, CancellationToken cancellationToken)
        => ReadEventsAsync($"/api/jobs/batches/{batchId}/events", cancellationToken, TimeSpan.FromSeconds(25));

    public async Task<string> CreateBatchAsync(IReadOnlyList<NfrxBatchJob> jobs, int maxActiveJobs,
        Guid idempotencyKey, CancellationToken cancellationToken)
    {
        using var req = new HttpRequestMessage(HttpMethod.Post, _baseUrl + "/api/jobs/batches");
        AddAuth(req);
        req.Headers.Add("Idempotency-Key", idempotencyKey.ToString());
        req.Content = new StringContent(JsonSerializer.Serialize(new { jobs, max_active_jobs = maxActiveJobs }),
            Encoding.UTF8, "application/json");
        using var response = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        response.EnsureSuccessStatusCode();
        using var document = JsonDocument.Parse(await response.Content.ReadAsStringAsync(cancellationToken).ConfigureAwait(false));
        return document.RootElement.GetProperty("batch_id").GetString()
            ?? throw new JsonException("Missing batch ID");
    }

    public async Task CancelBatchAsync(string batchId, CancellationToken cancellationToken)
    {
        using var req = new HttpRequestMessage(HttpMethod.Post, _baseUrl + $"/api/jobs/batches/{batchId}/cancel");
        AddAuth(req);
        using var response = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        response.EnsureSuccessStatusCode();
    }

    public const string BatchTransferMediaType = "application/vnd.nfrx.batch-transfer.v1";

    public async Task<HttpResponseMessage> ReadBatchOutputAsync(string batchId, Guid streamId, CancellationToken cancellationToken)
    {
        using var req = new HttpRequestMessage(HttpMethod.Get,
            _baseUrl + $"/api/jobs/batches/{batchId}/output?stream_id={streamId}");
        AddAuth(req);
        req.Headers.Accept.Add(new MediaTypeWithQualityHeaderValue(BatchTransferMediaType));
        var response = await _http.SendAsync(req, HttpCompletionOption.ResponseHeadersRead, cancellationToken).ConfigureAwait(false);
        if (response.IsSuccessStatusCode)
        {
            return response;
        }
        var status = response.StatusCode;
        response.Dispose();
        throw new HttpRequestException($"Batch output returned {(int)status}.", null, status);
    }

    public async Task WriteBatchInputAsync(string batchId, Guid streamId, HttpContent content, CancellationToken cancellationToken)
    {
        using var req = new HttpRequestMessage(HttpMethod.Post,
            _baseUrl + $"/api/jobs/batches/{batchId}/input?stream_id={streamId}");
        AddAuth(req);
        content.Headers.ContentType = new MediaTypeHeaderValue(BatchTransferMediaType);
        req.Content = content;
        using var response = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        response.EnsureSuccessStatusCode();
    }

    private async IAsyncEnumerable<(string Type, Dictionary<string, JsonElement> Data)> ReadEventsAsync(
        string path, [System.Runtime.CompilerServices.EnumeratorCancellation] CancellationToken cancellationToken,
        TimeSpan? idleTimeout = null)
    {
        using var idle = idleTimeout.HasValue ? CancellationTokenSource.CreateLinkedTokenSource(cancellationToken) : null;
        if (idleTimeout is { } connectTimeout)
        {
            idle!.CancelAfter(connectTimeout);
        }
        var readToken = idle?.Token ?? cancellationToken;
        using var req = new HttpRequestMessage(HttpMethod.Get, _baseUrl + path);
        AddAuth(req);
        req.Headers.Accept.Add(new MediaTypeWithQualityHeaderValue("text/event-stream"));
        using var resp = await _http.SendAsync(req, HttpCompletionOption.ResponseHeadersRead, readToken)
            .ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();

        await using var stream = await resp.Content.ReadAsStreamAsync(readToken).ConfigureAwait(false);
        using var reader = new StreamReader(stream);

        string? eventType = null;
        var dataLines = new List<string>();

        while (!cancellationToken.IsCancellationRequested)
        {
            if (idleTimeout is { } lineTimeout)
            {
                idle!.CancelAfter(lineTimeout);
            }
            var line = await reader.ReadLineAsync(readToken).ConfigureAwait(false);
            if (line == null)
            {
                break;
            }
            if (line.Length == 0)
            {
                if (dataLines.Count > 0)
                {
                    var data = string.Join("\n", dataLines);
                    var payload = DeserializeData(data);
                    yield return (eventType ?? "message", payload);
                }
                eventType = null;
                dataLines.Clear();
                continue;
            }
            if (line.StartsWith(":", StringComparison.Ordinal))
            {
                continue;
            }
            if (line.StartsWith("event:", StringComparison.OrdinalIgnoreCase))
            {
                eventType = line.Substring(6).Trim();
                continue;
            }
            if (line.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
            {
                dataLines.Add(line.Substring(5).TrimStart());
            }
        }
    }

    private void AddAuth(HttpRequestMessage req)
    {
        if (!string.IsNullOrWhiteSpace(_apiKey))
        {
            req.Headers.Authorization = new AuthenticationHeaderValue("Bearer", _apiKey);
        }
    }

    internal static Dictionary<string, JsonElement> DeserializeData(string data)
    {
        try
        {
            return JsonSerializer.Deserialize<Dictionary<string, JsonElement>>(data, JsonOptions.Default)
                   ?? new Dictionary<string, JsonElement>();
        }
        catch
        {
            return new Dictionary<string, JsonElement>
            {
                { "raw", JsonDocument.Parse("\"" + data + "\"").RootElement }
            };
        }
    }
}

public sealed class NfrxJobsRunner : IDisposable
{
    private readonly NfrxJobsClient _jobs;
    private readonly NfrxTransferClient _transfer;
    private readonly HttpClient _http;
    private readonly bool _ownsHttp;

    public NfrxJobsRunner(string baseUrl, string? apiKey, int timeoutSeconds, HttpClient? httpClient = null)
    {
        _http = httpClient ?? new HttpClient();
        _ownsHttp = httpClient == null;
        _jobs = new NfrxJobsClient(baseUrl, apiKey, _http);
        _transfer = new NfrxTransferClient(baseUrl, apiKey, _http);
        TimeoutSeconds = timeoutSeconds;
    }

    public int TimeoutSeconds { get; set; }

    public async Task<JobSession> CreateJobSessionAsync(
        string jobType,
        Dictionary<string, object>? metadata,
        string? workerId,
        string? workerGroup,
        PayloadProvider payloadProvider,
        ResultConsumer resultConsumer)
    {
        var created = await _jobs.CreateJobAsync(jobType, metadata, workerId, workerGroup);
        return new JobSession(created.JobId, payloadProvider, resultConsumer);
    }

    public async Task RunSessionAsync(JobSession session, StatusHandler? onStatus, int? timeoutSeconds = null)
    {
        var timeout = timeoutSeconds ?? TimeoutSeconds;
        using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(timeout));
        var transferred = new HashSet<string>(StringComparer.Ordinal);
        var initial = true;
        await foreach (var (type, data) in _jobs.StreamEventsAsync(session.JobId, cts.Token))
        {
            if (type == "status")
            {
                if (onStatus != null)
                {
                    await onStatus(data);
                }
                if (IsTerminal(data))
                {
                    return;
                }
                if (initial)
                {
                    initial = false;
                    // Fetch after subscribing, so channels opened during subscription are visible.
                    var current = await _jobs.GetJobAsync(session.JobId);
                    if (!IsTerminal(current))
                    {
                        await TransferExistingAsync("payload", "payloads");
                        await TransferExistingAsync("result", "results");
                    }

                    async Task TransferExistingAsync(string kind, string field)
                    {
                        if (!current.TryGetValue(field, out var channels) || channels.ValueKind != JsonValueKind.Object)
                        {
                            return;
                        }
                        foreach (var entry in channels.EnumerateObject())
                        {
                            var channel = JsonSerializer.Deserialize<Dictionary<string, JsonElement>>(entry.Value)!;
                            channel["key"] = JsonSerializer.SerializeToElement(entry.Name);
                            await TransferAsync(kind, channel);
                        }
                    }
                }
            }
            else if (type is "payload" or "result")
            {
                await TransferAsync(type, data);
            }
        }

        async Task TransferAsync(string kind, Dictionary<string, JsonElement> data)
        {
            if (!transferred.Add(GetChannel(data)))
            {
                return;
            }
            if (kind == "payload")
            {
                await HandlePayload(session, data);
            }
            else
            {
                await HandleResult(session, data);
            }
        }
    }

    public async Task<Dictionary<string, JsonElement>> GetJobAsync(string jobId)
    {
        return await _jobs.GetJobAsync(jobId);
    }

    private async Task HandlePayload(JobSession session, Dictionary<string, JsonElement> payload)
    {
        var key = payload.TryGetValue("key", out var k) ? k.GetString() ?? "payload" : "payload";
        var provided = await session.PayloadProvider(key, payload);
        if (provided == null)
        {
            return;
        }
        var (data, contentType) = provided.Value;
        var channel = GetChannel(payload);
        await _transfer.UploadAsync(channel, data, contentType);
    }

    private async Task HandleResult(JobSession session, Dictionary<string, JsonElement> payload)
    {
        var key = payload.TryGetValue("key", out var k) ? k.GetString() ?? "result" : "result";
        var channel = GetChannel(payload);
        var data = await _transfer.DownloadAsync(channel);
        await session.ResultConsumer(key, data, payload);
    }

    private static string GetChannel(Dictionary<string, JsonElement> payload)
    {
        if (payload.TryGetValue("channel_id", out var id))
        {
            var channelId = id.GetString();
            if (!string.IsNullOrWhiteSpace(channelId))
            {
                return channelId;
            }
        }
        if (payload.TryGetValue("url", out var url))
        {
            var channelUrl = url.GetString();
            if (!string.IsNullOrWhiteSpace(channelUrl))
            {
                return channelUrl;
            }
        }
        throw new InvalidOperationException("Missing transfer channel info");
    }

    private static bool IsTerminal(Dictionary<string, JsonElement> payload)
    {
        if (!payload.TryGetValue("status", out var status))
        {
            return false;
        }
        var value = status.GetString();
        return value == "completed" || value == "failed" || value == "canceled";
    }

    public void Dispose()
    {
        if (_ownsHttp)
        {
            _http.Dispose();
        }
    }
}

public sealed class NfrxJobsWorker : IDisposable
{
    private readonly string _baseUrl;
    private readonly string? _clientKey;
    private readonly HttpClient _http;
    private readonly bool _ownsHttp;

    public NfrxJobsWorker(string baseUrl, string? clientKey, HttpClient? httpClient = null)
    {
        _baseUrl = baseUrl.TrimEnd('/');
        _clientKey = clientKey;
        _http = httpClient ?? new HttpClient();
        _ownsHttp = httpClient == null;
    }

    public async Task<JobClaimResponse?> ClaimJobAsync(
        List<string>? types,
        int maxWaitSeconds,
        string? workerId = null,
        string? workerGroup = null,
        CancellationToken cancellationToken = default)
    {
        var payload = new Dictionary<string, object>();
        if (types != null && types.Count > 0)
        {
            payload["types"] = types;
        }
        payload["max_wait_seconds"] = maxWaitSeconds;
        if (!string.IsNullOrWhiteSpace(workerId))
        {
            payload["worker_id"] = workerId;
        }
        if (!string.IsNullOrWhiteSpace(workerGroup))
        {
            payload["worker_group"] = workerGroup;
        }
        using var req = new HttpRequestMessage(HttpMethod.Post, _baseUrl + "/api/jobs/claim");
        AddAuth(req);
        req.Content = new StringContent(JsonSerializer.Serialize(payload), Encoding.UTF8, "application/json");
        using var resp = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        if (resp.StatusCode == System.Net.HttpStatusCode.NoContent)
        {
            return null;
        }
        resp.EnsureSuccessStatusCode();
        var json = await resp.Content.ReadAsStringAsync(cancellationToken).ConfigureAwait(false);
        return JsonSerializer.Deserialize<JobClaimResponse>(json, JsonOptions.Default)
               ?? throw new InvalidOperationException("Invalid claim response");
    }

    public async Task<TransferRequestResponse> RequestPayloadChannelAsync(
        string jobId,
        string? key,
        Dictionary<string, object>? properties = null,
        CancellationToken cancellationToken = default)
    {
        using var req = new HttpRequestMessage(HttpMethod.Post, _baseUrl + $"/api/jobs/{jobId}/payload");
        AddAuth(req);
        if (key != null || properties != null)
        {
            req.Content = new StringContent(
                JsonSerializer.Serialize(new TransferRequest { Key = key, Properties = properties }),
                Encoding.UTF8,
                "application/json");
        }
        using var resp = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();
        var json = await resp.Content.ReadAsStringAsync(cancellationToken).ConfigureAwait(false);
        return JsonSerializer.Deserialize<TransferRequestResponse>(json, JsonOptions.Default)
               ?? throw new InvalidOperationException("Invalid payload response");
    }

    public async Task<TransferRequestResponse> RequestResultChannelAsync(
        string jobId,
        string? key,
        Dictionary<string, object>? properties = null,
        CancellationToken cancellationToken = default)
    {
        using var req = new HttpRequestMessage(HttpMethod.Post, _baseUrl + $"/api/jobs/{jobId}/result");
        AddAuth(req);
        if (key != null || properties != null)
        {
            req.Content = new StringContent(
                JsonSerializer.Serialize(new TransferRequest { Key = key, Properties = properties }),
                Encoding.UTF8,
                "application/json");
        }
        using var resp = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();
        var json = await resp.Content.ReadAsStringAsync(cancellationToken).ConfigureAwait(false);
        return JsonSerializer.Deserialize<TransferRequestResponse>(json, JsonOptions.Default)
               ?? throw new InvalidOperationException("Invalid result response");
    }

    public async Task UpdateStatusAsync(
        string jobId,
        string state,
        Dictionary<string, object>? progress = null,
        JobError? error = null,
        CancellationToken cancellationToken = default)
    {
        var body = new Dictionary<string, object> { { "state", state } };
        if (progress != null)
        {
            body["progress"] = progress;
        }
        if (error != null)
        {
            body["error"] = error;
        }
        using var req = new HttpRequestMessage(HttpMethod.Post, _baseUrl + $"/api/jobs/{jobId}/status");
        AddAuth(req);
        req.Content = new StringContent(JsonSerializer.Serialize(body), Encoding.UTF8, "application/json");
        using var resp = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();
    }

    public async Task<byte[]> ReadPayloadAsync(string urlPathOrId, CancellationToken cancellationToken = default)
    {
        using var req = new HttpRequestMessage(HttpMethod.Get, ResolveUrl(urlPathOrId));
        AddAuth(req);
        using var resp = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();
        return await resp.Content.ReadAsByteArrayAsync(cancellationToken).ConfigureAwait(false);
    }

    public async Task WriteResultAsync(string urlPathOrId, byte[] data, string? contentType = null, CancellationToken cancellationToken = default)
    {
        using var req = new HttpRequestMessage(HttpMethod.Post, ResolveUrl(urlPathOrId));
        AddAuth(req);
        req.Content = new ByteArrayContent(data);
        if (!string.IsNullOrWhiteSpace(contentType))
        {
            req.Content.Headers.ContentType = MediaTypeHeaderValue.Parse(contentType);
        }
        using var resp = await _http.SendAsync(req, cancellationToken).ConfigureAwait(false);
        resp.EnsureSuccessStatusCode();
    }

    public async Task<bool> RunOnceAsync(
        Func<JobClaimResponse, byte[], Task<(byte[] Result, string? ErrorMessage)>> handler,
        List<string>? types,
        int maxWaitSeconds,
        string? workerId = null,
        string? workerGroup = null,
        Dictionary<string, object>? payloadProperties = null,
        Dictionary<string, object>? resultProperties = null,
        WorkerStatusHandler? onStatus = null,
        CancellationToken cancellationToken = default)
    {
        var job = await ClaimJobAsync(types, maxWaitSeconds, workerId, workerGroup, cancellationToken).ConfigureAwait(false);
        if (job == null)
        {
            return false;
        }
        var jobId = job.JobId;
        await UpdateStatusAsync(jobId, "claimed", cancellationToken: cancellationToken).ConfigureAwait(false);
        if (onStatus != null)
        {
            await onStatus("claimed", null).ConfigureAwait(false);
        }

        var payloadChannel = await RequestPayloadChannelAsync(jobId, null, payloadProperties, cancellationToken).ConfigureAwait(false);
        if (onStatus != null)
        {
            await onStatus("awaiting_payload", payloadChannel).ConfigureAwait(false);
        }
        var payload = await ReadPayloadAsync(payloadChannel.ReaderUrl ?? payloadChannel.ChannelId, cancellationToken)
            .ConfigureAwait(false);

        await UpdateStatusAsync(jobId, "running", cancellationToken: cancellationToken).ConfigureAwait(false);
        if (onStatus != null)
        {
            await onStatus("running", null).ConfigureAwait(false);
        }

        var (result, errorMessage) = await handler(job, payload).ConfigureAwait(false);
        if (!string.IsNullOrWhiteSpace(errorMessage))
        {
            var error = new JobError { Code = "handler_error", Message = errorMessage };
            await UpdateStatusAsync(jobId, "failed", error: error, cancellationToken: cancellationToken).ConfigureAwait(false);
            if (onStatus != null)
            {
                await onStatus("failed", error).ConfigureAwait(false);
            }
            return true;
        }

        var resultChannel = await RequestResultChannelAsync(jobId, null, resultProperties, cancellationToken).ConfigureAwait(false);
        if (onStatus != null)
        {
            await onStatus("awaiting_result", resultChannel).ConfigureAwait(false);
        }
        await WriteResultAsync(resultChannel.WriterUrl ?? resultChannel.ChannelId, result, "application/octet-stream", cancellationToken)
            .ConfigureAwait(false);

        await UpdateStatusAsync(jobId, "completed", cancellationToken: cancellationToken).ConfigureAwait(false);
        if (onStatus != null)
        {
            await onStatus("completed", null).ConfigureAwait(false);
        }
        return true;
    }

    private void AddAuth(HttpRequestMessage req)
    {
        if (!string.IsNullOrWhiteSpace(_clientKey))
        {
            req.Headers.Authorization = new AuthenticationHeaderValue("Bearer", _clientKey);
        }
    }

    private string ResolveUrl(string urlPathOrId)
    {
        if (urlPathOrId.StartsWith("http://", StringComparison.OrdinalIgnoreCase) ||
            urlPathOrId.StartsWith("https://", StringComparison.OrdinalIgnoreCase))
        {
            return urlPathOrId;
        }
        if (!urlPathOrId.Contains("/", StringComparison.Ordinal))
        {
            return $"{_baseUrl}/api/transfer/{urlPathOrId}";
        }
        return $"{_baseUrl}{urlPathOrId}";
    }

    public void Dispose()
    {
        if (_ownsHttp)
        {
            _http.Dispose();
        }
    }
}

public sealed class JobCreateResponse
{
    [JsonPropertyName("job_id")]
    public string JobId { get; set; } = string.Empty;
    public string Status { get; set; } = string.Empty;
}

public sealed class JobClaimResponse
{
    [JsonPropertyName("claimed_worker_group")]
    public string? ClaimedWorkerGroup { get; set; }
    [JsonPropertyName("claimed_worker_id")]
    public string? ClaimedWorkerId { get; set; }
    [JsonPropertyName("job_id")]
    public string JobId { get; set; } = string.Empty;
    public string Type { get; set; } = string.Empty;
    public Dictionary<string, JsonElement>? Metadata { get; set; }
    [JsonPropertyName("worker_group")]
    public string? WorkerGroup { get; set; }
    [JsonPropertyName("worker_id")]
    public string? WorkerId { get; set; }
}

public sealed class TransferRequest
{
    public string? Key { get; set; }
    public Dictionary<string, object>? Properties { get; set; }
}

public sealed class TransferRequestResponse
{
    public string? Key { get; set; }
    public Dictionary<string, JsonElement>? Properties { get; set; }
    [JsonPropertyName("channel_id")]
    public string ChannelId { get; set; } = string.Empty;
    [JsonPropertyName("reader_url")]
    public string? ReaderUrl { get; set; }
    [JsonPropertyName("writer_url")]
    public string? WriterUrl { get; set; }
    [JsonPropertyName("expires_at")]
    public string ExpiresAt { get; set; } = string.Empty;
}

public sealed class JobError
{
    public string Code { get; set; } = string.Empty;
    public string Message { get; set; } = string.Empty;
}

public sealed class JobSession
{
    public string JobId { get; }
    public PayloadProvider PayloadProvider { get; }
    public ResultConsumer ResultConsumer { get; }

    public JobSession(string jobId, PayloadProvider payloadProvider, ResultConsumer resultConsumer)
    {
        JobId = jobId;
        PayloadProvider = payloadProvider;
        ResultConsumer = resultConsumer;
    }
}

public sealed record NfrxBatchJob(
    [property: JsonPropertyName("client_reference")] string ClientReference,
    [property: JsonPropertyName("type")] string Type,
    [property: JsonPropertyName("metadata")] Dictionary<string, object> Metadata);

public delegate Task<(byte[] Data, string? ContentType)?> PayloadProvider(string key, Dictionary<string, JsonElement> payload);
public delegate Task ResultConsumer(string key, byte[] data, Dictionary<string, JsonElement> payload);
public delegate Task StatusHandler(Dictionary<string, JsonElement> status);
public delegate Task WorkerStatusHandler(string state, object? info);
