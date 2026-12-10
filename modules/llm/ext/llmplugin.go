package llm

import (
	"context"
	"net/http"
	"time"

	opt "github.com/gaspardpetit/nfrx/core/options"
	llmadapt "github.com/gaspardpetit/nfrx/modules/llm/ext/adapters"
	"github.com/gaspardpetit/nfrx/modules/llm/ext/openai"
	"github.com/gaspardpetit/nfrx/sdk/api/spi"
	"github.com/gaspardpetit/nfrx/sdk/base/inflight"
	basemetrics "github.com/gaspardpetit/nfrx/sdk/base/metrics"
	baseplugin "github.com/gaspardpetit/nfrx/sdk/base/plugin"
	baseworker "github.com/gaspardpetit/nfrx/sdk/base/worker"
)

// Plugin implements the llm subsystem as a plugin.
type Plugin struct {
	baseplugin.Base
	// internal control plane
	reg     *baseworker.Registry
	mxreg   *baseworker.MetricsRegistry
	sch     *baseworker.ScoreThenLeastBusyScheduler
	queue   *openai.CompletionQueue
	reserve int

	// dependency-injected server state + options
	srvState spi.ServerState
	authMW   spi.Middleware
	srvOpts  spi.Options
}

// RegisterRoutes wires the HTTP endpoints.
func (p *Plugin) RegisterRoutes(r spi.Router) {
	// Register base descriptor endpoint at "/api/llm/" and then mount specific endpoints
	p.Base.RegisterRoutes(r)
	// Mount LLM worker connect endpoint owned by the extension
	r.Handle("/connect", baseworker.WSHandler(p.reg, p.mxreg, p.srvOpts.ClientKey, p.srvState, p.srvOpts.ClientHTTPRoles...))
	r.Group(func(g spi.Router) {
		// During server drain, reject new public API requests for this extension.
		if p.srvState != nil {
			g.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if p.srvState != nil && p.srvState.IsDraining() {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = w.Write([]byte(`{"error":"draining"}`))
						return
					}
					next.ServeHTTP(w, r)
				})
			})
		}
		if p.authMW != nil {
			g.Use(p.authMW)
		}
		g.Use(inflight.DrainableMiddleware())
		// Adapt shared options to OpenAI-specific options
		mpe := opt.Int(p.srvOpts.PluginOptions, p.ID(), "max_parallel_embeddings", 8)
		qus := opt.Int(p.srvOpts.PluginOptions, p.ID(), "queue_update_seconds", 10)
		qsz := opt.Int(p.srvOpts.PluginOptions, p.ID(), "queue_size", 100)
		oa := openai.Options{FlexReservePercent: p.reserve, RequestTimeout: p.srvOpts.RequestTimeout, MaxParallelEmbeddings: mpe, QueueSize: qsz, QueueUpdateSeconds: qus}
		wr := llmadapt.NewWorkerRegistry(p.reg)
		sch := llmadapt.NewScheduler(p.sch)
		mx := llmadapt.NewMetrics(p.mxreg)
		g.Route("/v1", func(v1 spi.Router) {
			openai.Mount(v1, wr, sch, mx, oa, p.queue)
		})
		g.Route("/id/{id}/v1", func(v1 spi.Router) {
			openai.MountTargeted(v1, wr, mx, oa, p.queue)
		})
	})
}

func (p *Plugin) ExecuteCompletionJob(ctx context.Context, job spi.CompletionJob, claim func(string, func() bool) bool) string {
	return p.queue.ExecuteCompletionJob(ctx, job, claim, p.sch, p.reserve, p.srvOpts.RequestTimeout, p.srvState)
}

// Scheduler returns the plugin's scheduler.
func (p *Plugin) Scheduler() spi.Scheduler { return llmadapt.NewScheduler(p.sch) }

// RegisterMetrics registers LLM extension metrics collectors.
func (p *Plugin) RegisterMetrics(reg spi.MetricsRegistry) {
	// Register generic request-* metrics
	basemetrics.Register(reg)
}

// RegisterState registers state elements.
func (p *Plugin) RegisterState(reg spi.StateRegistry) {
	reg.Add(spi.StateElement{ID: p.ID(), Data: func() any {
		return p.mxreg.SnapshotWithModels(p.reg.ModelCapacity(p.srvState != nil && p.srvState.IsDraining()))
	}, HTML: func() string {
		return `
<div class="llm-view">
  <style>
    .llm-toolbar { justify-content: flex-end; margin-bottom: .75rem; }
    .llm-table-scroll { max-height: min(65vh, 44rem); border: 1px solid var(--border); border-radius: var(--radius-sm); }
    .llm-table thead th { position: sticky; top: 0; z-index: 1; border-top: 0; }
    .llm-table .llm-worker-name { min-width: 10rem; }
    .llm-table .llm-runtime { min-width: 10rem; max-width: 16rem; white-space: normal; overflow-wrap: anywhere; }
    .llm-table .llm-links { display: flex; gap: .65rem; align-items: center; }
    .llm-table .llm-links button { font-size: .82rem; padding: .25rem .45rem; }
    .llm-table .llm-inline { display: block; line-height: 1.35; }
  </style>
  <h3 id="llm-models-title">Models</h3>
  <p class="muted">Slots are shared across models on the same worker. Request totals count finished work since broker startup.</p>
  <div class="table-scroll llm-table-scroll" tabindex="0" role="region" aria-labelledby="llm-models-title">
    <table class="overview-table llm-table">
      <thead><tr>
        <th scope="col">Model</th><th scope="col" class="numeric">Workers</th>
        <th scope="col" class="numeric">Free slots</th><th scope="col" class="numeric">Used slots</th>
        <th scope="col" class="numeric">Total finished</th><th scope="col" class="numeric">Completed</th><th scope="col" class="numeric">Failed</th>
        <th scope="col" class="numeric">Input tokens</th><th scope="col" class="numeric">Output tokens</th>
      </tr></thead>
      <tbody class="llm-models"></tbody>
    </table>
  </div>
  <p class="empty llm-models-empty">No models advertised.</p>
  <h3>Workers</h3>
  <div class="filters llm-toolbar">
    <label>Search <input class="llm-search" type="search" placeholder="Worker or host"></label>
    <label>Sort
      <select class="llm-sort"><option value="name">Name</option><option value="load">Load</option><option value="failures">Failures</option><option value="completed">Completed</option></select>
    </label>
  </div>
  <div class="table-scroll llm-table-scroll" tabindex="0" role="region" aria-label="Inference workers">
    <table class="overview-table llm-table">
      <thead><tr>
        <th scope="col">Worker</th><th scope="col">Status</th>
        <th scope="col" class="numeric">Slots</th><th scope="col" class="numeric">Queue</th>
        <th scope="col" class="numeric">CPU</th><th scope="col" class="numeric">GPU</th><th scope="col" class="numeric">RAM</th>
        <th scope="col" class="numeric">Completed</th><th scope="col" class="numeric">Failed</th>
        <th scope="col" class="numeric">Avg. time</th><th scope="col" class="numeric">Tokens</th>
        <th scope="col">Runtime</th><th scope="col">Endpoints</th>
      </tr></thead>
      <tbody class="llm-workers"></tbody>
    </table>
  </div>
  <p class="empty llm-empty">No inference workers connected.</p>
  <script>(function(){
    const root = document.currentScript.closest('.llm-view');
    const body = root.querySelector('.llm-workers');
    const modelBody = root.querySelector('.llm-models');
    const modelEmpty = root.querySelector('.llm-models-empty');
    const sort = root.querySelector('.llm-sort');
    const search = root.querySelector('.llm-search');
    const empty = root.querySelector('.llm-empty');
    const rows = new Map();
    const number = new Intl.NumberFormat();
    let workers = [];

    function count(value) {
      return Number.isFinite(value) ? number.format(value) : '—';
    }

    function percent(value) {
      return Number.isFinite(value) ? Math.round(value) + '%' : '—';
    }

    function status(w) {
      const heartbeat = Date.parse(w.last_heartbeat);
      const state = w.status;
      if (state === 'gone' || (heartbeat && Date.now() - heartbeat > 15000)) return ['Stale', 'warn'];
      if (state === 'draining') return ['Draining', 'warn'];
      if (state === 'not_ready') return ['Not ready', 'warn'];
      if (w.inflight > 0 || state === 'working') return ['Working', 'live'];
      if (state === 'connected') return ['Connected', 'live'];
      if (state === 'idle') return ['Idle', 'live'];
      return ['Unknown', ''];
    }

    function addCell(row, className, heading) {
      const cell = document.createElement(heading ? 'th' : 'td');
      if (heading) cell.scope = 'row';
      if (className) cell.className = className;
      row.append(cell);
      return cell;
    }

    function addLine(parent, className) {
      const line = document.createElement('span');
      line.className = 'llm-inline' + (className ? ' ' + className : '');
      parent.append(line);
      return line;
    }

    function newRow(id) {
      const row = document.createElement('tr');
      const worker = addCell(row, 'name llm-worker-name', true);
      const name = addLine(worker);
      const hostname = addLine(worker, 'muted');
      const state = addLine(addCell(row), 'status');
      const metrics = Array.from({length: 8}, () => addCell(row, 'numeric'));
      const tokens = addCell(row, 'numeric');
      const input = addLine(tokens);
      const output = addLine(tokens, 'muted');
      const runtime = addCell(row, 'llm-runtime');
      const backend = addLine(runtime);
      const client = addLine(runtime, 'muted');
      const actions = addCell(row);
      if (id) {
        const links = document.createElement('div');
        links.className = 'llm-links';
        const url = '/api/llm/id/' + encodeURIComponent(id) + '/v1';
        const copy = document.createElement('button');
        copy.type = 'button';
        copy.textContent = 'Copy URL';
        copy.title = url;
        copy.dataset.copyText = url;
        const models = document.createElement('a');
        models.href = url + '/models';
        models.textContent = 'Models';
        links.append(copy, models);
        actions.append(links);
        window.NFRX.bindCopyLinks?.(links);
      } else {
        actions.textContent = '—';
      }
      return {row, worker, name, hostname, state, metrics, input, output, backend, client};
    }

    function updateRow(ref, w) {
      const host = w.host_info || {};
      const name = w.name || w.id || 'Unnamed worker';
      ref.name.textContent = name;
      ref.hostname.textContent = host.hostname && host.hostname !== name ? host.hostname : '';
      ref.hostname.hidden = !ref.hostname.textContent;
      ref.worker.title = [w.id, host.os_name, host.os_version].filter(Boolean).join(' · ');
      const [label, tone] = status(w);
      ref.state.textContent = label;
      ref.state.dataset.tone = tone;
      const details = [];
      if (w.last_heartbeat) details.push('Last seen ' + new Date(w.last_heartbeat).toLocaleString());
      if (w.last_error) details.push('Last error: ' + w.last_error);
      ref.state.title = details.join('\n');
      const slots = count(w.inflight ?? 0) + ' / ' + count(w.max_concurrency);
      const values = [slots, count(w.queue_len), percent(w.host_cpu_percent), percent(w.host_gpu_percent),
        percent(w.host_ram_used_percent), count(w.processed_total), count(w.failures_total),
        w.processed_total > 0 && Number.isFinite(w.avg_processing_ms) ? count(Math.round(w.avg_processing_ms)) + ' ms' : '—'];
      ref.metrics.forEach((cell, i) => { cell.textContent = values[i]; });
      ref.metrics[6].classList.toggle('problem', w.failures_total > 0);
      ref.input.textContent = count(w.input_tokens_total) + ' in';
      ref.output.textContent = count(w.output_tokens_total) + ' out';
      ref.backend.textContent = [host.backend_family, host.backend_version].filter(Boolean).join(' ') || '—';
      ref.client.textContent = [
        (host.worker_version || w.version) ? 'Client ' + (host.worker_version || w.version) : '',
        w.embedding_batch_size > 0 ? 'Batch ' + w.embedding_batch_size : '',
      ].filter(Boolean).join(' · ');
      ref.client.hidden = !ref.client.textContent;
    }

    function metric(w) {
      if (sort.value === 'load') return ((w.inflight || 0) + (w.queue_len || 0)) / (w.max_concurrency || 1);
      if (sort.value === 'failures') return w.failures_total || 0;
      if (sort.value === 'completed') return w.processed_total || 0;
      return 0;
    }

    function renderModels(models) {
      const fragment = document.createDocumentFragment();
      for (const model of models) {
        const row = document.createElement('tr');
        addCell(row, 'name llm-runtime', true).textContent = model.name;
        for (const value of [model.workers, model.available_slots, model.used_slots,
          model.completed_total + model.failed_total, model.completed_total, model.failed_total,
          model.input_tokens_total, model.output_tokens_total]) {
          addCell(row, 'numeric').textContent = count(value);
        }
        fragment.append(row);
      }
      modelBody.replaceChildren(fragment);
      modelEmpty.hidden = models.length > 0;
    }

    function render() {
      const needle = search.value.trim().toLowerCase();
      const list = workers.filter(w => !needle || [w.name, w.id, w.host_info?.hostname]
        .some(value => value && value.toLowerCase().includes(needle)));
      list.sort((a, b) => metric(b) - metric(a) ||
        (a.name || a.id || '').localeCompare(b.name || b.id || ''));
      const visible = new Set();
      list.forEach((w, index) => {
        const key = w.id || w;
        visible.add(key);
        if (!rows.has(key)) rows.set(key, newRow(w.id));
        const ref = rows.get(key);
        updateRow(ref, w);
        const next = body.children[index];
        if (next !== ref.row) body.insertBefore(ref.row, next || null);
      });
      for (const [key, ref] of rows) {
        if (visible.has(key)) continue;
        ref.row.remove();
        rows.delete(key);
      }
      empty.hidden = list.length > 0;
      empty.textContent = workers.length ? 'No inference workers match your search.' : 'No inference workers connected.';
    }

    search.addEventListener('input', render);
    sort.addEventListener('change', render);
    const section = root.closest('[data-plugin-id]');
    window.NFRX.registerRenderer(section?.dataset.pluginId || 'llm', state => {
      renderModels(state.models || []);
      workers = state.workers || [];
      render();
    });
  })();</script>
</div>`
	}})
}

var _ spi.Plugin = (*Plugin)(nil)
var _ spi.WorkerProvider = (*Plugin)(nil)

// New constructs a new LLM plugin using the common server options,
// adapting them to the underlying OpenAI-specific configuration.
func New(
	state spi.ServerState,
	version, sha, date string,
	srvOpts spi.Options,
	authMW spi.Middleware,
) *Plugin {
	reg := baseworker.NewRegistry()
	if state != nil {
		reg.SetOnBecameEmpty(func() {
			if !state.IsDraining() {
				state.SetStatus("not_ready")
			}
		})
	}
	mx := baseworker.NewMetricsRegistry(version, sha, date, func() string { return "" })
	// Use LLM-specific scorer (exact model match, then alias fallback).
	// Read min_score from plugin options (default 0.01) to allow alias matches by default.
	minScore := opt.Float(srvOpts.PluginOptions, Descriptor().ID, "min_score", 0.01)
	sch := baseworker.NewScoreSchedulerWithMinScore(reg, NewLLMScorer(), minScore)
	// Start pruning expired workers in the background
	go func() {
		tick := srvOpts.AgentHeartbeatInterval
		if tick == 0 {
			tick = baseworker.HeartbeatInterval
		}
		expire := srvOpts.AgentHeartbeatExpiry
		if expire == 0 {
			expire = baseworker.HeartbeatExpiry
		}
		ticker := time.NewTicker(tick)
		for range ticker.C {
			// Prune expired workers; readiness transitions to not_ready are handled
			// immediately via the shared registry empty-pool callback.
			reg.PruneExpired(expire)
		}
	}()
	id := Descriptor().ID
	queue := openai.NewCompletionQueue(mx, max(0, opt.Int(srvOpts.PluginOptions, id, "queue_size", 100)))
	reserve := min(100, max(0, opt.Int(srvOpts.PluginOptions, id, "flex_reserve_percent", 50)))
	return &Plugin{queue: queue, reserve: reserve, Base: baseplugin.NewBase(Descriptor(), srvOpts.PluginOptions[id]), reg: reg, mxreg: mx, sch: sch, authMW: authMW, srvOpts: srvOpts, srvState: state}
}

// (compat constructor removed) — use New with spi.Options
