package workerproxy

import (
	"io"
	"strings"
	"testing"
)

func TestCompletionSpoolBeyondFormerLimit(t *testing.T) {
	body := strings.Join([]string{
		`{"input":"`,
		strings.Repeat("a", 33<<20),
		`","model":"large-input","stream":false}`,
	}, "")
	file, n, err := spoolCompletionBody(io.NopCloser(strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer closeCompletionBody(file)
	var model string
	var stream bool
	if err := readCompletionFields(file, map[string]any{"model": &model, "stream": &stream}); err != nil {
		t.Fatal(err)
	}
	if model != "large-input" || stream || n != int64(len(body)) {
		t.Fatal("unexpected metadata or file size")
	}
	prefix := make([]byte, 10)
	if _, err := io.ReadFull(file, prefix); err != nil || string(prefix) != body[:len(prefix)] {
		t.Fatalf("spool was not rewound: %q, %v", prefix, err)
	}
}

func TestCompletionRejectsDuplicateRoutingFields(t *testing.T) {
	var stream bool
	payload := strings.NewReader(`{"stream":true,"Stre\u0061m":false}`)
	if err := readCompletionFields(payload, map[string]any{"stream": &stream}); err == nil {
		t.Fatal("accepted duplicate stream field")
	}
}
