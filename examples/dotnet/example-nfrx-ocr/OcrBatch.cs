using System.Globalization;
using System.Text.Json;
using NfrxSdk;
using PdfSharp.Pdf;

internal sealed class OcrBatch(NfrxJobsClient jobs, PdfDocument source) : IDisposable
{
    private const int MaxPageBytes = 50_000_000;
    private readonly Dictionary<int, string> _results = new();
    private readonly DirectoryInfo _spool = Directory.CreateTempSubdirectory("nfrx-ocr-");

    public async Task<bool> RunAsync(IReadOnlyList<int> pages, int window, long documentBytes, CancellationToken token)
    {
        var descriptors = pages.Select(page => new NfrxBatchJob(
            page.ToString(CultureInfo.InvariantCulture), "ocr.extract",
            new Dictionary<string, object> { ["content_type"] = "application/pdf", ["page_indices"] = new[] { page } })).ToArray();
        using var batch = new NfrxBatchRunner(jobs);
        var succeeded = await batch.RunAsync(descriptors, window, reference =>
            new MemoryStream(CopyPage(int.Parse(reference, CultureInfo.InvariantCulture)), writable: false),
            (reference, path, _) => SaveResult(reference, path),
            Console.Error.WriteLine, token);
        if (!succeeded || pages.Any(page => !_results.ContainsKey(page)))
        {
            return false;
        }
        WriteDocumentResult(pages, documentBytes);
        return true;
    }

    private void SaveResult(string reference, string path)
    {
        var page = int.Parse(reference, CultureInfo.InvariantCulture);
        using var document = ReadDocument(path);
        var pages = document.RootElement.GetProperty("pages");
        if (pages.GetArrayLength() != 1 || pages[0].GetProperty("index").GetInt32() != page)
        {
            throw new InvalidDataException($"Result does not match page {page + 1}.");
        }
        var destination = Path.Combine(_spool.FullName, $"{page}.json");
        File.Move(path, destination);
        _results.Add(page, destination);
    }

    public void Dispose() => _spool.Delete(recursive: true);

    private byte[] CopyPage(int page)
    {
        using var pdf = new PdfDocument();
        pdf.AddPage(source.Pages[page]);
        using var buffer = new MemoryStream();
        pdf.Save(buffer, closeStream: false);
        if (buffer.Length > MaxPageBytes)
        {
            throw new InvalidDataException($"Page {page + 1} exceeds the 50 MB OCR payload limit.");
        }
        return buffer.ToArray();
    }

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

}
