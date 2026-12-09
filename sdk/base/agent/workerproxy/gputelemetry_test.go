package workerproxy

import "testing"

func TestParseGPUPercent(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		want   float64
		hasGPU bool
	}{
		{"idle", `{"Device Utilization %"=0,"Renderer Utilization %"=99}`, 0, true},
		{"multiple devices", "{\"Device Utilization %\"=43}\n{\"Device Utilization %\"=98}", 98, true},
		{"unsupported", `{"Renderer Utilization %"=99}`, 0, false},
		{"invalid", `{"Device Utilization %"=101}`, 0, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := parseGPUPercent([]byte(test.input))
			if test.hasGPU && (got == nil || *got != test.want) {
				t.Fatalf("expected %g, got %v", test.want, got)
			}
			if !test.hasGPU && got != nil {
				t.Fatalf("expected no sample, got %g", *got)
			}
		})
	}
}
