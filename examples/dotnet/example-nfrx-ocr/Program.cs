using System.Globalization;
using System.Net.Http.Headers;
using PdfSharp.Pdf;
using PdfSharp.Pdf.IO;

var hasPages = args.Length > 0 && args[0] == "--pages";
var paths = hasPages ? args.Skip(2).ToArray() : args;
var mediaTypes = paths.Select(path => Path.GetExtension(path).ToLowerInvariant() switch
{
    ".pdf" => "application/pdf",
    ".png" => "image/png",
    ".jpg" or ".jpeg" => "image/jpeg",
    ".webp" => "image/webp",
    _ => "",
}).ToArray();
var pdf = mediaTypes.Length == 1 && mediaTypes[0] == "application/pdf";
if (paths.Length is < 1 or > 1000 || mediaTypes.Contains("")
    || (!pdf && (hasPages || mediaTypes.Contains("application/pdf"))))
{
    Console.Error.WriteLine("Usage: example-nfrx-ocr [--pages 0,2,4] <document.pdf> OR example-nfrx-ocr <image> [image ...]");
    return 2;
}

var pages = new List<int>();
if (hasPages)
{
    foreach (var part in args[1].Split(','))
    {
        if (!int.TryParse(part, NumberStyles.None, CultureInfo.InvariantCulture, out var page))
        {
            Console.Error.WriteLine("Pages must be a comma-separated list of zero-based page indices.");
            return 2;
        }
        pages.Add(page);
    }
    if (pages.Count > 1000)
    {
        Console.Error.WriteLine("Select at most 1,000 PDF pages per job.");
        return 2;
    }
    if (pages.Distinct().Count() != pages.Count)
    {
        Console.Error.WriteLine("Select each original page at most once.");
        return 2;
    }
}

try
{
    const long maxBytes = 50_000_000;
    var sizes = paths.Select(path => new FileInfo(path).Length).ToArray();
    if (sizes.Any(size => size <= 0) || (!hasPages && (sizes.Any(size => size > maxBytes) || sizes.Sum() > maxBytes)))
    {
        Console.Error.WriteLine("Inputs must be nonempty and fit within the 50 MB OCR payload limit.");
        return 2;
    }

    byte[] payload;
    string contentType;
    if (hasPages)
    {
        using var source = PdfReader.Open(paths[0], PdfDocumentOpenMode.Import);
        if (pages.Any(page => page >= source.PageCount))
        {
            Console.Error.WriteLine($"The source PDF has {source.PageCount} pages. Select a page index within that range.");
            return 2;
        }

        using var selected = new PdfDocument();
        foreach (var page in pages)
        {
            selected.AddPage(source.Pages[page]);
        }
        using var buffer = new MemoryStream();
        selected.Save(buffer, closeStream: false);
        payload = buffer.ToArray();
        contentType = "application/pdf";
    }
    else if (paths.Length == 1)
    {
        payload = await File.ReadAllBytesAsync(paths[0]);
        contentType = mediaTypes[0];
    }
    else
    {
        using var multipart = new MultipartContent("mixed");
        for (var index = 0; index < paths.Length; index++)
        {
            var image = new StreamContent(File.OpenRead(paths[index]));
            image.Headers.ContentType = new MediaTypeHeaderValue(mediaTypes[index]);
            multipart.Add(image);
        }
        payload = await multipart.ReadAsByteArrayAsync();
        contentType = multipart.Headers.ContentType!.ToString();
    }
    if (payload.Length > maxBytes)
    {
        Console.Error.WriteLine("The OCR payload exceeds 50 MB. Select fewer pages or images.");
        return 2;
    }

    var metadata = new Dictionary<string, object> { ["content_type"] = contentType };
    if (hasPages)
    {
        metadata["page_indices"] = pages;
    }
    return await JobSample.RunAsync("ocr.extract", metadata, payload, contentType, 900);
}
catch (Exception error) when (error is IOException or UnauthorizedAccessException)
{
    Console.Error.WriteLine("Could not read an OCR input file.");
    return 2;
}
catch (PdfReaderException)
{
    Console.Error.WriteLine("Could not import the source PDF. Check that it is valid and does not require a password.");
    return 2;
}
