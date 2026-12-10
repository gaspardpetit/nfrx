using System.Text.Json;
using NfrxSdk;

internal static class JobSample
{
    public static async Task<int> RunAsync(string jobType, Dictionary<string, object> metadata,
        byte[] payload, string contentType, int timeoutSeconds)
    {
        try
        {
            var baseUrl = Environment.GetEnvironmentVariable("NFRX_BASE_URL") ?? "http://localhost:8080";
            var apiKey = Environment.GetEnvironmentVariable("NFRX_API_KEY");
            using var runner = new NfrxJobsRunner(baseUrl, apiKey, timeoutSeconds);
            byte[]? result = null;
            var session = await runner.CreateJobSessionAsync(jobType, metadata, null, null,
                (_, _) => Task.FromResult<(byte[] Data, string? ContentType)?>((payload, contentType)),
                (_, data, _) =>
                {
                    result = data;
                    return Task.CompletedTask;
                });

            Console.Error.WriteLine($"Submitted {jobType} job {session.JobId}");
            await runner.RunSessionAsync(session, null);
            var view = await runner.GetJobAsync(session.JobId);
            var status = view.GetValueOrDefault("status").ToString();
            if (status != "completed" || result is null)
            {
                Console.Error.WriteLine($"Job {session.JobId} ended with status '{status}' or returned no result.");
                return 1;
            }
            using var json = JsonDocument.Parse(result);
            Console.WriteLine(json.RootElement.GetRawText());
            return 0;
        }
        catch (Exception error) when (error is HttpRequestException or OperationCanceledException
            or IOException or JsonException or InvalidOperationException)
        {
            Console.Error.WriteLine($"Job request failed: {error.GetType().Name}");
            return 1;
        }
    }
}
