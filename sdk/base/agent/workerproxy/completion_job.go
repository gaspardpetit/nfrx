package workerproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
	"github.com/google/uuid"
)

const completionBodyLimit = 32 << 20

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
		resp, err := completionRequest(ctx, http.MethodPost, broker+base+route, cfg.ClientKey, offer.Lease, data)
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
	input, err := completionRequest(payloadCtx, http.MethodGet, broker+"/api/transfer/"+transfer.ChannelID, cfg.ClientKey, "", nil)
	if err != nil {
		fail("completion_payload_unavailable")
		return
	}
	body, err := readCompletionBody(input.Body)
	stopPayload()
	if err != nil || input.StatusCode != http.StatusOK {
		fail("completion_payload_unavailable")
		return
	}
	var meta struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
		Tier   string `json:"service_tier"`
	}
	if json.Unmarshal(body, &meta) != nil || meta.Model != offer.Model || meta.Stream ||
		(meta.Tier != "" && meta.Tier != "flex") {
		fail("invalid_completion_payload")
		return
	}
	if post(ctx, "/status", map[string]string{"state": "running"}, nil) != nil {
		fail("completion_start_failed")
		return
	}
	resp, err := completionRequest(ctx, http.MethodPost, cfg.BaseURL+req.Path, cfg.APIKey, "", body)
	if err != nil {
		fail("completion_upstream_unavailable")
		return
	}
	result, err := readCompletionBody(resp.Body)
	if err != nil || !json.Valid(result) {
		fail("invalid_completion_response")
		return
	}
	var usage struct {
		Usage struct {
			Input      uint64 `json:"input_tokens"`
			Output     uint64 `json:"output_tokens"`
			Prompt     uint64 `json:"prompt_tokens"`
			Completion uint64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(result, &usage)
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
	upload, err := completionRequest(deliveryCtx, http.MethodPost, broker+"/api/transfer/"+transfer.ChannelID, cfg.ClientKey, "", result)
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

func completionRequest(ctx context.Context, method, target, key, lease string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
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

func readCompletionBody(body io.ReadCloser) ([]byte, error) {
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, completionBodyLimit+1))
	if len(data) > completionBodyLimit {
		return nil, errors.New("completion body exceeds limit")
	}
	return data, err
}
