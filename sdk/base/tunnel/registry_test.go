package tunnel

import (
	"testing"

	"github.com/gaspardpetit/nfrx/sdk/base/activity"
)

func TestSnapshotAggregatesOperations(t *testing.T) {
	reg := New(Config{}, nil)
	reg.relays["a"] = &Relay{Methods: map[string]int{"tools/call": 2}}
	reg.relays["b"] = &Relay{Methods: map[string]int{"tools/call": 1, "tools/list": 1}}
	reg.recordOperation("tools/call", activity.Completed)
	reg.recordOperation("tools/call", activity.Failed)
	reg.recordOperation("tools/call", activity.Canceled)
	delete(reg.relays, "a")

	got := reg.Snapshot().Operations
	call := OperationSnapshot{Method: "tools/call", Inflight: 1, Calls: 3, Completed: 1, Failed: 1, Canceled: 1}
	list := OperationSnapshot{Method: "tools/list", Inflight: 1}
	if len(got) != 2 || got[0] != call || got[1] != list {
		t.Fatalf("unexpected operation totals: %+v", got)
	}
}
