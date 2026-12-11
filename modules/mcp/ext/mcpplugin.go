package mcp

import (
	"net/http"
	"time"

	opt "github.com/gaspardpetit/nfrx/core/options"
	"github.com/gaspardpetit/nfrx/modules/mcp/ext/adapters"
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	"github.com/gaspardpetit/nfrx/sdk/base/inflight"
	baseplugin "github.com/gaspardpetit/nfrx/sdk/base/plugin"
	"github.com/gaspardpetit/nfrx/sdk/base/tunnel"
	"github.com/go-chi/chi/v5"
)

// Plugin implements the MCP relay as a plugin.
type Plugin struct {
	baseplugin.Base
	reg       *tunnel.Registry
	srvOpts   spi.Options
	clientKey string
}

// New constructs a new MCP plugin using the common server options.
func New(
	state spi.ServerState,
	connect http.Handler,
	workers spi.WorkerRegistry,
	sched spi.Scheduler,
	metrics spi.Metrics,
	stateProvider func() any,
	version, sha, date string,
	opts spi.Options,
	authMW spi.Middleware,
) *Plugin {
	// Build broker config from plugin options if provided
	var cfg struct {
		MaxReqBytes             int64
		MaxRespBytes            int64
		Heartbeat, DeadAfter    time.Duration
		MaxConcurrencyPerClient int
	}
	po := opts.PluginOptions
	id := Descriptor().ID
	// Only set fields when plugin options are provided; leave zero to allow env defaults in broker
	cfg.MaxReqBytes = opt.Int64(po, id, "max_req_bytes", 10*1024*1024)
	cfg.MaxRespBytes = opt.Int64(po, id, "max_resp_bytes", 10*1024*1024)
	hb := opt.Int(po, id, "ws_heartbeat_ms", 15000)
	dd := opt.Int(po, id, "ws_dead_after_ms", 45000)
	cfg.Heartbeat = time.Duration(hb) * time.Millisecond
	cfg.DeadAfter = time.Duration(dd) * time.Millisecond
	cfg.MaxConcurrencyPerClient = opt.Int(po, id, "max_concurrency_per_client", 16)
	reg := tunnel.New(tunnel.Config{Heartbeat: cfg.Heartbeat, DeadAfter: cfg.DeadAfter, MaxConcurrencyPerClient: cfg.MaxConcurrencyPerClient}, func() bool { return state != nil && state.IsDraining() })
	return &Plugin{Base: baseplugin.NewBase(Descriptor(), opts.PluginOptions[id]), reg: reg, srvOpts: opts, clientKey: opts.ClientKey}
}

// RegisterRoutes registers HTTP routes; MCP uses relay endpoints only.
func (p *Plugin) RegisterRoutes(r spi.Router) {
	// Register base descriptor endpoint at "/api/mcp/" and then specific endpoints
	p.Base.RegisterRoutes(r)
	r.Handle("/connect", p.reg.WSHandler(p.clientKey, adapters.MCPRegisterDecoder, adapters.MCPReadLoop, p.srvOpts.ClientHTTPRoles...))
	getID := func(req *http.Request) string { return chi.URLParam(req, "id") }
	r.Group(func(g spi.Router) {
		g.Use(inflight.DrainableMiddleware())
		g.Handle("/id/{id}", p.reg.HTTPHandler("mcp", getID, adapters.MCPAdapter{}, p.srvOpts.RequestTimeout, opt.Int64(p.srvOpts.PluginOptions, p.ID(), "max_req_bytes", 10*1024*1024), opt.Int64(p.srvOpts.PluginOptions, p.ID(), "max_resp_bytes", 10*1024*1024)))
	})
}

// RegisterMetrics registers Prometheus collectors; MCP has none currently.
func (p *Plugin) RegisterMetrics(reg spi.MetricsRegistry) {}

// RegisterState registers MCP state elements.
func (p *Plugin) RegisterState(reg spi.StateRegistry) {
	reg.Add(spi.StateElement{ID: p.ID(), Data: func() any {
		snapshot := p.reg.Snapshot()
		return struct {
			spi.MCPState
			Operations []tunnel.OperationSnapshot `json:"operations"`
		}{MCPState: adapters.TunnelStateToMCP(snapshot), Operations: snapshot.Operations}
	}, HTML: func() string {
		return `
<div class="mcp-view">
  <style>
    .mcp-view .table-scroll { max-height: min(55vh, 36rem); }
    .mcp-view thead th { position: sticky; top: 0; z-index: 1; }
  </style>
  <h3 id="mcp-operations-title">Operations</h3>
  <p class="muted">Totals count finished calls since broker startup. A returned JSON-RPC error counts as a relayed response.</p>
  <div class="table-scroll" tabindex="0" role="region" aria-labelledby="mcp-operations-title">
    <table class="overview-table">
      <thead><tr><th scope="col">Method</th><th scope="col" class="numeric">In flight</th>
        <th scope="col" class="numeric">Total finished</th><th scope="col" class="numeric">Relayed</th>
        <th scope="col" class="numeric">Relay failures</th><th scope="col" class="numeric">Canceled</th></tr></thead>
      <tbody class="mcp-operations"></tbody>
    </table>
  </div>
  <p class="empty mcp-operations-empty" hidden>No MCP operations recorded.</p>
  <h3 id="mcp-workers-title">Workers</h3>
  <div class="table-scroll" tabindex="0" role="region" aria-labelledby="mcp-workers-title">
    <table class="overview-table">
      <thead><tr><th scope="col">Worker</th><th scope="col">Status</th>
        <th scope="col" class="numeric">In flight</th><th scope="col">Active operations</th></tr></thead>
      <tbody class="mcp-workers"></tbody>
    </table>
  </div>
  <p class="empty mcp-workers-empty" hidden>No MCP workers connected.</p>
  <script>(function(){
    const root = document.currentScript.closest('.mcp-view');
    const number = new Intl.NumberFormat();
    function fillTable(key, rows) {
      const fragment = document.createDocumentFragment();
      for (const [label, ...values] of rows) {
        const row = document.createElement('tr');
        const heading = document.createElement('th');
        heading.scope = 'row';
        heading.className = 'name';
        heading.textContent = label;
        row.append(heading);
        for (const value of values) {
          const cell = document.createElement('td');
          const numeric = typeof value === 'number';
          if (numeric) cell.className = 'numeric';
          cell.textContent = numeric ? number.format(value) : value;
          row.append(cell);
        }
        fragment.append(row);
      }
      root.querySelector('.mcp-' + key).replaceChildren(fragment);
      root.querySelector('.mcp-' + key + '-empty').hidden = rows.length > 0;
    }

    window.NFRX.registerRenderer('mcp', state => {
      fillTable('workers', (state.clients || []).map(worker => [
        worker.name && worker.name !== worker.id ? worker.name + ' · ' + worker.id : worker.id,
        worker.inflight > 0 ? 'Working' : 'Idle', worker.inflight || 0,
        Object.entries(worker.functions || {}).filter(([, count]) => count > 0)
          .map(([method, count]) => method + ' (' + number.format(count) + ')').join(', ') || '—',
      ]));
      fillTable('operations', (state.operations || []).map(op => [
        op.method, op.inflight, op.calls, op.completed, op.failed, op.canceled,
      ]));
    });
  })();</script>
</div>`
	}})
}

// Registry exposes the underlying tunnel registry for tests.
func (p *Plugin) Registry() *tunnel.Registry { return p.reg }

var _ spi.Plugin = (*Plugin)(nil)
