package main

import (
	"net/http"
	"testing"
)

func TestNormalizeEmbeddingRequest(t *testing.T) {
	for _, tc := range []struct{ name, method, path, input, want string }{
		{"text", http.MethodPost, "/embeddings", `{"input":"Cafe\u0301","dimensions":256}`, `{"dimensions":256,"input":"Café"}`},
		{"array", http.MethodPost, "/embeddings", `{"input":["Cafe\u0301","Québec"]}`, `{"input":["Café","Québec"]}`},
		{"token IDs", http.MethodPost, "/embeddings", `{ "input": [1, 200, 3] }`, `{ "input": [1, 200, 3] }`},
		{"token batches", http.MethodPost, "/embeddings", `{"input":[[1,2],[3,4]]}`, `{"input":[[1,2],[3,4]]}`},
		{"already NFC", http.MethodPost, "/embeddings", `{ "input": "Café" }`, `{ "input": "Café" }`},
		{"invalid JSON", http.MethodPost, "/embeddings", `{"input":`, `{"input":`},
		{"chat", http.MethodPost, "/chat/completions", `{"input":"Cafe\u0301"}`, `{"input":"Cafe\u0301"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(normalizeEmbeddingRequest(tc.method, tc.path, []byte(tc.input))); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}
