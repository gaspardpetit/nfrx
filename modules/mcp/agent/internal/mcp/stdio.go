package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	protocol "github.com/mark3labs/mcp-go/mcp"

	"github.com/gaspardpetit/nfrx/modules/mcp/agent/internal/mcpclient"
)

// A relay owns one initialized child. Broker request IDs are local to each
// caller, so allocate a separate ID space for the shared child connection.
type stdioProvider struct {
	ctx    context.Context
	config mcpclient.StdioConfig

	mu     sync.Mutex
	conn   mcpclient.Connector
	cancel context.CancelFunc
	init   *protocol.InitializeResult
	nextID int64
}

func (p *stdioProvider) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reset()
}

// reset is called with the mutex held.
func (p *stdioProvider) reset() {
	if p.conn != nil {
		p.cancel()
		_ = p.conn.Close()
		p.conn = nil
	}
}

// A transport write can block before it checks the request context. Closing
// the child connection independently releases the pipe and lets reset finish.
func (p *stdioProvider) interruptOnCancel(ctx context.Context) func() bool {
	conn, cancel := p.conn, p.cancel
	return context.AfterFunc(ctx, func() {
		cancel()
		_ = conn.Close()
	})
}

func (p *stdioProvider) connect(ctx context.Context) error {
	conn, err := mcpclient.NewStdioConnector(p.config)
	if err != nil {
		return err
	}
	childCtx, cancel := context.WithCancel(p.ctx)
	p.conn, p.cancel = conn, cancel
	if err := conn.Start(childCtx); err != nil {
		p.reset()
		return err
	}
	initCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	interrupt := p.interruptOnCancel(initCtx)
	p.init, err = conn.Initialize(initCtx, protocol.InitializeRequest{
		Params: protocol.InitializeParams{
			ProtocolVersion: protocol.LATEST_PROTOCOL_VERSION,
			ClientInfo:      protocol.Implementation{Name: "nfrx-mcp", Version: "1"},
		},
	})
	if !interrupt() {
		err = initCtx.Err()
	}
	if err != nil {
		p.reset()
	}
	return err
}

func (p *stdioProvider) call(ctx context.Context, payload []byte) ([]byte, error) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.conn == nil {
		if err := p.connect(ctx); err != nil {
			return nil, err
		}
	}
	response := struct {
		JSONRPC string                        `json:"jsonrpc"`
		ID      json.RawMessage               `json:"id"`
		Result  any                           `json:"result,omitempty"`
		Error   *protocol.JSONRPCErrorDetails `json:"error,omitempty"`
	}{JSONRPC: protocol.JSONRPC_VERSION, ID: req.ID}

	switch req.Method {
	case "initialize":
		response.Result = p.init
	case "notifications/initialized":
		// The relay sends this once when it initializes the shared child.
		response.Result = struct{}{}
	default:
		p.nextID++
		interrupt := p.interruptOnCancel(ctx)
		reply, err := p.conn.Transport().SendRequest(ctx, transport.JSONRPCRequest{
			JSONRPC: protocol.JSONRPC_VERSION, ID: protocol.NewRequestId(p.nextID),
			Method: req.Method, Params: req.Params,
		})
		if !interrupt() {
			err = ctx.Err()
		}
		if err != nil {
			p.reset()
			return nil, err
		}
		response.Result, response.Error = reply.Result, reply.Error
		if reply.Error != nil {
			response.Result = nil
		}
	}
	return json.Marshal(response)
}
