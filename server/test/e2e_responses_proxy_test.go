package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"sync/atomic"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	llm "github.com/gaspardpetit/nfrx/modules/llm/ext"
	mcp "github.com/gaspardpetit/nfrx/modules/mcp/ext"
	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	wp "github.com/gaspardpetit/nfrx/sdk/base/agent/workerproxy"
	llmctrl "github.com/gaspardpetit/nfrx/sdk/base/worker"
	"github.com/gaspardpetit/nfrx/server/internal/adapters"
	"github.com/gaspardpetit/nfrx/server/internal/config"
	"github.com/gaspardpetit/nfrx/server/internal/plugin"
	"github.com/gaspardpetit/nfrx/server/internal/server"
	"github.com/gaspardpetit/nfrx/server/internal/serverstate"
)

func TestE2EResponsesProxy(t *testing.T) {
	cfg := config.ServerConfig{ClientKey: "secret", APIKey: "apikey", RequestTimeout: 5 * time.Second}
	mcpPlugin := mcp.New(adapters.ServerState{}, nil, nil, nil, nil, nil, "test", "", "", spi.Options{RequestTimeout: cfg.RequestTimeout, ClientKey: cfg.ClientKey}, nil)
	stateReg := serverstate.NewRegistry()
	srvOpts := spi.Options{RequestTimeout: cfg.RequestTimeout, ClientKey: cfg.ClientKey}
	llmPlugin := llm.New(adapters.ServerState{}, "test", "", "", srvOpts, nil)
	handler := server.New(cfg, stateReg, []plugin.Plugin{mcpPlugin, llmPlugin})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	var gotAuth atomic.Value
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"models":[{"name":"gpt-4.1"}]}`)); err != nil {
				t.Fatalf("write tags: %v", err)
			}
		case "/v1/responses":
			gotAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			fl := w.(http.Flusher)
			w.WriteHeader(200)
			if _, err := w.Write([]byte("event: response.created\ndata: {\"id\":\"resp_1\"}\n\n")); err != nil {
				t.Fatalf("write chunk1: %v", err)
			}
			fl.Flush()
			if _, err := w.Write([]byte("event: response.completed\ndata: {\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n")); err != nil {
				t.Fatalf("write chunk2: %v", err)
			}
			fl.Flush()
		default:
			w.WriteHeader(404)
		}
	}))
	defer ollama.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1) + "/api/llm/connect"
	go func() {
		probe := func(pctx context.Context) (wp.ProbeResult, error) {
			return wp.ProbeResult{Ready: true, Models: []string{"gpt-4.1"}, MaxConcurrency: 2}, nil
		}
		_ = wp.Run(ctx, wp.Config{ServerURL: wsURL, ClientKey: "secret", BaseURL: ollama.URL + "/v1", APIKey: "secret-123", ProbeFunc: probe, ProbeInterval: 50 * time.Millisecond, ClientID: "w1", ClientName: "w1", MaxConcurrency: 2})
	}()

	for i := 0; i < 20; i++ {
		resp, err := http.Get(srv.URL + "/api/llm/v1/models")
		if err == nil {
			var v struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&v); err == nil {
				if len(v.Data) > 0 {
					_ = resp.Body.Close()
					break
				}
			}
			_ = resp.Body.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}

	reqBody := []byte(`{"model":"gpt-4.1","stream":true}`)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/llm/v1/responses", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer apikey")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %s", ct)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read body: %v", err)
	}
	expected := "event: response.created\ndata: {\"id\":\"resp_1\"}\n\nevent: response.completed\ndata: {\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"
	if string(b) != expected {
		t.Fatalf("body %q", string(b))
	}
	auth := gotAuth.Load().(string)
	if auth != "Bearer secret-123" {
		t.Fatalf("auth %q", auth)
	}

	req2, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/state", nil)
	req2.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	var env struct {
		Plugins map[string]any `json:"plugins"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&env); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	raw, ok := env.Plugins["llm"]
	if !ok {
		t.Fatalf("missing llm state")
	}
	bstate, _ := json.Marshal(raw)
	var st llmctrl.StateResponse
	if err := json.Unmarshal(bstate, &st); err != nil {
		t.Fatalf("decode llm state: %v", err)
	}
	if len(st.Workers) < 1 {
		t.Fatalf("expected workers in state")
	}
}

func TestE2EResponsesPromptCacheAffinity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := config.ServerConfig{ClientKey: "secret", APIKey: "apikey", RequestTimeout: 5 * time.Second}
	llmPlugin := llm.New(adapters.ServerState{}, "test", "", "", spi.Options{
		RequestTimeout: cfg.RequestTimeout, ClientKey: cfg.ClientKey,
	}, nil)
	srv := httptest.NewServer(server.New(cfg, serverstate.NewRegistry(), []plugin.Plugin{llmPlugin}))
	defer srv.Close()
	wsURL := strings.Replace(srv.URL, "http", "ws", 1) + "/api/llm/connect"

	register := func(id string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + cfg.ClientKey}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		err = wsjson.Write(ctx, conn, ctrl.RegisterMessage{
			Type: "register", ClientKey: cfg.ClientKey, WorkerID: id, Models: []string{"model"}, MaxConcurrency: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		var ack ctrl.RegisterAckMessage
		if err := wsjson.Read(ctx, conn, &ack); err != nil || ack.Type != "register_ack" {
			t.Fatalf("worker %s registration = %+v, %v", id, ack, err)
		}
		return conn
	}

	const body = `{"model":"model","input":"hello","prompt_cache_key":"opaque-affinity-key"}`
	dispatch := func(conn *websocket.Conn) (string, <-chan error) {
		t.Helper()
		done := make(chan error, 1)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/llm/v1/responses", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, readErr := io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				err = readErr
				if resp.StatusCode != http.StatusOK {
					err = fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
				}
			}
			done <- err
		}()
		var msg ctrl.HTTPProxyRequestMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type != "http_proxy_request" || string(msg.Body) != body {
			t.Fatalf("unexpected proxy request type %q or body", msg.Type)
		}
		return msg.RequestID, done
	}

	complete := func(conn *websocket.Conn, id string, done <-chan error) {
		t.Helper()
		if err := wsjson.Write(ctx, conn, ctrl.HTTPProxyResponseHeadersMessage{
			Type: "http_proxy_response_headers", RequestID: id, Status: http.StatusOK,
		}); err != nil {
			t.Fatal(err)
		}
		if err := wsjson.Write(ctx, conn, ctrl.HTTPProxyResponseEndMessage{
			Type: "http_proxy_response_end", RequestID: id,
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}

	alpha := register("alpha")
	first, firstDone := dispatch(alpha)
	beta := register("beta")
	// Alpha is busier than beta, but still has room for the matching request.
	second, secondDone := dispatch(alpha)
	// Both of alpha's slots are occupied. The same key now routes to beta.
	third, thirdDone := dispatch(beta)
	complete(beta, third, thirdDone)
	complete(alpha, first, firstDone)
	complete(alpha, second, secondDone)
	// Make beta busier while alpha is idle to prove the fallback updated affinity.
	fourth, fourthDone := dispatch(beta)
	fifth, fifthDone := dispatch(beta)
	complete(beta, fourth, fourthDone)
	complete(beta, fifth, fifthDone)
}
