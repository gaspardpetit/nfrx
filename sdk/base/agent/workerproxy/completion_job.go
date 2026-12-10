package workerproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
	"github.com/google/uuid"
)

var completionHTTP = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func completionBrokerURL(serverURL string) string {
	u, err := url.Parse(serverURL)
	if err != nil || u.Host == "" || u.User != nil || !strings.HasSuffix(u.Path, "/api/llm/connect") {
		return ""
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	default:
		return ""
	}
	u.Path = strings.TrimSuffix(u.Path, "/api/llm/connect")
	u.RawPath, u.RawQuery, u.Fragment = "", "", ""
	u.ForceQuery = false
	return u.String()
}

func handleCompletionJob(ctx, session context.Context, cfg Config, sendCh chan []byte, req ctrl.HTTPProxyRequestMessage) {
	end := ctrl.HTTPProxyResponseEndMessage{Type: "http_proxy_response_end", RequestID: req.RequestID}
	defer func() {
		data, _ := json.Marshal(end)
		sendMsg(session, sendCh, data)
	}()
	fail := func(code string) { end.Error = &ctrl.HTTPProxyError{Code: code, Message: code} }

	broker := completionBrokerURL(cfg.ServerURL)
	offer := req.CompletionJob
	if _, err := uuid.Parse(req.RequestID); err != nil || !cfg.CompletionJobs || broker == "" ||
		offer == nil || (req.Path != "/chat/completions" && req.Path != "/responses") {
		fail("invalid_completion_offer")
		return
	}
	base := "/api/jobs/" + req.RequestID
	post := func(ctx context.Context, route string, body any, result any) error {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		resp, err := completionRequest(ctx, http.MethodPost, broker+base+route, cfg.ClientKey, offer.Lease, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return errors.New("completion control request failed")
		}
		if result != nil {
			return json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(result)
		}
		_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
		return err
	}

	var transfer struct {
		ChannelID string `json:"channel_id"`
	}
	payloadCtx, stopPayload := context.WithTimeout(ctx, 30*time.Second)
	defer stopPayload()
	if err := post(payloadCtx, "/payload", struct{}{}, &transfer); err != nil {
		fail("completion_payload_unavailable")
		return
	}
	if _, err := uuid.Parse(transfer.ChannelID); err != nil {
		fail("completion_payload_unavailable")
		return
	}
	input, err := completionRequest(payloadCtx, http.MethodGet, broker+"/api/transfer/"+transfer.ChannelID, cfg.ClientKey, "", nil, 0)
	if err != nil {
		fail("completion_payload_unavailable")
		return
	}
	body, bodySize, err := spoolCompletionBody(input.Body)
	stopPayload()
	if err != nil {
		fail("completion_payload_unavailable")
		return
	}
	defer closeCompletionBody(body)
	if input.StatusCode != http.StatusOK {
		fail("completion_payload_unavailable")
		return
	}
	var meta struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
		Tier   string `json:"service_tier"`
	}
	if readCompletionFields(body, map[string]any{"model": &meta.Model, "stream": &meta.Stream, "service_tier": &meta.Tier}) != nil || meta.Model != offer.Model || meta.Stream ||
		(meta.Tier != "" && meta.Tier != "flex") {
		fail("invalid_completion_payload")
		return
	}
	if post(ctx, "/status", map[string]string{"state": "running"}, nil) != nil {
		fail("completion_start_failed")
		return
	}
	resp, err := completionRequest(ctx, http.MethodPost, cfg.BaseURL+req.Path, cfg.APIKey, "", body, bodySize)
	if err != nil {
		fail("completion_upstream_unavailable")
		return
	}
	result, resultSize, err := spoolCompletionBody(resp.Body)
	if err != nil {
		fail("invalid_completion_response")
		return
	}
	defer closeCompletionBody(result)
	var usage struct {
		Usage struct {
			Input      uint64 `json:"input_tokens"`
			Output     uint64 `json:"output_tokens"`
			Prompt     uint64 `json:"prompt_tokens"`
			Completion uint64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := readCompletionFields(result, map[string]any{"usage": &usage.Usage}); err != nil {
		fail("invalid_completion_response")
		return
	}
	generated, _ := json.Marshal(ctrl.CompletionJobGeneratedMessage{
		Type: "completion_job_generated", RequestID: req.RequestID, Status: resp.StatusCode,
		InputTokens: max(usage.Usage.Input, usage.Usage.Prompt), OutputTokens: max(usage.Usage.Output, usage.Usage.Completion),
	})
	sendMsg(ctx, sendCh, generated)

	properties := map[string]any{"status_code": resp.StatusCode, "content_type": "application/json"}
	if id := resp.Header.Get("X-Request-Id"); id != "" && len(id) <= 256 {
		properties["request_id"] = id
	}
	deliveryCtx, stopDelivery := context.WithTimeout(ctx, 60*time.Second)
	defer stopDelivery()
	transfer.ChannelID = ""
	if err := post(deliveryCtx, "/result", map[string]any{"properties": properties}, &transfer); err != nil {
		fail("completion_result_unavailable")
		return
	}
	if _, err := uuid.Parse(transfer.ChannelID); err != nil {
		fail("completion_result_unavailable")
		return
	}
	upload, err := completionRequest(deliveryCtx, http.MethodPost, broker+"/api/transfer/"+transfer.ChannelID, cfg.ClientKey, "", result, resultSize)
	if err != nil {
		fail("completion_delivery_failed")
		return
	}
	_ = upload.Body.Close()
	if upload.StatusCode != http.StatusOK {
		fail("completion_delivery_failed")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fail("completion_upstream_error")
	}
}

func completionRequest(ctx context.Context, method, target, key, lease string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	if file, ok := body.(*os.File); ok {
		req.Body = io.NopCloser(file)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if lease != "" {
		req.Header.Set("X-NFRX-Job-Lease", lease)
	}
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	return completionHTTP.Do(req)
}

func spoolCompletionBody(body io.ReadCloser) (*os.File, int64, error) {
	defer func() { _ = body.Close() }()
	file, err := os.CreateTemp("", "nfrx-completion-*")
	if err != nil {
		return nil, 0, err
	}
	size, err := io.Copy(file, body)
	if err != nil {
		closeCompletionBody(file)
		return nil, 0, err
	}
	return file, size, nil
}

func closeCompletionBody(file *os.File) {
	_ = file.Close()
	_ = os.Remove(file.Name())
}
