package openai

import (
	"crypto/sha256"
	"strconv"
	"testing"
	"time"
)

func TestPromptAffinityExpiryAndCapacity(t *testing.T) {
	a := &promptAffinity{}
	now := time.Now()
	key := affinityKey{digest: sha256.Sum256([]byte("first"))}
	a.remember(key, "first-worker", now)
	a.remember(key, "second-worker", now.Add(time.Hour))
	if got := a.lookup(key, now.Add(24*time.Hour)); got != "second-worker" {
		t.Fatalf("refreshed affinity = %q", got)
	}
	if got := a.lookup(key, now.Add(25*time.Hour)); got != "" {
		t.Fatalf("expired affinity = %q", got)
	}
	a.remember(key, "first-worker", now)
	for i := range maxPromptAffinityKeys {
		a.remember(affinityKey{digest: sha256.Sum256([]byte(strconv.Itoa(i)))}, "worker", now)
	}
	if got := a.lookup(key, now); got != "" || len(a.entries) != maxPromptAffinityKeys {
		t.Fatalf("oldest affinity = %q, count = %d", got, len(a.entries))
	}
}
