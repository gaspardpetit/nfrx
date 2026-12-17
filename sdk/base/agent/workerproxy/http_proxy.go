package workerproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/gaspardpetit/nfrx/core/logx"
	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
)

func handleHTTPProxy(ctx context.Context, cfg Config, sendCh chan []byte, req ctrl.HTTPProxyRequestMessage, cancels map[string]context.CancelFunc, mu *sync.Mutex, onDone func()) {
	reqCtx, cancel := context.WithCancel(ctx)
	mu.Lock()
	cancels[req.RequestID] = cancel
	mu.Unlock()
	IncJobs()
	defer func() {
		cancel()
		mu.Lock()
		delete(cancels, req.RequestID)
		mu.Unlock()
		_ = DecJobs()
		onDone()
	}()

	logx.Log.Info().Str("request_id", req.RequestID).Msg("proxy start")
	url := cfg.BaseURL + req.Path
	if evt := logx.Log.Debug(); evt.Enabled() {
		evt.Str("request_id", req.RequestID).
			Str("method", req.Method).
			Str("url", url).
			Interface("headers", req.Headers).
			Bytes("body", req.Body).
			Msg("proxy request")
	}
	body := req.Body
	if cfg.TransformBody != nil {
		body = cfg.TransformBody(req.Method, req.Path, body)
	}
	httpReq, err := http.NewRequestWithContext(reqCtx, req.Method, url, bytes.NewReader(body))
	if err != nil {
		sendProxyError(reqCtx, req.RequestID, req.Method, url, sendCh, err)
		return
	}
	for k, v := range req.Headers {
		if strings.EqualFold(k, "Authorization") {
			continue
		}
		httpReq.Header.Set(k, v)
	}
	if cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	httpReq.Header.Set("Connection", "close")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		sendProxyError(reqCtx, req.RequestID, req.Method, url, sendCh, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	hdrs := map[string]string{}
	for k, v := range resp.Header {
		hdrs[k] = strings.Join(v, ", ")
	}
	hmsg := ctrl.HTTPProxyResponseHeadersMessage{Type: "http_proxy_response_headers", RequestID: req.RequestID, Status: resp.StatusCode, Headers: hdrs}
	b, _ := json.Marshal(hmsg)
	sendMsg(reqCtx, sendCh, b)
	if resp.StatusCode >= http.StatusBadRequest {
		lvl := logx.Log.Warn()
		if resp.StatusCode >= http.StatusInternalServerError {
			lvl = logx.Log.Error()
		}
		lvl.Str("request_id", req.RequestID).
			Str("method", req.Method).
			Str("url", url).
			Int("status", resp.StatusCode).
			Msg("proxy upstream response")
	}
	if evt := logx.Log.Debug(); evt.Enabled() {
		evt.Str("request_id", req.RequestID).
			Int("status", resp.StatusCode).
			Interface("headers", hdrs).
			Msg("proxy response headers")
	}

	buf := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			cmsg := ctrl.HTTPProxyResponseChunkMessage{Type: "http_proxy_response_chunk", RequestID: req.RequestID, Data: append([]byte(nil), buf[:n]...)}
			bb, _ := json.Marshal(cmsg)
			sendMsg(reqCtx, sendCh, bb)
			if evt := logx.Log.Debug(); evt.Enabled() {
				evt.Str("request_id", req.RequestID).
					Int("bytes", n).
					Bytes("chunk", buf[:n]).
					Msg("proxy response chunk")
			}
		}
		if err != nil {
			if err == io.EOF {
				end := ctrl.HTTPProxyResponseEndMessage{Type: "http_proxy_response_end", RequestID: req.RequestID}
				eb, _ := json.Marshal(end)
				sendMsg(reqCtx, sendCh, eb)
				if evt := logx.Log.Debug(); evt.Enabled() {
					evt.Str("request_id", req.RequestID).Msg("proxy response end")
				}
			} else {
				end := ctrl.HTTPProxyResponseEndMessage{Type: "http_proxy_response_end", RequestID: req.RequestID, Error: &ctrl.HTTPProxyError{Code: "upstream_error", Message: err.Error()}}
				eb, _ := json.Marshal(end)
				sendMsg(reqCtx, sendCh, eb)
				if evt := logx.Log.Debug(); evt.Enabled() {
					evt.Str("request_id", req.RequestID).
						Err(err).
						Msg("proxy response error")
				}
			}
			break
		}
	}
	logx.Log.Info().Str("request_id", req.RequestID).Msg("proxy end")
}

func sendProxyError(ctx context.Context, id, method, url string, sendCh chan []byte, err error) {
	h := ctrl.HTTPProxyResponseHeadersMessage{Type: "http_proxy_response_headers", RequestID: id, Status: 502, Headers: map[string]string{"Content-Type": "application/json"}}
	hb, _ := json.Marshal(h)
	sendMsg(ctx, sendCh, hb)
	body := ctrl.HTTPProxyResponseChunkMessage{Type: "http_proxy_response_chunk", RequestID: id, Data: []byte(`{"error":"` + err.Error() + `"}`)}
	bb, _ := json.Marshal(body)
	sendMsg(ctx, sendCh, bb)
	end := ctrl.HTTPProxyResponseEndMessage{Type: "http_proxy_response_end", RequestID: id, Error: &ctrl.HTTPProxyError{Code: "upstream_error", Message: err.Error()}}
	eb, _ := json.Marshal(end)
	sendMsg(ctx, sendCh, eb)
	logx.Log.Error().Str("request_id", id).Str("method", method).Str("url", url).Err(err).Msg("proxy error")
	SetLastError(err.Error())
}
