package worker

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/gaspardpetit/nfrx/core/logx"
	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	"strconv"
)

// WSHandler handles incoming client websocket connections for worker-style agents.
// Authorization is granted when either the provided clientKey matches the registering key
// or when the HTTP request contains X-User-Roles with any role listed in allowedRoles.
func WSHandler(reg *Registry, metrics *MetricsRegistry, clientKey string, state spi.ServerState, allowedRoles ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Reject new worker connections when server is draining
		if state != nil && state.IsDraining() {
			http.Error(w, "draining", http.StatusServiceUnavailable)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			logx.Log.Error().Err(err).Str("remote", r.RemoteAddr).Msg("ws accept")
			return
		}
		// Disable default 32KiB read limit to support large messages
		c.SetReadLimit(-1)
		ctx := r.Context()
		defer func() { _ = c.Close(websocket.StatusInternalError, "server error") }()

		_, data, err := c.Read(ctx)
		if err != nil {
			logx.Log.Error().Err(err).Str("remote", r.RemoteAddr).Msg("ws read register")
			return
		}
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &env); err != nil || env.Type != "register" {
			logx.Log.Warn().Err(err).Str("remote", r.RemoteAddr).Int("body_bytes", len(data)).Msg("ws invalid first message; expected register")
			if evt := logx.Log.Debug(); evt.Enabled() {
				evt.Err(err).Str("remote", r.RemoteAddr).Bytes("body", data).Msg("ws invalid first message detail")
			}
			_ = c.Close(websocket.StatusPolicyViolation, "expected register")
			return
		}
		var rm ctrl.RegisterMessage
		if err := json.Unmarshal(data, &rm); err != nil {
			logx.Log.Error().Err(err).Str("remote", r.RemoteAddr).Int("body_bytes", len(data)).Msg("ws decode register")
			if evt := logx.Log.Debug(); evt.Enabled() {
				evt.Err(err).Str("remote", r.RemoteAddr).Bytes("body", data).Msg("ws decode register detail")
			}
			return
		}
		// Authorize via header roles or bearer token; if no expected key is configured, allow
		authorized := clientKey == "" || hasAnyAllowedRole(r.Header.Get("X-User-Roles"), allowedRoles) || checkBearer(r.Header.Get("Authorization"), clientKey)
		if !authorized {
			logx.Log.Warn().Str("remote", r.RemoteAddr).Str("worker_id", rm.WorkerID).Str("worker_name", rm.WorkerName).Msg("ws unauthorized register")
			_ = c.Close(websocket.StatusPolicyViolation, "unauthorized")
			return
		}

		name := rm.WorkerName
		if name == "" {
			if len(rm.WorkerID) >= 8 {
				name = rm.WorkerID[:8]
			} else if rm.WorkerID != "" {
				name = rm.WorkerID
			} else {
				name = strings.Split(r.RemoteAddr, ":")[0]
			}
		}
		prefBatch := 0
		if rm.AgentConfig != nil {
			if s, ok := rm.AgentConfig["embedding_batch_size"]; ok {
				if v, err := strconv.Atoi(s); err == nil {
					prefBatch = v
				}
			}
		}
		wk := &Worker{CompletionJobs: rm.CompletionJobs, ID: rm.WorkerID, Name: name, Labels: map[string]bool{}, MaxConcurrency: rm.MaxConcurrency, PreferredBatchSize: prefBatch, InFlight: 0, LastHeartbeat: time.Now(), Conn: c, Send: make(chan interface{}, 32), Jobs: make(map[string]chan interface{})}
		for _, m := range rm.Models {
			wk.Labels[m] = true
		}
		// Add worker and update server readiness if this is the first one.
		// When a duplicate worker ID reconnects, replace the old session and
		// close its channels so the stale socket handler exits promptly.
		replaced := reg.Add(wk)
		if replaced != nil && replaced != wk {
			logx.Log.Warn().Str("worker_id", wk.ID).Str("worker_name", wk.Name).Msg("replaced existing worker session")
			replaceWorker(replaced)
		}
		if state != nil && reg.WorkerCount() == 1 {
			// First worker became available: mark server as ready
			state.SetStatus("ready")
		}
		metrics.UpsertWorker(wk.ID, wk.Name, rm.Version, rm.BuildSHA, rm.BuildDate, rm.MaxConcurrency, prefBatch, rm.Models)
		metrics.SetWorkerHostInfo(wk.ID, rm.AgentConfig)
		status := StatusIdle
		if rm.MaxConcurrency == 0 {
			status = StatusNotReady
		}
		metrics.SetWorkerStatus(wk.ID, status)
		logx.Log.Info().Str("worker_id", wk.ID).Str("worker_name", wk.Name).Int("label_count", len(wk.Labels)).Msg("registered")
		defer func() {
			removed := reg.RemoveIfSame(wk.ID, wk)
			if removed {
				metrics.RemoveWorker(wk.ID)
			}
			// If no workers remain and we're not draining, mark server not_ready
			if state != nil && !state.IsDraining() && reg.WorkerCount() == 0 {
				state.SetStatus("not_ready")
			}
		}()
		ack := ctrl.RegisterAckMessage{Type: "register_ack", WorkerID: wk.ID, WorkerName: wk.Name, Models: rm.Models, MaxConcurrency: rm.MaxConcurrency, Status: string(status)}
		if b, err := json.Marshal(ack); err == nil {
			if err := c.Write(ctx, websocket.MessageText, b); err != nil {
				logx.Log.Error().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Msg("ws write register ack")
				return
			}
		}

		sendCh := wk.SendChan()
		go func() {
			for msg := range sendCh {
				b, err := json.Marshal(msg)
				if err != nil {
					continue
				}
				if err := c.Write(ctx, websocket.MessageText, b); err != nil {
					logx.Log.Error().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Msg("ws write")
					return
				}
			}
		}()

		for {
			_, msg, err := c.Read(ctx)
			if err != nil {
				var ce websocket.CloseError
				if errors.As(err, &ce) {
					lvl := logx.Log.Info()
					if ce.Code != websocket.StatusNormalClosure && ce.Code != websocket.StatusGoingAway {
						lvl = logx.Log.Error()
					}
					lvl.Str("worker_id", wk.ID).Str("worker_name", wk.Name).Int("code", int(ce.Code)).Str("reason", ce.Reason).Msg("disconnected")
				} else {
					logx.Log.Error().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Msg("disconnected")
				}
				return
			}
			var env struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(msg, &env); err != nil {
				logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Int("body_bytes", len(msg)).Msg("ws decode message")
				if evt := logx.Log.Debug(); evt.Enabled() {
					evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Bytes("body", msg).Msg("ws decode message detail")
				}
				continue
			}
			switch env.Type {
			case "heartbeat":
				var m ctrl.HeartbeatMessage
				if err := json.Unmarshal(msg, &m); err == nil {
					reg.UpdateHeartbeat(wk.ID)
					metrics.RecordHeartbeatWithGPU(wk.ID, m.HostCPUPercent, m.HostRAMUsedPercent, m.HostGPUPercent)
				} else {
					logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Int("body_bytes", len(msg)).Msg("ws decode message")
					if evt := logx.Log.Debug(); evt.Enabled() {
						evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Bytes("body", msg).Msg("ws decode message detail")
					}
				}
			case "status_update":
				var m ctrl.StatusUpdateMessage
				if err := json.Unmarshal(msg, &m); err == nil {
					wk.mu.Lock()
					wk.MaxConcurrency = m.MaxConcurrency
					prefBatch := 0
					if m.AgentConfig != nil {
						if s, ok := m.AgentConfig["embedding_batch_size"]; ok {
							if v, err := strconv.Atoi(s); err == nil {
								prefBatch = v
							}
						}
					}
					wk.PreferredBatchSize = prefBatch
					if m.Models != nil {
						wk.Labels = map[string]bool{}
						for _, mm := range m.Models {
							wk.Labels[mm] = true
						}
					}
					wk.mu.Unlock()
					metrics.UpdateWorker(wk.ID, m.MaxConcurrency, prefBatch, m.Models)
					if m.AgentConfig != nil {
						metrics.SetWorkerHostInfo(wk.ID, m.AgentConfig)
					}
					if m.Status != "" {
						metrics.SetWorkerStatus(wk.ID, WorkerStatus(m.Status))
					}
				} else {
					logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Int("body_bytes", len(msg)).Msg("ws decode message")
					if evt := logx.Log.Debug(); evt.Enabled() {
						evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Bytes("body", msg).Msg("ws decode message detail")
					}
				}
			case "job_chunk":
				var m ctrl.JobChunkMessage
				if err := json.Unmarshal(msg, &m); err == nil {
					wk.mu.Lock()
					ch, ok := wk.Jobs[m.JobID]
					wk.mu.Unlock()
					if ok {
						ch <- m
					}
				} else {
					logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Int("body_bytes", len(msg)).Msg("ws decode message")
					if evt := logx.Log.Debug(); evt.Enabled() {
						evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Bytes("body", msg).Msg("ws decode message detail")
					}
				}
			case "job_result":
				var m ctrl.JobResultMessage
				if err := json.Unmarshal(msg, &m); err == nil {
					wk.mu.Lock()
					ch, ok := wk.Jobs[m.JobID]
					if ok {
						delete(wk.Jobs, m.JobID)
					}
					wk.mu.Unlock()
					if ok {
						ch <- m
						close(ch)
					}
				} else {
					logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Int("body_bytes", len(msg)).Msg("ws decode message")
					if evt := logx.Log.Debug(); evt.Enabled() {
						evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Bytes("body", msg).Msg("ws decode message detail")
					}
				}
			case "job_error":
				var m ctrl.JobErrorMessage
				if err := json.Unmarshal(msg, &m); err == nil {
					wk.mu.Lock()
					ch, ok := wk.Jobs[m.JobID]
					if ok {
						delete(wk.Jobs, m.JobID)
					}
					wk.mu.Unlock()
					if ok {
						ch <- m
						close(ch)
					}
				} else {
					logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Int("body_bytes", len(msg)).Msg("ws decode message")
					if evt := logx.Log.Debug(); evt.Enabled() {
						evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Bytes("body", msg).Msg("ws decode message detail")
					}
				}
			case "completion_job_generated":
				var m ctrl.CompletionJobGeneratedMessage
				if json.Unmarshal(msg, &m) == nil {
					wk.mu.Lock()
					if ch := wk.Jobs[m.RequestID]; ch != nil {
						select {
						case ch <- m:
						default:
						}
					}
					wk.mu.Unlock()
				}
			case "http_proxy_response_headers":
				var m ctrl.HTTPProxyResponseHeadersMessage
				if err := json.Unmarshal(msg, &m); err == nil {
					wk.mu.Lock()
					ch, ok := wk.Jobs[m.RequestID]
					wk.mu.Unlock()
					if ok {
						ch <- m
					}
				} else {
					logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Int("body_bytes", len(msg)).Msg("ws decode message")
					if evt := logx.Log.Debug(); evt.Enabled() {
						evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Bytes("body", msg).Msg("ws decode message detail")
					}
				}
			case "http_proxy_response_chunk":
				var m ctrl.HTTPProxyResponseChunkMessage
				if err := json.Unmarshal(msg, &m); err == nil {
					wk.mu.Lock()
					ch, ok := wk.Jobs[m.RequestID]
					wk.mu.Unlock()
					if ok {
						ch <- m
					}
				} else {
					logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Int("body_bytes", len(msg)).Msg("ws decode message")
					if evt := logx.Log.Debug(); evt.Enabled() {
						evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Bytes("body", msg).Msg("ws decode message detail")
					}
				}
			case "http_proxy_response_end":
				var m ctrl.HTTPProxyResponseEndMessage
				if err := json.Unmarshal(msg, &m); err == nil {
					wk.mu.Lock()
					ch, ok := wk.Jobs[m.RequestID]
					if ok {
						delete(wk.Jobs, m.RequestID)
					}
					wk.mu.Unlock()
					if ok {
						ch <- m
						close(ch)
					}
				} else {
					logx.Log.Warn().Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Int("body_bytes", len(msg)).Msg("ws decode message")
					if evt := logx.Log.Debug(); evt.Enabled() {
						evt.Err(err).Str("worker_id", wk.ID).Str("worker_name", wk.Name).Str("type", env.Type).Bytes("body", msg).Msg("ws decode message detail")
					}
				}
			default:
				logx.Log.Debug().Str("type", env.Type).Str("worker_id", wk.ID).Msg("ws unknown message type")
			}
		}
	}
}

func hasAnyAllowedRole(header string, allowed []string) bool {
	if header == "" || len(allowed) == 0 {
		return false
	}
	m := map[string]struct{}{}
	for _, r := range allowed {
		rr := strings.TrimSpace(r)
		if rr != "" {
			m[rr] = struct{}{}
		}
	}
	for _, it := range strings.Split(header, ",") {
		if _, ok := m[strings.TrimSpace(it)]; ok {
			return true
		}
	}
	return false
}

func checkBearer(authHeader, expected string) bool {
	if expected == "" {
		return false
	}
	ah := strings.TrimSpace(authHeader)
	if ah == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(ah), "bearer ") {
		tok := strings.TrimSpace(ah[7:])
		return tok == expected
	}
	return false
}
