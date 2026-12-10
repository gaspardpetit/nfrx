package openai

import (
	"container/list"
	"crypto/sha256"
	"sync"
	"time"

	"github.com/gaspardpetit/nfrx/sdk/api/spi"
)

const (
	promptAffinityTTL      = 24 * time.Hour
	maxPromptAffinityKeys  = 4096
	maxPromptCacheKeyBytes = 1024
)

type affinityScheduler interface {
	PickWorkerWithPreference(model, preferred, excluded string) (spi.WorkerRef, error)
}

type affinityKey struct {
	model  [sha256.Size]byte
	digest [sha256.Size]byte
}

type affinityEntry struct {
	key       affinityKey
	workerID  string
	expiresAt time.Time
}

// Entries are ordered by last dispatch, so expiration and capacity eviction
// both remove from the front.
type promptAffinity struct {
	mu      sync.Mutex
	entries map[affinityKey]*list.Element
	order   list.List
}

func (a *promptAffinity) lookup(key affinityKey, now time.Time) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expire(now)
	if e := a.entries[key]; e != nil {
		return e.Value.(affinityEntry).workerID
	}
	return ""
}

func (a *promptAffinity) remember(key affinityKey, workerID string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expire(now)
	if a.entries == nil {
		a.entries = make(map[affinityKey]*list.Element)
	}
	entry := affinityEntry{key: key, workerID: workerID, expiresAt: now.Add(promptAffinityTTL)}
	if e := a.entries[key]; e != nil {
		e.Value = entry
		a.order.MoveToBack(e)
		return
	}
	if len(a.entries) == maxPromptAffinityKeys {
		a.remove(a.order.Front())
	}
	a.entries[key] = a.order.PushBack(entry)
}

func (a *promptAffinity) expire(now time.Time) {
	for e := a.order.Front(); e != nil && !now.Before(e.Value.(affinityEntry).expiresAt); e = a.order.Front() {
		a.remove(e)
	}
}

func (a *promptAffinity) remove(e *list.Element) {
	delete(a.entries, e.Value.(affinityEntry).key)
	a.order.Remove(e)
}
