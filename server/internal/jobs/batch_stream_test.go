package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/gaspardpetit/nfrx/server/internal/transfer"
)

type streamTestInput struct {
	body *io.PipeWriter
	done chan error
}

func openStreamTestInput(t *testing.T, client *http.Client, url string) streamTestInput {
	t.Helper()
	reader, writer := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", batchStreamMediaType)
	done := make(chan error, 1)
	go func() {
		resp, err := client.Do(req)
		if err == nil {
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusNoContent {
				body, _ := io.ReadAll(resp.Body)
				err = fmt.Errorf("batch input returned %d: %s", resp.StatusCode, body)
			}
		}
		done <- err
	}()
	t.Cleanup(func() { _ = writer.Close() })
	return streamTestInput{body: writer, done: done}
}

func (input streamTestInput) send(t *testing.T, kind frameKind, id uuid.UUID, offset uint64, data []byte) {
	t.Helper()
	if err := writeBatchFrame(input.body, batchFrame{kind: kind, id: id, offset: offset, data: data}); err != nil {
		t.Fatal(err)
	}
}

func (input streamTestInput) close(t *testing.T) {
	t.Helper()
	if err := input.body.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-input.done; err != nil {
		t.Fatal(err)
	}
}

func openStreamTestOutput(t *testing.T, client *http.Client, url string) *http.Response {
	t.Helper()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		resp, err := client.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode == http.StatusOK {
			t.Cleanup(func() { _ = resp.Body.Close() })
			return resp
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("unexpected output status %d", resp.StatusCode)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("could not reopen batch output")
	return nil
}

func readStreamTestFrame(t *testing.T, reader io.Reader, id uuid.UUID, kind frameKind) batchFrame {
	t.Helper()
	for {
		frame, err := readBatchFrame(reader)
		if err != nil {
			t.Fatal(err)
		}
		if frame.kind == frameError {
			t.Fatalf("transfer %s failed: %s", frame.id, frame.data)
		}
		if frame.id == id && frame.kind == kind {
			return frame
		}
	}
}

func TestBatchStreamsResumeAndInterleave(t *testing.T) {
	transfers := transfer.NewRegistry(time.Minute)
	reg := NewRegistry(transfers, 0, 0)
	router := chi.NewRouter()
	reg.RegisterRoutes(router)
	router.Get("/transfer/{id}", func(w http.ResponseWriter, req *http.Request) {
		transfers.HandleReader(w, req, chi.URLParam(req, "id"))
	})
	router.Post("/transfer/{id}", func(w http.ResponseWriter, req *http.Request) {
		transfers.HandleWriter(w, req, chi.URLParam(req, "id"))
	})
	server := httptest.NewServer(router)
	defer func() {
		server.CloseClientConnections()
		server.Close()
	}()
	client := &http.Client{Timeout: 5 * time.Second}
	batch := batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches",
		`{"jobs":[{"client_reference":"a","type":"ocr.extract"},{"client_reference":"b","type":"ocr.extract"}]}`,
		http.StatusAccepted)
	path := server.URL + "/jobs/batches/" + batch.ID
	streamID := "?stream_id=" + uuid.NewString()

	type workerUpload struct {
		id   uuid.UUID
		done chan []byte
	}
	uploads := make([]workerUpload, 2)
	for i := range uploads {
		job, _ := reg.claimNext(nil, "worker", "")
		if job == nil {
			t.Fatal("missing ordinary input job")
		}
		info := batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/"+job.ID+"/payload", "", http.StatusOK)
		id := uuid.MustParse(info["channel_id"])
		done := make(chan []byte, 1)
		go func() {
			resp, err := client.Get(server.URL + "/transfer/" + id.String())
			if err != nil {
				done <- nil
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK {
				done <- nil
				return
			}
			done <- body
		}()
		uploads[i] = workerUpload{id, done}
	}
	a, b := uploads[0].id, uploads[1].id
	out := openStreamTestOutput(t, client, path+"/output"+streamID)
	defer func() { _ = out.Body.Close() }()
	in := openStreamTestInput(t, client, path+"/input"+streamID)
	in.send(t, framePing, uuid.Nil, 42, nil)
	if pong := readStreamTestFrame(t, out.Body, uuid.Nil, framePing); pong.offset != 42 {
		t.Fatalf("input probe was not echoed on output: %+v", pong)
	}
	in.send(t, frameOpenUpload, a, 0, nil)
	in.send(t, frameOpenUpload, b, 0, nil)
	// Credits may arrive in either order.
	credits := map[uuid.UUID]uint64{}
	for len(credits) < 2 {
		frame, err := readBatchFrame(out.Body)
		if err == nil && frame.kind == framePing {
			continue
		}
		if err != nil || frame.kind != frameCredit {
			t.Fatalf("expected initial credit, got %+v, %v", frame, err)
		}
		credits[frame.id] = frame.offset
	}
	if credits[a] != 0 || credits[b] != 0 {
		t.Fatalf("initial offsets: %v", credits)
	}

	in.send(t, frameData, a, 0, []byte("first-"))
	if credit := readStreamTestFrame(t, out.Body, a, frameCredit); credit.offset != 6 {
		t.Fatalf("bad committed offset: %d", credit.offset)
	}
	// Drop the input stream mid-frame. The partial bytes must never be
	// delivered and must not advance the offset announced on reconnect.
	var partial bytes.Buffer
	if err := writeBatchFrame(&partial, batchFrame{kind: frameData, id: a, offset: 6, data: []byte("lost")}); err != nil {
		t.Fatal(err)
	}
	if _, err := in.body.Write(partial.Bytes()[:batchFrameHeader+1]); err != nil {
		t.Fatal(err)
	}
	if err := in.body.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-in.done; err == nil {
		t.Fatal("partial frame should be rejected")
	}
	_ = out.Body.Close()

	out = openStreamTestOutput(t, client, path+"/output"+streamID)
	in = openStreamTestInput(t, client, path+"/input"+streamID)
	credits = map[uuid.UUID]uint64{}
	for len(credits) < 2 {
		frame, err := readBatchFrame(out.Body)
		if err == nil && frame.kind == framePing {
			continue
		}
		if err != nil || frame.kind != frameCredit {
			t.Fatalf("expected replayed credit, got %+v, %v", frame, err)
		}
		credits[frame.id] = frame.offset
	}
	if credits[a] != 6 || credits[b] != 0 {
		t.Fatalf("resumed offsets: %v", credits)
	}
	in.send(t, frameData, a, 0, []byte("first-")) // An already committed chunk.
	in.send(t, frameData, b, 0, []byte("second"))
	creditB := readStreamTestFrame(t, out.Body, b, frameCredit)
	in.send(t, frameEnd, b, creditB.offset, nil)
	if done := readStreamTestFrame(t, out.Body, b, frameUploadDone); done.offset != 6 {
		t.Fatalf("B did not complete while A was waiting: %+v", done)
	}
	in.send(t, frameData, a, 6, []byte("tail"))
	creditA := readStreamTestFrame(t, out.Body, a, frameCredit)
	in.send(t, frameEnd, a, creditA.offset, nil)
	if done := readStreamTestFrame(t, out.Body, a, frameUploadDone); done.offset != 10 {
		t.Fatalf("A did not acknowledge the full payload: %+v", done)
	}
	if got := string(<-uploads[0].done); got != "first-tail" {
		t.Fatalf("A got %q", got)
	}
	if got := string(<-uploads[1].done); got != "second" {
		t.Fatalf("B got %q", got)
	}

	info := batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/"+batch.Items[0].JobID+"/result", "", http.StatusOK)
	resultID := uuid.MustParse(info["channel_id"])
	original := bytes.Repeat([]byte("document"), batchChunkSize)
	workerDone := make(chan int, 1)
	go func() {
		resp, err := client.Post(server.URL+"/transfer/"+resultID.String(), "application/octet-stream", bytes.NewReader(original))
		if err != nil {
			workerDone <- 0
			return
		}
		defer func() { _ = resp.Body.Close() }()
		workerDone <- resp.StatusCode
	}()
	in.send(t, frameOpenDownload, resultID, 0, nil)
	first := readStreamTestFrame(t, out.Body, resultID, frameData)
	_ = out.Body.Close() // Disconnect before acknowledging the first chunk.
	out = openStreamTestOutput(t, client, path+"/output"+streamID)
	replayed := readStreamTestFrame(t, out.Body, resultID, frameData)
	if replayed.offset != first.offset || !bytes.Equal(replayed.data, first.data) {
		t.Fatal("missing replay of the unacknowledged result chunk")
	}
	var received bytes.Buffer
	for chunk := replayed; ; {
		if chunk.offset != uint64(received.Len()) {
			t.Fatalf("unexpected result offset %d", chunk.offset)
		}
		if chunk.kind == frameEnd {
			select {
			case <-workerDone:
				t.Fatal("result finished before the receiver acknowledged EOF")
			default:
			}
			in.send(t, frameAckEnd, resultID, chunk.offset, nil)
			break
		}
		received.Write(chunk.data)
		in.send(t, frameAckData, resultID, uint64(received.Len()), nil)
		for {
			var err error
			chunk, err = readBatchFrame(out.Body)
			if err != nil {
				t.Fatal(err)
			}
			if chunk.id == resultID {
				if chunk.kind != frameData && chunk.kind != frameEnd {
					t.Fatalf("unexpected result frame kind %d", chunk.kind)
				}
				break
			}
		}
	}
	if status := <-workerDone; status != http.StatusOK || !bytes.Equal(received.Bytes(), original) {
		t.Fatalf("result did not finish after ACK: worker status %d, bytes %d", status, received.Len())
	}
	in.close(t)
	_ = out.Body.Close()
	batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches/"+batch.ID+"/cancel", "", http.StatusOK)
}

func TestBatchStreamsRejectOtherBatchChannels(t *testing.T) {
	reg, router := batchTestRouter(t, 0)
	request := `{"jobs":[{"type":"ocr.extract","client_reference":"page"}]}`
	a := batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches", request, http.StatusAccepted)
	b := batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches", request, http.StatusAccepted)
	job, _ := reg.claimNext(nil, "worker", "")
	if job == nil || job.BatchID != a.ID {
		t.Fatal("expected first batch job")
	}
	info := batchTestRequest[map[string]string](t, router, http.MethodPost, "/jobs/"+job.ID+"/payload", "", http.StatusOK)
	var frames bytes.Buffer
	if err := writeBatchFrame(&frames, batchFrame{kind: frameOpenUpload, id: uuid.MustParse(info["channel_id"])}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/jobs/batches/"+b.ID+"/input?stream_id="+uuid.NewString(), &frames)
	req.Header.Set("Content-Type", batchStreamMediaType)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("foreign channel status %d, body %s", w.Code, w.Body)
	}
	var failure map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || failure["error"] != "invalid_transfer_frame" {
		t.Fatalf("unexpected foreign channel response: %s", w.Body)
	}
	batchTestRequest[batchView](t, router, http.MethodPost, "/jobs/batches/"+b.ID+"/cancel", "", http.StatusOK)
}

func TestBatchStreamCancelUnblocksAwaitingAcknowledgement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stream := &batchStreams{ctx: ctx, cancel: cancel, changed: make(chan struct{})}
	item := &batchTransfer{id: uuid.New(), ack: make(chan struct{}, 1)}
	done := make(chan error, 1)
	go func() { done <- (&batchDownloadWriter{stream: stream, item: item}).finish() }()
	stream.stop()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("expected canceled result transfer, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("result transfer blocked after cancellation")
	}
}
