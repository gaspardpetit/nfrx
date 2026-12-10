package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
)

const DefaultTTL = 60 * time.Second

var (
	ErrNotFound  = errors.New("transfer not found")
	ErrExpired   = errors.New("transfer expired")
	ErrRoleTaken = errors.New("transfer role already attached")
	ErrClosed    = errors.New("transfer closed")
)

type Role int

const (
	Reader Role = iota
	Writer
)

type Registry struct {
	mu       sync.Mutex
	channels map[string]*channel
	ttl      time.Duration
}

type channel struct {
	id        string
	expiresAt time.Time
	reader    *endpoint
	writer    *endpoint
	ready     chan struct{}
	done      chan struct{}
	timer     *time.Timer
	mu        sync.Mutex
	closed    bool
	err       error
}

type endpoint struct {
	source io.Reader
	sink   io.Writer
	finish func() error
}

func NewRegistry(ttl time.Duration) *Registry {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Registry{channels: make(map[string]*channel), ttl: ttl}
}

func (r *Registry) Create() (string, time.Time) {
	id := uuid.NewString()
	expires := time.Now().Add(r.ttl)
	ch := &channel{
		id:        id,
		expiresAt: expires,
		ready:     make(chan struct{}),
		done:      make(chan struct{}),
	}
	ch.timer = time.AfterFunc(r.ttl, func() {
		r.expire(id)
	})
	r.mu.Lock()
	r.channels[id] = ch
	r.mu.Unlock()
	return id, expires
}

func (r *Registry) expire(id string) {
	r.mu.Lock()
	ch := r.channels[id]
	if ch == nil {
		r.mu.Unlock()
		return
	}
	delete(r.channels, id)
	r.mu.Unlock()
	ch.close(ErrExpired)
}

func (r *Registry) Attach(id string, role Role, ep *endpoint) (*channel, error) {
	r.mu.Lock()
	ch := r.channels[id]
	r.mu.Unlock()
	if ch == nil {
		return nil, ErrNotFound
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.closed {
		if errors.Is(ch.err, ErrExpired) {
			return nil, ErrExpired
		}
		return nil, ErrClosed
	}
	switch role {
	case Reader:
		if ch.reader != nil {
			return nil, ErrRoleTaken
		}
		ch.reader = ep
	case Writer:
		if ch.writer != nil {
			return nil, ErrRoleTaken
		}
		ch.writer = ep
	default:
		return nil, ErrClosed
	}
	if ch.reader != nil && ch.writer != nil {
		if ch.timer != nil {
			ch.timer.Stop()
			ch.timer = nil
		}
		select {
		case <-ch.ready:
		default:
			close(ch.ready)
		}
	}
	return ch, nil
}

func (r *Registry) Close(id string, err error) {
	r.mu.Lock()
	ch := r.channels[id]
	if ch != nil {
		delete(r.channels, id)
	}
	r.mu.Unlock()
	if ch != nil {
		ch.close(err)
	}
}

// CancelPending releases a channel that has not paired a reader with a
// writer. Once paired, the writer owns the copy and closes the channel.
func (r *Registry) CancelPending(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch := r.channels[id]
	if ch == nil {
		return
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if ch.reader != nil && ch.writer != nil {
		return
	}
	delete(r.channels, id)
	ch.closeLocked(ErrClosed)
}

func (ch *channel) close(err error) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	ch.closeLocked(err)
}

func (ch *channel) closeLocked(err error) {
	if ch.closed {
		return
	}
	if ch.timer != nil {
		ch.timer.Stop()
		ch.timer = nil
	}
	ch.closed = true
	ch.err = err
	close(ch.done)
}

func (ch *channel) error() error {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.err
}

func (r *Registry) HandleCreate(w http.ResponseWriter, _ *http.Request) {
	id, expires := r.Create()
	resp := map[string]any{
		"channel_id": id,
		"expires_at": expires.UTC().Format(time.RFC3339),
	}
	writeJSON(w, http.StatusOK, resp)
}

func (r *Registry) HandleReader(w http.ResponseWriter, req *http.Request, id string) {
	sink := io.Writer(w)
	if flusher, ok := w.(http.Flusher); ok {
		sink = &flushWriter{w: w, f: flusher}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	ch, err := r.Attach(id, Reader, &endpoint{sink: sink})
	if err != nil {
		writeError(w, err)
		return
	}

	ctx := req.Context()
	select {
	case <-ch.ready:
	case <-ch.done:
		writeError(w, ch.error())
		return
	case <-ctx.Done():
		r.CancelPending(id)
	}
	// The paired writer owns this ResponseWriter until it finishes.
	<-ch.done
}

func (r *Registry) HandleWriter(w http.ResponseWriter, req *http.Request, id string) {
	err := r.Send(req.Context(), id, req.Body)
	if err != nil {
		if req.Context().Err() == nil {
			writeError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// Send claims the writer side and streams directly to the existing reader.
func (r *Registry) Send(ctx context.Context, id string, source io.Reader) error {
	ch, err := r.Attach(id, Writer, &endpoint{source: source})
	if err != nil {
		return err
	}
	select {
	case <-ch.ready:
	case <-ch.done:
		return ch.error()
	case <-ctx.Done():
		r.Close(id, ctx.Err())
		return ctx.Err()
	}
	err = pipe(ch)
	r.Close(id, err)
	return err
}

// Receive claims the reader side. finish runs after all bytes have been
// written and may wait for the consumer to acknowledge the result. Both
// sink and finish must honor ctx since the writer can briefly outlive Receive.
func (r *Registry) Receive(ctx context.Context, id string, sink io.Writer, finish func() error) error {
	ch, err := r.Attach(id, Reader, &endpoint{sink: sink, finish: finish})
	if err != nil {
		return err
	}
	select {
	case <-ch.done:
		return ch.error()
	case <-ctx.Done():
		r.CancelPending(id)
		return ctx.Err()
	}
}

func pipe(ch *channel) error {
	ch.mu.Lock()
	reader, writer := ch.reader, ch.writer
	ch.mu.Unlock()
	if reader == nil || writer == nil {
		return ErrClosed
	}
	if _, err := io.CopyBuffer(reader.sink, writer.source, make([]byte, 32*1024)); err != nil {
		return err
	}
	if reader.finish != nil {
		return reader.finish()
	}
	return nil
}

type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}

func writeError(w http.ResponseWriter, err error) {
	if err == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_transfer"})
		return
	}
	switch {
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "transfer_not_found"})
	case errors.Is(err, ErrExpired):
		writeJSON(w, http.StatusGone, map[string]any{"error": "transfer_expired"})
	case errors.Is(err, ErrRoleTaken):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "transfer_in_use"})
	case errors.Is(err, ErrClosed):
		writeJSON(w, http.StatusGone, map[string]any{"error": "transfer_closed"})
	default:
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "transfer_failed"})
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
