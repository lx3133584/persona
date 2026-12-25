// Package runtimebusy reads a runtime's answers that mean "no room for another start right now" (#23413): the
// refusals of a start that a later start can retry without opening a second Agent. The hub queues such a task instead
// of failing it (assistant/runtime_busy_queue.go).
//
//persona:layer library
package runtimebusy

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// codes are the coded refusals that always mean "no room right now, nothing was sent": the Antigravity companion's
// shared worker pool is full, it is restarting for an update, or other work did not settle in time.
var codes = []string{proto.CodeAgyPoolFull, proto.CodeAgyUpgrading, proto.CodeAgyColdStartTimeout}

// isRuntimeBusyCode reports whether code explicitly names a runtime-busy refusal (for example "runtime_busy" or
// "<runtime>_runtime_busy"). Other retryable undelivered refusals such as agy_mcp_unavailable or terminal_not_ready
// mean tool or terminal setup failed, not "no room right now", so they must not enter the 1-hour runtime-busy queue (#32252).
func isRuntimeBusyCode(code string) bool {
	return code == "runtime_busy" || strings.HasSuffix(code, "_runtime_busy")
}

// Refusal is the code of err when it is a runtime's refusal of a start for want of room right now: one of codes, or
// a runtime-busy code whose data says both delivered "none" (nothing ran, so starting again cannot open a second
// Agent) and retryable true. A refusal that says it was delivered in any way, or retryable false, is never one, and
// neither is a cancelled start; ok is false for those and for any other error.
func Refusal(err error) (code string, ok bool) {
	var re *rpc.Error
	if !errors.As(err, &re) || re.Code == "" || re.Code == "cancelled" {
		return "", false
	}
	var data struct {
		Delivered string `json:"delivered"`
		Retryable *bool  `json:"retryable"`
	}
	if len(re.Data) > 0 {
		_ = json.Unmarshal(re.Data, &data)
	}
	if data.Delivered != "" && data.Delivered != "none" || data.Retryable != nil && !*data.Retryable {
		return "", false
	}
	if slices.Contains(codes, re.Code) || isRuntimeBusyCode(re.Code) && data.Delivered == "none" && data.Retryable != nil && *data.Retryable {
		return re.Code, true
	}
	return "", false
}

// FullPool reports whether a start on launcher would have to wait for a slot in one of the worker pools the computer's
// runtimes reported (proto.MetricSample.RuntimePools, #23413): a pool that names the launcher and has
// busy + waiting >= limit, which it returns. An empty launcher, or no pool that names it, is never full.
func FullPool(pools []proto.RuntimePool, launcher string) (pool proto.RuntimePool, full bool) {
	if launcher == "" {
		return proto.RuntimePool{}, false
	}
	for _, p := range pools {
		if slices.Contains(p.Launchers, launcher) && p.Full() {
			return p, true
		}
	}
	return proto.RuntimePool{}, false
}

// PoolOf is the runtime whose full worker pool a busy refusal code is about, as its pools name it
// (proto.RuntimePool.Runtime); "" when the code is about something else.
func PoolOf(code string) string {
	if code == proto.CodeAgyPoolFull {
		return "agy"
	}
	return ""
}

// PoolWaitWords says what a start held back by runtime's full pool waits for: which computer's slots, how many it takes
// now and how many are used, and that the start fails after the longest wait. pools are the computer's latest; without
// one that is full (the node is away or older, or a slot freed and the next sweep is yet to start the task) it names no
// numbers.
func PoolWaitWords(l i18n.Lang, runtime, machine, wait string, pools []proto.RuntimePool) string {
	args := i18n.Args{"pool": runtime, "machine": machine, "wait": wait}
	used, limit, full := fullUse(pools, runtime)
	if !full {
		return i18n.T(l, "assistant-tasks.pool_wait", args)
	}
	args["limit"], args["used"] = limit, used
	return i18n.T(l, "assistant-tasks.pool_wait_counts", args)
}

// fullUse is what runtime's full pool says to people: how many it takes at most and how many of those are used. A start
// waiting in the runtime counts as using the free slot it is about to take, so a full pool never reads as one with room;
// a limit that fell below the running workers reads as it is (used above limit). full is false when the pool has room,
// and when the runtime reports none or several: which of them holds the start back is then not known.
func fullUse(pools []proto.RuntimePool, runtime string) (used, limit int, full bool) {
	i := slices.IndexFunc(pools, func(p proto.RuntimePool) bool { return p.Runtime == runtime })
	if i < 0 || !pools[i].Full() || slices.ContainsFunc(pools[i+1:], func(p proto.RuntimePool) bool { return p.Runtime == runtime }) {
		return 0, 0, false
	}
	return max(pools[i].Busy, pools[i].Limit), pools[i].Limit, true
}
