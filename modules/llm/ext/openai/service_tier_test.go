package openai

import (
	"encoding/json"
	"testing"
)

func TestServiceTierQueueOrdering(t *testing.T) {
	q := NewCompletionQueue(nil, 5)
	blocked := queuedRequest{id: "blocked", tier: tierPriority, canDispatch: func() bool { return false }}
	priority := queuedRequest{id: "priority", tier: tierPriority, canDispatch: func() bool { return true }}
	normal := queuedRequest{id: "normal", tier: tierDefault, canDispatch: func() bool { return true }}
	flex := queuedRequest{id: "flex", tier: tierFlex}
	for _, request := range []queuedRequest{flex, normal, blocked, priority} {
		if _, ok := q.enter(request); !ok {
			t.Fatalf("enqueue %s", request.id)
		}
	}
	if got := q.Position(priority.id); got != 2 {
		t.Fatalf("priority position = %d, want 2", got)
	}
	dispatched := func() bool { return true }
	if q.tryDispatch(queuedRequest{id: "new", tier: tierFlex}, dispatched) ||
		q.tryDispatch(queuedRequest{id: "new", tier: tierPriority}, dispatched) {
		t.Fatal("an arrival bypassed an eligible queued request")
	}
	if !q.tryDispatch(priority, dispatched) || !q.tryDispatch(normal, dispatched) || !q.tryDispatch(flex, dispatched) {
		t.Fatal("eligible requests did not dispatch in tier order")
	}
}

func TestParseServiceTier(t *testing.T) {
	for raw, want := range map[string]serviceTier{
		"": tierDefault, "null": tierDefault, `"auto"`: tierDefault, `"default"`: tierDefault,
		`"priority"`: tierPriority, `"fast"`: tierPriority, `"flex"`: tierFlex,
	} {
		if got, err := parseServiceTier(json.RawMessage(raw)); err != nil || got != want {
			t.Errorf("parse %q = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{`"unknown"`, "true", `""`} {
		if _, err := parseServiceTier(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted invalid tier %s", raw)
		}
	}
}
