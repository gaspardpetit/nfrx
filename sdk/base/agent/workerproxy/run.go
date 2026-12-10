package workerproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gaspardpetit/nfrx/core/logx"
	reconnect "github.com/gaspardpetit/nfrx/core/reconnect"
	ctrl "github.com/gaspardpetit/nfrx/sdk/api/control"
	"github.com/gaspardpetit/nfrx/sdk/base/agent"
	dr "github.com/gaspardpetit/nfrx/sdk/base/agent/drain"
)

// Run starts the generic worker HTTP-proxy agent using the provided config.
func Run(ctx context.Context, cfg Config) error {
	if cfg.ClientID == "" {
		cfg.ClientID = time.Now().Format("20060102150405")
	}
	logx.Log.Info().Str("worker_id", cfg.ClientID).Str("worker_name", cfg.ClientName).Msg("worker id assigned")
	// Start advertising with zero concurrency until backend health is known
	SetWorkerInfo(cfg.ClientID, cfg.ClientName, 0)
	SetState("not_ready")
	SetConnectedToServer(false)
	SetAgentConfig(currentAgentConfig(cfg))
	// Start with backend unknown; probe will update
	SetConnectedToBackend(false)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Bridge shared drain state to local behavior and advertise transitions.
	statusUpdates := make(chan ctrl.StatusUpdateMessage, 16)
	dr.OnCheck(func() {
		if dr.IsDraining() {
			// Advertise draining with zero concurrency so the scheduler stops routing new work.
			SetState("draining")
			SetWorkerInfo(cfg.ClientID, cfg.ClientName, 0)
			su := ctrl.StatusUpdateMessage{Type: "status_update", Status: "draining", MaxConcurrency: 0}
			sendStatusUpdate(statusUpdates, su)
			triggerDrainCheck()
			return
		}
		s := GetState()
		newStatus := "disconnected"
		if s.ConnectedToServer {
			if s.CurrentJobs > 0 {
				newStatus = "connected_busy"
			} else {
				newStatus = "connected_idle"
			}
		}
		SetState(newStatus)
		su := ctrl.StatusUpdateMessage{Type: "status_update", Status: "idle", MaxConcurrency: s.MaxConcurrency}
		sendStatusUpdate(statusUpdates, su)
	})

	if cfg.StatusAddr != "" {
		if _, err := StartStatusServer(ctx, cfg.StatusAddr, cfg.TokenBasename, cfg.ConfigFile, cfg.DrainTimeout, cancel); err != nil {
			return err
		}
	}
	if cfg.MetricsAddr != "" {
		if _, err := StartMetricsServer(ctx, cfg.MetricsAddr); err != nil {
			return err
		}
	}

	// Probe backend health. Perform an initial synchronous probe (if provided)
	// so our first registration reflects accurate readiness/concurrency, then
	// continue probing periodically in the background. When no probe is
	// provided, assume the backend is ready and advertise the configured
	// concurrency to avoid permanently-disabled workers.
	interval := cfg.ProbeInterval
	if interval <= 0 {
		interval = 20 * time.Second
	}
	if cfg.ProbeFunc != nil {
		// Initial probe with short timeout to populate state before connecting
		_ = probeBackend(ctx, cfg, statusUpdates)
		startBackendMonitor(ctx, cfg, statusUpdates, interval)
	} else {
		// No probe configured: mark backend as ready with configured concurrency
		SetConnectedToBackend(true)
		SetWorkerInfo(cfg.ClientID, cfg.ClientName, cfg.MaxConcurrency)
		SetLabels(nil)
		SetLastError("")
	}

	return agent.RunWithReconnect(ctx, cfg.Reconnect, func(runCtx context.Context) error {
		SetState("connecting")
		SetConnectedToServer(false)
		_, err := connectAndServe(runCtx, cancel, cfg, statusUpdates)
		return err
	})
}

// Periodic health check for the upstream backend
func startBackendMonitor(ctx context.Context, cfg Config, ch chan<- ctrl.StatusUpdateMessage, interval time.Duration) {
	go monitorBackend(ctx, cfg, ch, interval)
}

func monitorBackend(ctx context.Context, cfg Config, ch chan<- ctrl.StatusUpdateMessage, interval time.Duration) {
	attempt := 0
	for {
		err := probeBackend(ctx, cfg, ch)
		if err != nil {
			if !cfg.Reconnect {
				return
			}
			delay := reconnect.Delay(attempt)
			attempt++
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		} else {
			attempt = 0
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}
}

func probeBackend(ctx context.Context, cfg Config, ch chan<- ctrl.StatusUpdateMessage) error {
	// Custom probe hook takes precedence
	if cfg.ProbeFunc != nil {
		healthTO := 10 * time.Second
		if cfg.RequestTimeout > 0 && cfg.RequestTimeout < healthTO {
			healthTO = cfg.RequestTimeout
		}
		pctx, cancel := context.WithTimeout(ctx, healthTO)
		defer cancel()
		res, err := cfg.ProbeFunc(pctx)
		if err != nil || !res.Ready {
			was := GetState().ConnectedToBackend
			SetConnectedToBackend(false)
			SetWorkerInfo(cfg.ClientID, cfg.ClientName, 0)
			SetLabels(nil)
			SetState("not_ready")
			if err != nil {
				SetLastError(err.Error())
			}
			if was {
				logx.Log.Warn().Err(err).Msg("backend probe failed; became not_ready")
			} else {
				logx.Log.Warn().Err(err).Msg("backend probe failed")
			}
			msg := ctrl.StatusUpdateMessage{Type: "status_update", MaxConcurrency: 0, Status: "not_ready"}
			sendStatusUpdate(ch, msg)
			return errIfNil(err, nil)
		}
		// Ready
		agentConfigChanged := MergeAgentConfig(res.AgentConfig)
		prevConnected := GetState().ConnectedToBackend
		prevModels := append([]string(nil), GetState().Labels...)
		prevMaxC := GetState().MaxConcurrency
		SetConnectedToBackend(true)
		maxc := cfg.MaxConcurrency
		if res.MaxConcurrency > 0 {
			maxc = res.MaxConcurrency
		}
		SetWorkerInfo(cfg.ClientID, cfg.ClientName, maxc)
		if len(res.Models) > 0 {
			SetLabels(res.Models)
		} else {
			SetLabels(nil)
		}
		if GetState().ConnectedToServer && !IsDraining() && GetState().CurrentJobs == 0 {
			SetState("connected_idle")
		}
		SetLastError("")
		// Notify on connectivity flip, models change, or concurrency change
		changed := !prevConnected
		if !changed {
			a := GetState().Labels
			b := prevModels
			if len(a) != len(b) {
				changed = true
			} else {
				for i := range a {
					if a[i] != b[i] {
						changed = true
						break
					}
				}
			}
		}
		if !changed && prevMaxC != maxc {
			changed = true
		}
		if !changed && agentConfigChanged {
			changed = true
		}
		if changed {
			logx.Log.Info().Int("models", len(GetState().Labels)).Msg("backend ready")
			msg := ctrl.StatusUpdateMessage{Type: "status_update", MaxConcurrency: GetState().MaxConcurrency, Models: GetState().Labels, Status: "idle", AgentConfig: res.AgentConfig}
			sendStatusUpdate(ch, msg)
		}
		return nil
	}
	// No probe configured
	return nil
}

func errIfNil(err error, resp *http.Response) error {
	if err != nil {
		return err
	}
	if resp != nil {
		return fmt.Errorf("status %s", resp.Status)
	}
	return fmt.Errorf("probe failed")
}

func connectAndServe(ctx context.Context, cancelAll context.CancelFunc, cfg Config, statusUpdates <-chan ctrl.StatusUpdateMessage) (bool, error) {
	connCtx, cancelConn := context.WithCancel(ctx)
	// When a client key is configured, send it as an Authorization bearer header for proxies expecting header-based auth
	var dialOpts *websocket.DialOptions
	hasAuth := false
	if cfg.ClientKey != "" {
		hdr := make(http.Header)
		hdr.Set("Authorization", "Bearer "+cfg.ClientKey)
		dialOpts = &websocket.DialOptions{HTTPHeader: hdr}
		hasAuth = true
	}
	logx.Log.Info().Str("server", cfg.ServerURL).Bool("auth_header", hasAuth).Msg("dialing server")
	// Bound the WebSocket handshake so we don't hang indefinitely behind misconfigured proxies.
	dctx, cancelDial := context.WithTimeout(connCtx, 15*time.Second)
	defer cancelDial()
	ws, resp, err := websocket.Dial(dctx, cfg.ServerURL, dialOpts)
	if err != nil {
		if resp != nil {
			// Log status and a subset of headers to help diagnose proxy issues
			lvl := logx.Log.Warn()
			if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				lvl = logx.Log.Error()
			}
			lvl.Err(err).Str("server", cfg.ServerURL).Int("status", resp.StatusCode).Interface("headers", resp.Header).Msg("websocket dial failed")
		} else {
			logx.Log.Warn().Err(err).Str("server", cfg.ServerURL).Msg("websocket dial failed")
		}
		cancelConn()
		SetLastError(err.Error())
		SetState("error")
		return false, err
	}
	// Disable default 32KiB read limit to allow large control messages
	ws.SetReadLimit(-1)
	defer func() { _ = ws.Close(websocket.StatusInternalError, "closing") }()
	logx.Log.Info().Str("server", cfg.ServerURL).Msg("websocket connected; awaiting register ack")
	SetConnectedToServer(false)
	SetState("registering")
	SetLastError("")

	// Populate AgentConfig for extensible values
	agentCfg := currentAgentConfig(cfg)
	regMsg := ctrl.RegisterMessage{Type: "register", CompletionJobs: cfg.CompletionJobs && completionBrokerURL(cfg.ServerURL) != "", WorkerID: cfg.ClientID, WorkerName: cfg.ClientName, Models: GetState().Labels, MaxConcurrency: GetState().MaxConcurrency, AgentConfig: agentCfg}
	vi := GetVersionInfo()
	regMsg.Version = vi.Version
	regMsg.BuildSHA = vi.BuildSHA
	regMsg.BuildDate = vi.BuildDate
	b, _ := json.Marshal(regMsg)
	if err := ws.Write(connCtx, websocket.MessageText, b); err != nil {
		cancelConn()
		SetLastError(err.Error())
		SetState("error")
		return false, err
	}
	markRegistered := func(workerID, workerName, status string) {
		SetConnectedToServer(true)
		if GetState().CurrentJobs > 0 {
			SetState("connected_busy")
		} else {
			SetState("connected_idle")
		}
		logx.Log.Info().Str("server", cfg.ServerURL).Str("worker_id", workerID).Str("worker_name", workerName).Str("status", status).Msg("registered with server")
	}
	var firstData []byte
	legacyAckFallback := false
	ackCtx, cancelAck := context.WithTimeout(connCtx, 15*time.Second)
	defer cancelAck()
	_, ackData, err := ws.Read(ackCtx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ackCtx.Err(), context.DeadlineExceeded) {
			legacyAckFallback = true
			markRegistered(cfg.ClientID, cfg.ClientName, "legacy")
		} else {
			cancelConn()
			SetLastError(err.Error())
			SetState("error")
			return false, err
		}
	}
	if !legacyAckFallback {
		var ack ctrl.RegisterAckMessage
		if err := json.Unmarshal(ackData, &ack); err != nil {
			firstData = ackData
			markRegistered(cfg.ClientID, cfg.ClientName, "legacy")
		} else if ack.Type == "register_ack" {
			markRegistered(ack.WorkerID, ack.WorkerName, ack.Status)
		} else {
			firstData = ackData
			markRegistered(cfg.ClientID, cfg.ClientName, "legacy")
		}
	}

	sendCh := make(chan []byte, 16)
	var senderWG sync.WaitGroup
	go func() {
		defer cancelConn()
		for {
			select {
			case msg, ok := <-sendCh:
				if !ok {
					return
				}
				if err := ws.Write(connCtx, websocket.MessageText, msg); err != nil {
					return
				}
			case <-connCtx.Done():
				return
			}
		}
	}()
	senderWG.Add(1)
	go func() {
		defer senderWG.Done()
		for {
			select {
			case su := <-statusUpdates:
				// Merge baseline agent config if not provided
				if su.AgentConfig == nil {
					su.AgentConfig = map[string]string{}
				}
				for k, v := range currentAgentConfig(cfg) {
					if _, ok := su.AgentConfig[k]; !ok {
						su.AgentConfig[k] = v
					}
				}
				if len(su.Models) == 0 {
					su.Models = GetState().Labels
				}
				mb, _ := json.Marshal(su)
				sendMsg(connCtx, sendCh, mb)
			case <-connCtx.Done():
				return
			}
		}
	}()
	senderWG.Add(1)
	go func() {
		defer senderWG.Done()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case t := <-ticker.C:
				hb := ctrl.HeartbeatMessage{Type: "heartbeat", TS: t.Unix()}
				if cfg.HeartbeatSampleFunc != nil {
					sample, err := cfg.HeartbeatSampleFunc()
					hb.HostGPUPercent = sample.HostGPUPercent
					hb.HostCPUPercent = sample.HostCPUPercent
					hb.HostRAMUsedPercent = sample.HostRAMUsedPercent
					if err != nil {
						logx.Log.Warn().Err(err).Msg("heartbeat telemetry sample failed")
					}
				}
				if hb.HostGPUPercent == nil {
					hb.HostGPUPercent = sampleHostGPUPercent()
				}
				bb, _ := json.Marshal(hb)
				sendMsg(connCtx, sendCh, bb)
				SetLastHeartbeat(t)
			}
		}
	}()

	checkDrain := func() {
		if connCtx.Err() != nil {
			return
		}
		if IsDraining() && GetState().CurrentJobs == 0 {
			SetState("terminating")
			logx.Log.Info().Msg("agent drained; closing connection")
			go func() { _ = ws.Close(websocket.StatusNormalClosure, "drained") }()
			cancelConn()
			cancelAll()
		}
	}
	setDrainCheck(checkDrain)
	defer setDrainCheck(nil)
	checkDrain()

	// Shared cancel registry for in-flight proxy requests
	reqCancels := make(map[string]context.CancelFunc)
	var jobMu sync.Mutex

	for {
		var data []byte
		if firstData != nil {
			data = firstData
			firstData = nil
		} else {
			_, data, err = ws.Read(connCtx)
			if err != nil {
				SetConnectedToServer(false)
				var ce websocket.CloseError
				if errors.As(err, &ce) {
					lvl := logx.Log.Error()
					if ce.Code == websocket.StatusNormalClosure || ce.Code == websocket.StatusGoingAway {
						lvl = logx.Log.Warn()
					}
					lvl.Int("code", int(ce.Code)).Str("reason", ce.Reason).Msg("server connection closed")
				} else {
					logx.Log.Error().Err(err).Msg("server read error")
				}
				if IsDraining() {
					return true, nil
				}
				SetLastError(err.Error())
				SetState("error")
				return true, err
			}
		}
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			logx.Log.Warn().Err(err).Str("body", summarizeBody(data, 512)).Msg("server message decode failed")
			continue
		}
		switch env.Type {
		case "http_proxy_request":
			var hr ctrl.HTTPProxyRequestMessage
			if err := json.Unmarshal(data, &hr); err != nil {
				logx.Log.Warn().Err(err).Str("type", env.Type).Str("body", summarizeBody(data, 512)).Msg("server message decode failed")
				continue
			}
			if IsDraining() {
				h := ctrl.HTTPProxyResponseHeadersMessage{Type: "http_proxy_response_headers", RequestID: hr.RequestID, Status: 503, Headers: map[string]string{"Content-Type": "application/json"}}
				hb, _ := json.Marshal(h)
				sendMsg(connCtx, sendCh, hb)
				end := ctrl.HTTPProxyResponseEndMessage{Type: "http_proxy_response_end", RequestID: hr.RequestID, Error: &ctrl.HTTPProxyError{Code: "worker_draining", Message: "worker is draining"}}
				eb, _ := json.Marshal(end)
				sendMsg(connCtx, sendCh, eb)
				continue
			}
			if hr.CompletionJob != nil {
				jobCtx, cancel := context.WithCancel(connCtx)
				jobMu.Lock()
				reqCancels[hr.RequestID] = cancel
				jobMu.Unlock()
				IncJobs()
				go func() {
					defer cancel()
					defer func() {
						jobMu.Lock()
						delete(reqCancels, hr.RequestID)
						jobMu.Unlock()
					}()
					defer func() {
						_ = DecJobs()
						checkDrain()
					}()
					handleCompletionJob(jobCtx, connCtx, cfg, sendCh, hr)
				}()
				continue
			}
			go handleHTTPProxy(connCtx, cfg, sendCh, hr, reqCancels, &jobMu, checkDrain)
		case "http_proxy_cancel":
			var hc ctrl.HTTPProxyCancelMessage
			if err := json.Unmarshal(data, &hc); err == nil {
				jobMu.Lock()
				if cancel, ok := reqCancels[hc.RequestID]; ok {
					cancel()
					delete(reqCancels, hc.RequestID)
				}
				jobMu.Unlock()
			} else {
				logx.Log.Warn().Err(err).Str("type", env.Type).Str("body", summarizeBody(data, 512)).Msg("server message decode failed")
			}
		case "session_replaced":
			var replaced ctrl.SessionReplacedMessage
			if err := json.Unmarshal(data, &replaced); err == nil {
				logx.Log.Warn().Str("worker_id", replaced.WorkerID).Str("worker_name", replaced.WorkerName).Str("reason", replaced.Reason).Msg("worker session replaced by another connection")
				SetLastError("session replaced by another connection")
				SetConnectedToServer(false)
				SetState("error")
				return true, fmt.Errorf("worker session replaced: %s", replaced.Reason)
			} else {
				logx.Log.Warn().Err(err).Str("type", env.Type).Str("body", summarizeBody(data, 512)).Msg("server message decode failed")
			}
		}
	}
}

func sendStatusUpdate(ch chan<- ctrl.StatusUpdateMessage, msg ctrl.StatusUpdateMessage) {
	if ch == nil {
		return
	}
	select {
	case ch <- msg:
	default:
	}
}
func sendMsg(ctx context.Context, ch chan<- []byte, msg []byte) { agent.Send(ctx, ch, msg) }

func currentAgentConfig(cfg Config) map[string]string {
	merged := map[string]string{}
	for k, v := range cfg.AgentConfig {
		merged[k] = v
	}
	for k, v := range GetAgentConfig() {
		merged[k] = v
	}
	if cfg.AgentConfigFunc != nil {
		for k, v := range cfg.AgentConfigFunc() {
			merged[k] = v
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}
