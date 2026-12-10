using System.Globalization;
using System.Text.Json;
using NfrxSdk;

if (args.Length is < 2 or > 3 ||
    (args.Length == 3 && (!int.TryParse(args[2], out var requestedWindow) || requestedWindow is < 1 or > 64)))
{
    Console.Error.WriteLine("Usage: example-nfrx-inference-batch <manifest.jsonl> <output-dir> [window]");
    return 2;
}
var window = args.Length == 3 ? int.Parse(args[2], CultureInfo.InvariantCulture) : 4;
using var cancellation = new CancellationTokenSource();
ConsoleCancelEventHandler cancel = (_, e) => { e.Cancel = true; cancellation.Cancel(); };
Console.CancelKeyPress += cancel;
try
{
    var manifest = Path.GetFullPath(args[0]);
    var output = Directory.CreateDirectory(args[1]).FullName;
    var jobs = new List<NfrxBatchJob>();
    var inputs = new Dictionary<string, (string Path, int Index)>();
    foreach (var line in File.ReadLines(manifest).Where(line => !string.IsNullOrWhiteSpace(line)))
    {
        using var doc = JsonDocument.Parse(line);
        var item = doc.RootElement;
        var reference = item.GetProperty("custom_id").GetString()?.Trim() ?? "";
        var endpoint = item.GetProperty("url").GetString();
        var kind = endpoint switch
        {
            "/v1/chat/completions" => "completion.chat",
            "/v1/responses" => "completion.response",
            _ => throw new InvalidDataException("Unsupported inference endpoint.")
        };
        var model = item.GetProperty("model").GetString() ?? "";
        if (reference.Length == 0 || model.Length == 0 || jobs.Count == 1000)
        {
            throw new InvalidDataException("Supply 1 to 1,000 items with a custom_id and model.");
        }
        var payload = Path.GetFullPath(item.GetProperty("input_file").GetString()!, Path.GetDirectoryName(manifest)!);
        if (!File.Exists(payload) || !inputs.TryAdd(reference, (payload, jobs.Count + 1)))
        {
            throw new InvalidDataException($"Missing input file or duplicate custom_id for '{reference}'.");
        }
        var metadata = new Dictionary<string, object> { ["model"] = model };
        if (item.TryGetProperty("prompt_cache_key", out var cacheKey))
        {
            metadata["prompt_cache_key"] = cacheKey.GetString() ?? throw new InvalidDataException("Invalid cache key.");
        }
        jobs.Add(new NfrxBatchJob(reference, kind, metadata));
    }
    if (jobs.Count == 0) throw new InvalidDataException("The manifest is empty.");
    using var http = new HttpClient { Timeout = Timeout.InfiniteTimeSpan };
    using var batch = new NfrxBatchRunner(new NfrxJobsClient(
        Environment.GetEnvironmentVariable("NFRX_BASE_URL") ?? "http://localhost:8080",
        Environment.GetEnvironmentVariable("NFRX_API_KEY"), http));
    var succeeded = await batch.RunAsync(jobs, window, reference => File.OpenRead(inputs[reference].Path),
        (reference, path, properties) =>
        {
            var name = inputs[reference].Index.ToString("D4", CultureInfo.InvariantCulture) + ".json";
            File.Copy(path, Path.Combine(output, name));
            Console.WriteLine(JsonSerializer.Serialize(new { custom_id = reference, output_file = name, properties }));
        }, Console.Error.WriteLine, cancellation.Token);
    return succeeded ? 0 : 1;
}
catch (Exception error) when (error is HttpRequestException or IOException or JsonException or
    OperationCanceledException or InvalidOperationException or ArgumentException or KeyNotFoundException)
{
    Console.Error.WriteLine(error.Message);
    return 1;
}
finally
{
    Console.CancelKeyPress -= cancel;
}
