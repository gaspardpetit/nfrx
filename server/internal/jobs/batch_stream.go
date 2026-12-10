package jobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const (
	batchStreamGrace        = time.Minute
	maxActiveBatchTransfers = 2 * maxBatchWindow
	maxBatchTransfers       = 8 * maxBatchItems
)

var errBatchTransferTimeout = errors.New("batch transfer idle timeout")

// batchStreams survives disconnection of either HTTP request. Each active
// transfer retains at most one chunk that the other side has not consumed.
type batchStreams struct {
	id     uuid.UUID
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	input     bool
	output    bool
	idle      *time.Timer
	active    int
	revision  uint64
	pong      uint64
	pongRev   uint64
	changed   chan struct{}
	transfers map[uuid.UUID]*batchTransfer
}

// Mutable fields are protected by the stream's lock.
type batchTransfer struct {
	id             uuid.UUID
	kind           frameKind
	offset         uint64
	revision       uint64
	outbound       batchFrame
	uploadAccepted frameKind
	endAcked       bool
	input          chan batchFrame
	ack            chan struct{}
}

func (s *batchStreams) attach(input bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || (input && s.input) || (!input && s.output) {
		return false
	}
	if input {
		s.input = true
	} else {
		s.output = true
	}
	if s.input && s.output {
		if s.idle != nil {
			s.idle.Stop()
			s.idle = nil
		}
	} else {
		s.armIdleLocked()
	}
	return true
}

func (s *batchStreams) detach(input bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if input {
		s.input = false
	} else {
		s.output = false
	}
	s.armIdleLocked()
}

func (s *batchStreams) armIdleLocked() {
	if s.idle != nil || s.ctx.Err() != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(batchStreamGrace, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.idle == timer && (!s.input || !s.output) {
			s.idle = nil
			s.cancel()
		}
	})
	s.idle = timer
}

func (s *batchStreams) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	s.cancel()
}

func (r *Registry) attachBatchStream(w http.ResponseWriter, req *http.Request, input bool) (*jobBatch, *batchStreams) {
	id, err := uuid.Parse(req.URL.Query().Get("stream_id"))
	if err != nil || id == uuid.Nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_stream_id"})
		return nil, nil
	}
	r.mu.Lock()
	batch := r.batches[chi.URLParam(req, "batch_id")]
	if batch == nil {
		r.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		return nil, nil
	}
	stream := batch.streams
	if stream != nil && stream.id == id && stream.ctx.Err() != nil {
		r.mu.Unlock()
		writeJSON(w, http.StatusGone, map[string]string{"error": "stream_expired"})
		return nil, nil
	}
	if stream == nil || stream.ctx.Err() != nil {
		if isTerminalStatus(batch.status()) {
			r.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]string{"error": "batch_finished"})
			return nil, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		stream = &batchStreams{id: id, ctx: ctx, cancel: cancel,
			changed: make(chan struct{}), transfers: make(map[uuid.UUID]*batchTransfer)}
		batch.streams = stream
	}
	attached := stream.id == id && stream.attach(input)
	r.mu.Unlock()
	if !attached {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "stream_in_use"})
		return nil, nil
	}
	return batch, stream
}

func (r *Registry) handleBatchInput(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("Content-Type") != batchStreamMediaType {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "invalid_content_type"})
		return
	}
	control := http.NewResponseController(w)
	// Avoid draining a live request body before reporting a protocol error.
	_ = control.EnableFullDuplex()
	batch, stream := r.attachBatchStream(w, req, true)
	if stream == nil {
		return
	}
	defer stream.detach(true)
	unblocked := make(chan struct{})
	stop := context.AfterFunc(stream.ctx, func() {
		_ = control.SetReadDeadline(time.Now())
		close(unblocked)
	})
	defer func() {
		if !stop() {
			<-unblocked
		}
	}()
	for {
		frame, err := readBatchFrame(req.Body)
		if stream.ctx.Err() != nil {
			writeJSON(w, http.StatusGone, map[string]string{"error": "stream_expired"})
			return
		}
		if errors.Is(err, io.EOF) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err != nil || !r.processBatchFrame(batch, stream, frame) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_transfer_frame"})
			return
		}
	}
}

func (r *Registry) handleBatchOutput(w http.ResponseWriter, req *http.Request) {
	_, stream := r.attachBatchStream(w, req, false)
	if stream == nil {
		return
	}
	defer stream.detach(false)
	w.Header().Set("Content-Type", batchStreamMediaType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	control := http.NewResponseController(w)
	if err := control.Flush(); err != nil {
		return
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	seen := make(map[uuid.UUID]uint64)
	var seenPong uint64
	write := func(frame batchFrame) error {
		_ = control.SetWriteDeadline(time.Now().Add(batchStreamGrace))
		if err := writeBatchFrame(w, frame); err != nil {
			return err
		}
		return control.Flush()
	}
	for stream.ctx.Err() == nil && req.Context().Err() == nil {
		stream.mu.Lock()
		changed := stream.changed
		frames := make([]batchFrame, 0, stream.active)
		if stream.pongRev > seenPong {
			seenPong = stream.pongRev
			frames = append(frames, batchFrame{kind: framePing, offset: stream.pong})
		}
		for id, item := range stream.transfers {
			if item.outbound.kind != 0 && item.revision > seen[id] {
				seen[id] = item.revision
				frames = append(frames, item.outbound)
			}
		}
		stream.mu.Unlock()
		for _, frame := range frames {
			if stream.ctx.Err() != nil || write(frame) != nil {
				return
			}
		}
		select {
		case <-stream.ctx.Done():
			return
		case <-req.Context().Done():
			return
		case <-changed:
		case <-ticker.C:
			if write(batchFrame{kind: framePing}) != nil {
				return
			}
		}
	}
}

func (r *Registry) processBatchFrame(batch *jobBatch, stream *batchStreams, frame batchFrame) bool {
	if frame.kind == framePing {
		if frame.id != uuid.Nil || len(frame.data) != 0 {
			return false
		}
		if frame.offset != 0 {
			stream.mu.Lock()
			stream.pong = frame.offset
			stream.pongRev = stream.signalLocked()
			stream.mu.Unlock()
		}
		return true
	}
	if frame.id == uuid.Nil || (frame.kind != frameData && len(frame.data) != 0) {
		return false
	}
	switch frame.kind {
	case frameOpenUpload, frameOpenDownload:
		return frame.offset == 0 && r.openBatchTransfer(batch, stream, frame)
	case frameData, frameEnd, frameAckData, frameAckEnd:
		return stream.consumeFrame(frame)
	default:
		return false
	}
}

func (r *Registry) batchOwnsChannel(batch *jobBatch, id string, kind frameKind) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range batch.items[:batch.next] {
		job := r.jobs[item.jobID]
		if job == nil || isTerminalStatus(job.Status) {
			continue
		}
		channels := job.Results
		if kind == frameOpenUpload {
			channels = job.Payloads
		}
		for _, info := range channels {
			if info.ChannelID == id {
				return true
			}
		}
	}
	return false
}

func (r *Registry) openBatchTransfer(batch *jobBatch, stream *batchStreams, frame batchFrame) bool {
	// A repeated open after reconnect uses the original transfer, including
	// completed channels that are no longer present in the transfer registry.
	stream.mu.Lock()
	if previous := stream.transfers[frame.id]; previous != nil {
		sameKind := previous.kind == frame.kind
		if sameKind && previous.outbound.kind != 0 {
			frame := previous.outbound
			stream.publishLocked(previous, frame.kind, frame.offset, frame.data)
		}
		stream.mu.Unlock()
		return sameKind
	}
	stream.mu.Unlock()
	if !r.batchOwnsChannel(batch, frame.id.String(), frame.kind) {
		return false
	}

	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.ctx.Err() != nil || stream.active >= maxActiveBatchTransfers || len(stream.transfers) >= maxBatchTransfers {
		return false
	}
	item := &batchTransfer{id: frame.id, kind: frame.kind, input: make(chan batchFrame, 1), ack: make(chan struct{}, 1)}
	stream.transfers[item.id] = item
	stream.active++
	go r.runBatchTransfer(stream, item)
	return true
}

func (r *Registry) runBatchTransfer(stream *batchStreams, item *batchTransfer) {
	var err error
	if item.kind == frameOpenUpload {
		err = r.transfer.Send(stream.ctx, item.id.String(), &batchUploadReader{stream: stream, item: item})
	} else {
		writer := &batchDownloadWriter{stream: stream, item: item}
		err = r.transfer.Receive(stream.ctx, item.id.String(), writer, writer.finish)
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	stream.active--
	if err != nil {
		stream.publishLocked(item, frameError, item.offset, []byte("transfer_failed"))
	} else if item.kind == frameOpenUpload {
		stream.publishLocked(item, frameUploadDone, item.offset, nil)
	}
}

func (s *batchStreams) publishLocked(item *batchTransfer, kind frameKind, offset uint64, data []byte) {
	item.revision = s.signalLocked()
	item.outbound = batchFrame{kind: kind, id: item.id, offset: offset, data: data}
}

func (s *batchStreams) signalLocked() uint64 {
	s.revision++
	close(s.changed)
	s.changed = make(chan struct{})
	return s.revision
}

func (s *batchStreams) consumeFrame(frame batchFrame) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.transfers[frame.id]
	if item == nil {
		return false
	}
	if frame.kind == frameData || frame.kind == frameEnd {
		return item.kind == frameOpenUpload && item.acceptUpload(frame)
	}
	return item.kind == frameOpenDownload && item.acceptAck(frame)
}

func (item *batchTransfer) acceptUpload(frame batchFrame) bool {
	if frame.kind == frameData && len(frame.data) == 0 {
		return false
	}
	if frame.offset < item.offset {
		return true // This chunk was already consumed.
	}
	if frame.offset != item.offset {
		return false
	}
	if item.outbound.kind != frameCredit {
		return item.uploadAccepted == frame.kind
	}
	item.outbound = batchFrame{}
	item.uploadAccepted = frame.kind
	item.input <- frame
	return true
}

func (item *batchTransfer) acceptAck(frame batchFrame) bool {
	if frame.kind == frameAckData {
		if frame.offset <= item.offset {
			return true
		}
		if item.outbound.kind != frameData || frame.offset != item.offset+uint64(len(item.outbound.data)) {
			return false
		}
		item.offset = frame.offset
	} else {
		if frame.offset != item.offset {
			return false
		}
		if item.endAcked {
			return true
		}
		if item.outbound.kind != frameEnd {
			return false
		}
		item.endAcked = true
	}
	item.outbound = batchFrame{}
	item.ack <- struct{}{}
	return true
}

type batchUploadReader struct {
	stream *batchStreams
	item   *batchTransfer
	chunk  *bytes.Reader
	offset uint64
}

func (r *batchUploadReader) Read(p []byte) (int, error) {
	if err := r.stream.ctx.Err(); err != nil {
		return 0, err
	}
	if r.chunk == nil || r.chunk.Len() == 0 {
		r.stream.mu.Lock()
		r.item.offset = r.offset
		r.item.uploadAccepted = 0
		r.stream.publishLocked(r.item, frameCredit, r.offset, nil)
		r.stream.mu.Unlock()
		timer := time.NewTimer(batchStreamGrace)
		defer timer.Stop()
		select {
		case frame := <-r.item.input:
			if frame.kind == frameEnd {
				return 0, io.EOF
			}
			r.chunk = bytes.NewReader(frame.data)
			r.offset += uint64(len(frame.data))
		case <-r.stream.ctx.Done():
			return 0, r.stream.ctx.Err()
		case <-timer.C:
			return 0, errBatchTransferTimeout
		}
	}
	return r.chunk.Read(p)
}

type batchDownloadWriter struct {
	stream *batchStreams
	item   *batchTransfer
}

func (w *batchDownloadWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		size := min(len(p), batchChunkSize)
		if err := w.send(frameData, bytes.Clone(p[:size])); err != nil {
			return written, err
		}
		written += size
		p = p[size:]
	}
	return written, nil
}

func (w *batchDownloadWriter) finish() error {
	return w.send(frameEnd, nil)
}

func (w *batchDownloadWriter) send(kind frameKind, data []byte) error {
	w.stream.mu.Lock()
	if err := w.stream.ctx.Err(); err != nil {
		w.stream.mu.Unlock()
		return err
	}
	w.stream.publishLocked(w.item, kind, w.item.offset, data)
	w.stream.mu.Unlock()
	timer := time.NewTimer(batchStreamGrace)
	defer timer.Stop()
	select {
	case <-w.item.ack:
		return nil
	case <-w.stream.ctx.Done():
		return w.stream.ctx.Err()
	case <-timer.C:
		return errBatchTransferTimeout
	}
}
