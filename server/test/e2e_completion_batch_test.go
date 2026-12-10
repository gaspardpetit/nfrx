package test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	llm "github.com/gaspardpetit/nfrx/modules/llm/ext"
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	"github.com/gaspardpetit/nfrx/sdk/base/agent/workerproxy"
	"github.com/gaspardpetit/nfrx/server/internal/config"
	"github.com/gaspardpetit/nfrx/server/internal/plugin"
	"github.com/gaspardpetit/nfrx/server/internal/server"
	"github.com/gaspardpetit/nfrx/server/internal/serverstate"
	"github.com/google/uuid"
)

func TestCompletionBatchTransferAndFlexReserve(t *testing.T) {
	const model = "batch-model"
	const callerKey, workerKey, backendKey = "caller-key", "worker-key", "backend-key"
	started := make(chan string, 3)
	unblock := make(chan struct{})
	cancelStarted, cancelObserved := make(chan struct{}), make(chan struct{})
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+backendKey {
			t.Error("unexpected backend credential")
		}
		data, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(data), "private test input") {
			t.Errorf("backend did not receive the input at %s", r.URL.Path)
		}
		if strings.Contains(string(data), "wait for cancellation") {
			close(cancelStarted)
			select {
			case <-r.Context().Done():
				close(cancelObserved)
			case <-ctx.Done():
			}
			return
		}
		started <- r.URL.Path
		if r.URL.Path == "/v1/chat/completions" {
			select {
			case <-unblock:
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			}
		}
		w.Header().Set("X-Request-Id", "backend-request")
		_, _ = io.WriteString(w, `{"id":"completion-result","usage":{"input_tokens":2,"output_tokens":3}}`)
	}))
	defer backend.Close()
	cfg := config.ServerConfig{APIKey: callerKey, ClientKey: workerKey, RequestTimeout: 10 * time.Second, JobsClientTTL: time.Minute}
	ext := llm.New(nil, "test", "", "", spi.Options{ClientKey: workerKey, RequestTimeout: cfg.RequestTimeout}, nil)
	broker := httptest.NewServer(server.New(cfg, serverstate.NewRegistry(), []plugin.Plugin{ext}))
	defer func() {
		broker.CloseClientConnections()
		broker.Close()
	}()
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		_ = workerproxy.Run(workerCtx, workerproxy.Config{
			CompletionJobs: true, ServerURL: "ws" + strings.TrimPrefix(broker.URL, "http") + "/api/llm/connect",
			BaseURL: backend.URL + "/v1", ClientKey: workerKey, APIKey: backendKey, MaxConcurrency: 2, ClientID: "batch-worker",
			ProbeFunc: func(context.Context) (workerproxy.ProbeResult, error) {
				return workerproxy.ProbeResult{Ready: true, Models: []string{model}}, nil
			},
		})
	}()
	defer func() { stopWorker(); <-workerDone }()

	call := func(method, path, body, key string, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, broker.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := broker.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: status %d, body %s, error %v", method, path, resp.StatusCode, data, err)
		}
		return data
	}
	type channel struct {
		URL        string
		ID         uuid.UUID `json:"channel_id"`
		Properties map[string]any
	}
	type job struct {
		ID                string `json:"job_id"`
		Status            string
		Payloads, Results map[string]channel
	}
	var batch struct {
		ID    string `json:"batch_id"`
		Items []job
	}
	created := call("POST", "/api/jobs/batches", `{"jobs":[
  {"type":"completion.chat","client_reference":"chat","metadata":{"model":"batch-model"}},
  {"type":"completion.response","client_reference":"response","metadata":{"model":"batch-model"}},
  {"type":"ocr.extract","client_reference":"ocr"}
 ]}`, callerKey, http.StatusAccepted)
	if err := json.Unmarshal(created, &batch); err != nil || batch.ID == "" || len(batch.Items) != 3 {
		t.Fatalf("batch response %s, error %v", created, err)
	}
	claim := call("POST", "/api/jobs/claim", `{"worker_id":"generic"}`, workerKey, http.StatusOK)
	if !strings.Contains(string(claim), batch.Items[2].ID) {
		t.Fatalf("generic worker claimed %s", claim)
	}
	path := "/api/jobs/batches/" + batch.ID
	poll := func(predicate func([]job) bool) []job {
		t.Helper()
		for ctx.Err() == nil {
			batch.Items = nil
			if err := json.Unmarshal(call("GET", path, "", callerKey, http.StatusOK), &batch); err != nil {
				t.Fatal(err)
			}
			if predicate(batch.Items) {
				return batch.Items
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("batch did not reach expected state")
		return nil
	}
	items := poll(func(items []job) bool { return len(items[0].Payloads)+len(items[1].Payloads) > 0 })
	first, second := 0, 1
	if len(items[1].Payloads) > 0 {
		first, second = 1, 0
	}
	// Hold the first upstream generation regardless of which item was admitted.
	// Chat blocks explicitly. For Responses the reservation is observed before supplying input.
	call("POST", "/api/jobs/"+items[first].ID+"/status", `{"state":"completed"}`, workerKey, http.StatusNotFound)
	if items[second].Status != "queued" {
		t.Fatalf("second flex job status = %s", items[second].Status)
	}
	payload := `{"model":"batch-model","input":"private test input","messages":[{"role":"user","content":"private test input"}]}`
	call("POST", items[first].Payloads["payload"].URL, payload, callerKey, http.StatusOK)
	select {
	case endpoint := <-started:
		if endpoint == "/v1/chat/completions" {
			close(unblock)
		}
	case <-ctx.Done():
		t.Fatal("backend did not start")
	}
	// Leave the first result unread. Its generation slot must become available
	// for the second flex item while the first job is still awaiting delivery.
	items = poll(func(items []job) bool { return len(items[first].Results) > 0 && len(items[second].Payloads) > 0 })
	if items[first].Status != "awaiting_result" {
		t.Fatalf("first job status = %s", items[first].Status)
	}
	if first == 1 {
		close(unblock)
	}
	stream := openCompletionBatchStream(t, ctx, broker, path, callerKey)
	stream.upload(t, items[second].Payloads["payload"].ID, []byte(payload))
	items = poll(func(items []job) bool { return len(items[second].Results) > 0 })
	for index, item := range items[:2] {
		result := item.Results["result"]
		if result.Properties["status_code"] != float64(200) || result.Properties["request_id"] != "backend-request" {
			t.Fatalf("result properties = %v", result.Properties)
		}
		var response []byte
		if index == second {
			response = stream.download(t, result.ID)
		} else {
			response = call("GET", result.URL, "", callerKey, http.StatusOK)
		}
		if !strings.Contains(string(response), "completion-result") {
			t.Fatalf("result = %s", response)
		}
	}
	poll(func(items []job) bool { return items[0].Status == "completed" && items[1].Status == "completed" })

	// Cancel an active generation through the ordinary batch endpoint.
	batch.Items = nil
	created = call("POST", "/api/jobs/batches",
		`{"jobs":[{"type":"completion.response","client_reference":"cancel","metadata":{"model":"batch-model"}}]}`,
		callerKey, http.StatusAccepted)
	if err := json.Unmarshal(created, &batch); err != nil {
		t.Fatal(err)
	}
	path = "/api/jobs/batches/" + batch.ID
	items = poll(func(items []job) bool { return len(items[0].Payloads) > 0 })
	call("POST", items[0].Payloads["payload"].URL,
		`{"model":"batch-model","input":"private test input wait for cancellation"}`, callerKey, http.StatusOK)
	select {
	case <-cancelStarted:
	case <-ctx.Done():
		t.Fatal("cancel test did not start inference")
	}
	call("POST", path+"/cancel", "", callerKey, http.StatusOK)
	poll(func(items []job) bool { return items[0].Status == "canceled" })
	select {
	case <-cancelObserved:
	case <-ctx.Done():
		t.Fatal("backend did not observe cancellation")
	}
}

type completionBatchStream struct {
	input  *io.PipeWriter
	output io.ReadCloser
}

const (
	openUpload byte = iota + 1
	openDownload
	transferData
	transferEnd
	ackData
	ackEnd
	transferCredit
	uploadDone
	transferError
	transferPing
)

func openCompletionBatchStream(t *testing.T, ctx context.Context, broker *httptest.Server, path, key string) completionBatchStream {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	suffix := "?stream_id=" + uuid.NewString()
	reader, writer := io.Pipe()
	t.Cleanup(func() { cancel(); _ = writer.Close() })
	request := func(method, action string, body io.Reader) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, broker.URL+path+action+suffix, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/vnd.nfrx.batch-transfer.v1")
		return broker.Client().Do(req)
	}
	response, err := request("GET", "/output", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode != http.StatusOK {
		t.Fatalf("output status %d", response.StatusCode)
	}
	go func() {
		res, err := request("POST", "/input", reader)
		if err == nil {
			_ = res.Body.Close()
		}
		_ = reader.Close()
	}()
	return completionBatchStream{input: writer, output: response.Body}
}

func (s completionBatchStream) send(t *testing.T, kind byte, id uuid.UUID, offset uint64, body []byte) {
	t.Helper()
	frame := make([]byte, 29+len(body))
	frame[0] = kind
	copy(frame[1:17], id[:])
	binary.BigEndian.PutUint64(frame[17:25], offset)
	binary.BigEndian.PutUint32(frame[25:29], uint32(len(body)))
	copy(frame[29:], body)
	if _, err := s.input.Write(frame); err != nil {
		t.Fatal(err)
	}
}

func (s completionBatchStream) receive(t *testing.T, id uuid.UUID) (byte, uint64, []byte) {
	t.Helper()
	for {
		var header [29]byte
		if _, err := io.ReadFull(s.output, header[:]); err != nil {
			t.Fatal(err)
		}
		size := binary.BigEndian.Uint32(header[25:])
		if size > 64*1024 {
			t.Fatalf("oversized batch frame %d", size)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(s.output, data); err != nil {
			t.Fatal(err)
		}
		if header[0] == transferPing {
			continue
		}
		if uuid.UUID(header[1:17]) != id || header[0] == transferError {
			t.Fatalf("unexpected transfer frame %d: %s", header[0], data)
		}
		return header[0], binary.BigEndian.Uint64(header[17:25]), data
	}
}

func (s completionBatchStream) upload(t *testing.T, id uuid.UUID, body []byte) {
	t.Helper()
	s.send(t, openUpload, id, 0, nil)
	if kind, offset, _ := s.receive(t, id); kind != transferCredit || offset != 0 {
		t.Fatalf("initial upload frame = %d at %d", kind, offset)
	}
	s.send(t, transferData, id, 0, body)
	end := uint64(len(body))
	if kind, offset, _ := s.receive(t, id); kind != transferCredit || offset != end {
		t.Fatalf("upload credit frame = %d at %d", kind, offset)
	}
	s.send(t, transferEnd, id, end, nil)
	if kind, offset, _ := s.receive(t, id); kind != uploadDone || offset != end {
		t.Fatalf("upload completion frame = %d at %d", kind, offset)
	}
}

func (s completionBatchStream) download(t *testing.T, id uuid.UUID) []byte {
	t.Helper()
	s.send(t, openDownload, id, 0, nil)
	var result bytes.Buffer
	for {
		kind, offset, data := s.receive(t, id)
		if offset != uint64(result.Len()) {
			t.Fatalf("unexpected download offset %d", offset)
		}
		switch kind {
		case transferData:
			result.Write(data)
			s.send(t, ackData, id, uint64(result.Len()), nil)
		case transferEnd:
			s.send(t, ackEnd, id, offset, nil)
			return result.Bytes()
		default:
			t.Fatalf("unexpected download frame %d", kind)
		}
	}
}
