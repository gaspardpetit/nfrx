package jobs

import (
	"encoding/binary"
	"errors"
	"io"

	"github.com/google/uuid"
)

const (
	batchStreamMediaType = "application/vnd.nfrx.batch-transfer.v1"
	batchFrameHeader     = 29
	batchChunkSize       = 64 * 1024
)

type frameKind byte

const (
	frameOpenUpload frameKind = iota + 1
	frameOpenDownload
	frameData
	frameEnd
	frameAckData
	frameAckEnd
	frameCredit
	frameUploadDone
	frameError
	framePing
)

var errBatchFrame = errors.New("invalid batch transfer frame")

type batchFrame struct {
	kind   frameKind
	id     uuid.UUID
	offset uint64
	data   []byte
}

func readBatchFrame(r io.Reader) (batchFrame, error) {
	var header [batchFrameHeader]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return batchFrame{}, err
	}
	length := binary.BigEndian.Uint32(header[25:])
	if length > batchChunkSize {
		return batchFrame{}, errBatchFrame
	}
	frame := batchFrame{
		kind: frameKind(header[0]), id: uuid.UUID(header[1:17]),
		offset: binary.BigEndian.Uint64(header[17:25]),
	}
	if length > 0 {
		frame.data = make([]byte, length)
		if _, err := io.ReadFull(r, frame.data); err != nil {
			return batchFrame{}, io.ErrUnexpectedEOF
		}
	}
	return frame, nil
}

func writeBatchFrame(w io.Writer, frame batchFrame) error {
	var header [batchFrameHeader]byte
	header[0] = byte(frame.kind)
	copy(header[1:17], frame.id[:])
	binary.BigEndian.PutUint64(header[17:25], frame.offset)
	binary.BigEndian.PutUint32(header[25:], uint32(len(frame.data)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	if len(frame.data) > 0 {
		_, err := w.Write(frame.data)
		return err
	}
	return nil
}
