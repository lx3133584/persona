package runtimebusy

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestRefusal(t *testing.T) {
	coded := func(code, data string) error {
		e := &rpc.Error{Code: code, Message: "x"}
		if data != "" {
			e.Data = json.RawMessage(data)
		}
		return fmt.Errorf("session.start: %w", e)
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"pool full", coded(proto.CodeAgyPoolFull, `{"delivered":"none","retryable":true}`), true},
		{"pool full without data", coded(proto.CodeAgyPoolFull, ""), true},
		{"upgrading", coded(proto.CodeAgyUpgrading, `{"delivered":"none","retryable":true}`), true},
		{"cold start", coded(proto.CodeAgyColdStartTimeout, `{"delivered":"none","retryable":true}`), true},
		{"other runtime, retryable and not delivered", coded("runtime_busy", `{"delivered":"none","retryable":true}`), true},
		{"other runtime named busy", coded("some_runtime_busy", `{"delivered":"none","retryable":true}`), true},
		{"agy mcp unavailable (receipt_unavailable)", coded(proto.CodeAgyMCPUnavailable, `{"delivered":"none","retryable":true,"reason":"receipt_unavailable"}`), false},
		{"agy mcp unavailable (google_unreachable)", coded(proto.CodeAgyMCPUnavailable, `{"delivered":"none","retryable":true,"reason":"google_unreachable"}`), false},
		{"non-busy retryable refusal (terminal_not_ready)", coded("terminal_not_ready", `{"delivered":"none","retryable":true}`), false},
		{"other runtime, retryable but delivery unknown", coded("runtime_busy", `{"delivered":"unknown","retryable":true}`), false},
		{"other runtime, not retryable", coded("runtime_busy", `{"delivered":"none","retryable":false}`), false},
		{"other runtime, no flags", coded("runtime_busy", ""), false},
		{"pool full that says it was delivered", coded(proto.CodeAgyPoolFull, `{"delivered":"yes","retryable":true}`), false},
		{"pool full that says not retryable", coded(proto.CodeAgyPoolFull, `{"delivered":"none","retryable":false}`), false},
		{"cancelled", coded("cancelled", `{"delivered":"none","retryable":true}`), false},
		{"incompatible", coded(proto.CodeAgyIncompatible, `{"delivered":"none"}`), false},
		{"uncoded", errors.New("agy_pool_full"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, ok := Refusal(tc.err)
			if ok != tc.want || ok && code == "" || !ok && code != "" {
				t.Fatalf("Refusal(%v) = %q, %v; want ok %v", tc.err, code, ok, tc.want)
			}
		})
	}
}

func TestFullPool(t *testing.T) {
	pools := []proto.RuntimePool{{Runtime: "agy", Name: "shared", Launchers: []string{"agy"}, Limit: 2, Busy: 1, Waiting: 1}}
	if pool, full := FullPool(pools, "agy"); !full || pool.Name != "shared" {
		t.Fatalf("a full pool must hold its launcher back: %+v %v", pool, full)
	}
	for _, launcher := range []string{"claude", ""} {
		if _, full := FullPool(pools, launcher); full {
			t.Fatalf("a pool must not hold back %q", launcher)
		}
	}
	pools[0].Waiting = 0
	if _, full := FullPool(pools, "agy"); full {
		t.Fatal("a pool with a free slot must admit")
	}
	if _, full := FullPool(nil, "agy"); full {
		t.Fatal("an older node reports no pools and must admit")
	}
}

func TestPoolWaitUse(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pool        proto.RuntimePool
		used, limit int
		full        bool
	}{
		{"every slot runs a task", proto.RuntimePool{Runtime: "agy", Limit: 2, Busy: 2}, 2, 2, true},
		{"a start waits in the runtime for the last slot", proto.RuntimePool{Runtime: "agy", Limit: 2, Busy: 1, Waiting: 1}, 2, 2, true},
		{"more wait than there are slots", proto.RuntimePool{Runtime: "agy", Limit: 2, Busy: 2, Waiting: 3}, 2, 2, true},
		{"memory took the limit below the running tasks", proto.RuntimePool{Runtime: "agy", Limit: 1, Busy: 3}, 3, 1, true},
		{"a slot is free", proto.RuntimePool{Runtime: "agy", Limit: 2, Busy: 1}, 0, 0, false},
		{"another runtime's pool", proto.RuntimePool{Runtime: "other", Limit: 2, Busy: 2}, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if used, limit, full := fullUse([]proto.RuntimePool{tc.pool}, "agy"); used != tc.used || limit != tc.limit || full != tc.full {
				t.Fatalf("fullUse(%+v) = %d of %d, %v; want %d of %d, %v", tc.pool, used, limit, full, tc.used, tc.limit, tc.full)
			}
		})
	}
	two := []proto.RuntimePool{{Runtime: "agy", Name: "a", Limit: 2, Busy: 2}, {Runtime: "agy", Name: "b", Limit: 5, Busy: 5}}
	if _, _, full := fullUse(two, "agy"); full {
		t.Fatal("two pools of one runtime: whose numbers hold the start back is not known")
	}
	if _, _, full := fullUse(nil, "agy"); full {
		t.Fatal("an older node reports no pools: there are no numbers to say")
	}
}
