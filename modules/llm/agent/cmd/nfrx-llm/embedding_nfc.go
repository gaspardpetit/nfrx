package main

import (
	"encoding/json"
	"net/http"

	"golang.org/x/text/unicode/norm"
)

func normalizeEmbeddingRequest(method, path string, body []byte) []byte {
	if method != http.MethodPost || path != "/embeddings" {
		return body
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil {
		return body
	}
	input := payload["input"]
	if len(input) == 0 {
		return body
	}

	var changed bool
	switch input[0] {
	case '"':
		payload["input"], changed = normalizeEmbeddingText(input)
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(input, &items) != nil {
			return body
		}
		for i, item := range items {
			if len(item) > 0 && item[0] == '"' {
				if normalized, differs := normalizeEmbeddingText(item); differs {
					items[i], changed = normalized, true
				}
			}
		}
		if changed {
			payload["input"], _ = json.Marshal(items)
		}
	}
	if !changed {
		return body
	}
	normalized, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return normalized
}

func normalizeEmbeddingText(raw json.RawMessage) (json.RawMessage, bool) {
	var input string
	if json.Unmarshal(raw, &input) != nil || norm.NFC.IsNormalString(input) {
		return raw, false
	}
	normalized, _ := json.Marshal(norm.NFC.String(input))
	return normalized, true
}
