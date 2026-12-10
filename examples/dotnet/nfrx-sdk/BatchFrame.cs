using System.Buffers.Binary;

namespace NfrxSdk;

internal enum FrameKind : byte
{
    OpenUpload = 1,
    OpenDownload,
    Data,
    End,
    AckData,
    AckEnd,
    Credit,
    UploadDone,
    Error,
    Ping,
}

internal readonly record struct BatchFrame(
    FrameKind Kind, Guid ChannelId, ulong Offset = 0, ReadOnlyMemory<byte> Data = default)
{
    private const int HeaderSize = 29;
    public const int MaxChunkSize = 64 * 1024;

    public static async Task<BatchFrame> ReadAsync(Stream stream, CancellationToken cancellationToken)
    {
        var header = new byte[HeaderSize];
        await stream.ReadExactlyAsync(header, cancellationToken);
        var length = BinaryPrimitives.ReadUInt32BigEndian(header.AsSpan(25));
        if (length > MaxChunkSize)
        {
            throw new InvalidDataException("Oversized batch transfer frame.");
        }

        var data = new byte[length];
        await stream.ReadExactlyAsync(data, cancellationToken);
        return new BatchFrame((FrameKind)header[0], new Guid(header.AsSpan(1, 16), bigEndian: true),
            BinaryPrimitives.ReadUInt64BigEndian(header.AsSpan(17)), data);
    }

    public async Task WriteAsync(Stream stream, CancellationToken cancellationToken)
    {
        var header = new byte[HeaderSize];
        header[0] = (byte)Kind;
        ChannelId.TryWriteBytes(header.AsSpan(1), bigEndian: true, out _);
        BinaryPrimitives.WriteUInt64BigEndian(header.AsSpan(17), Offset);
        BinaryPrimitives.WriteUInt32BigEndian(header.AsSpan(25), (uint)Data.Length);
        await stream.WriteAsync(header, cancellationToken);
        await stream.WriteAsync(Data, cancellationToken);
        await stream.FlushAsync(cancellationToken);
    }
}
