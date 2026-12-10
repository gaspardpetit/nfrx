using System.Text;

string[] methods = ["detect", "mask", "replace", "remove", "hash", "shift_dates"];
var method = args.Length > 1 ? args[1] : "detect";
if (args.Length is < 1 or > 3 || !methods.Contains(method)
    || (args.Length == 3 && string.IsNullOrWhiteSpace(args[2])))
{
    Console.Error.WriteLine("Usage: example-nfrx-privacy-filter <text-file> [detect|mask|replace|remove|hash|shift_dates] [language]");
    return 2;
}

var metadata = new Dictionary<string, object> { ["method"] = method };
if (args.Length == 3)
{
    metadata["language"] = args[2];
}

try
{
    const int maxBytes = 1024 * 1024;
    var encoding = new UTF8Encoding(false, true);
    if (new FileInfo(args[0]).Length > maxBytes)
    {
        Console.Error.WriteLine("The privacy worker accepts at most 1 MiB of UTF-8 input.");
        return 2;
    }
    var text = await File.ReadAllTextAsync(args[0], encoding);
    var payload = encoding.GetBytes(text);
    if (payload.Length > maxBytes)
    {
        Console.Error.WriteLine("The privacy worker accepts at most 1 MiB of UTF-8 input.");
        return 2;
    }
    return await JobSample.RunAsync("private.filter", metadata, payload, "text/plain; charset=utf-8", 120);
}
catch (Exception error) when (error is IOException or UnauthorizedAccessException or DecoderFallbackException)
{
    Console.Error.WriteLine("Could not read the input as UTF-8 text.");
    return 2;
}
