package llm

import (
	"strings"
	"testing"

	"github.com/gaspardpetit/nfrx/sdk/api/spi"
)

type testState struct{}

func (testState) IsDraining() bool { return false }
func (testState) SetStatus(string) {}

type testStateRegistry struct {
	elements map[string]spi.StateElement
}

func (r *testStateRegistry) Add(e spi.StateElement) {
	if r.elements == nil {
		r.elements = map[string]spi.StateElement{}
	}
	r.elements[e.ID] = e
}

func TestRegisterStateHTMLIncludesHostTelemetryFields(t *testing.T) {
	p := New(testState{}, "v", "sha", "date", spi.Options{}, nil)
	sr := &testStateRegistry{}
	p.RegisterState(sr)
	elem, ok := sr.elements["llm"]
	if !ok || elem.HTML == nil {
		t.Fatalf("missing llm state html")
	}
	html := elem.HTML()
	for _, want := range []string{
		"llm-table-scroll", "llm-workers", "host_cpu_percent", "host_gpu_percent", "host_ram_used_percent",
		"host_info", "host.hostname", "host.os_name", "host.os_version",
		"backend_family", "backend_version", "worker_version",
		"input_tokens_total", "output_tokens_total",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("missing %q in html", want)
		}
	}
}
