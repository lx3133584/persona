package runsettings

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
)

// said is a conversation's record as the store gives it: newest first.
type said []db.SessionModeChange

func (s said) SessionModeChanges(context.Context, string, string, int) ([]db.SessionModeChange, error) {
	out := slices.Clone(s)
	for i := range out {
		out[i].At = time.Unix(int64(i), 0)
	}
	slices.Reverse(out)
	return out, nil
}

// asked is a hub that answers whose a credential is.
type asked func(context.Context, string) (bool, error)

func (a asked) OwnerDevice(ctx context.Context, credential string) (bool, error) {
	return a(ctx, credential)
}

func onPhone(from, to, applied string) db.SessionModeChange {
	return db.SessionModeChange{Kind: db.ModeChangeSet, ActorKind: "device", DeviceID: "phone", From: from, To: to, Applied: applied}
}

func TestPicked(t *testing.T) {
	by := func(who, device, from, to string) db.SessionModeChange {
		return db.SessionModeChange{Kind: db.ModeChangeSet, ActorKind: who, DeviceID: device, From: from, To: to, Applied: db.ModeAppliedNow}
	}
	restart := func(kind, to string) db.SessionModeChange { return db.SessionModeChange{Kind: kind, From: ask, To: to} }
	picks := Picks{}
	picks.Ask(asked(func(_ context.Context, credential string) (bool, error) { return credential == "phone", nil }))
	for _, tc := range []struct {
		name    string
		changes said
		want    string
		passed  bool
	}{
		{"none", nil, "", false},
		{"the last one", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, edits, db.ModeAppliedNow)}, edits, false},
		{"a script's, stricter", said{onPhone(bypass, ask, db.ModeAppliedNow), by("device", "script", ask, plan)}, ask, true},
		{"a script's, wider", said{onPhone(bypass, ask, db.ModeAppliedNow), by("device", "script", ask, bypass)}, ask, true},
		{"the owner's after a script's", said{by("device", "script", bypass, plan), onPhone(plan, ask, db.ModeAppliedNow)}, ask, false},
		{"an extension's", said{by("extension", "", bypass, ask)}, "", true},
		{"an approved plan's", said{onPhone(bypass, plan, db.ModeAppliedNow), onPhone(plan, bypass, "")}, plan, true},
		{"what the computer reports", said{{Kind: db.ModeChangeRuntimeObserved, From: ask, To: bypass, Applied: db.ModeAppliedNow}}, "", false},
		{"a restart to come", said{onPhone(ask, bypass, db.ModeAppliedRestart)}, "", true},
		{"a restart to come, after another pick", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, bypass, db.ModeAppliedRestart)}, ask, true},
		{"a restart that came", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, bypass, db.ModeAppliedRestart), restart(db.ModeChangeRestartDone, bypass)}, bypass, false},
		{"a pick after a restart the computer forgot", said{onPhone(ask, bypass, db.ModeAppliedRestart), onPhone(ask, edits, db.ModeAppliedNow)}, edits, false},
		{"a restart picked again after the computer forgot it", said{onPhone(ask, bypass, db.ModeAppliedRestart), onPhone(ask, bypass, db.ModeAppliedRestart), restart(db.ModeChangeRestartDone, bypass)}, bypass, false},
		{"another's restart that came after the owner's was forgotten", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, bypass, db.ModeAppliedRestart), {Kind: db.ModeChangeSet, ActorKind: "extension", From: ask, To: bypass, Applied: db.ModeAppliedRestart}, restart(db.ModeChangeRestartDone, bypass)}, ask, true},
		{"a restart that came after it was called off", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, bypass, db.ModeAppliedRestart), restart(db.ModeChangeRestartDropped, bypass), restart(db.ModeChangeRestartDone, bypass)}, ask, true},
		{"a restart that never came", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, bypass, db.ModeAppliedRestart), restart(db.ModeChangeRestartDropped, bypass)}, ask, true},
		{"one picked twice that never came", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, bypass, db.ModeAppliedRestart), onPhone(ask, bypass, db.ModeAppliedRestart), restart(db.ModeChangeRestartFailed, bypass)}, ask, true},
		{"one that came, then one that did not", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, bypass, db.ModeAppliedRestart), restart(db.ModeChangeRestartDone, bypass), onPhone(ask, bypass, db.ModeAppliedRestart), restart(db.ModeChangeRestartDropped, bypass)}, bypass, true},
		{"one a script's change called off", said{onPhone(bypass, ask, db.ModeAppliedNow), onPhone(ask, bypass, db.ModeAppliedRestart), by("device", "script", ask, plan), restart(db.ModeChangeRestartDropped, bypass)}, ask, true},
		{"another's restart that never came", said{onPhone(ask, bypass, db.ModeAppliedNow), by("extension", "", bypass, ask), {Kind: db.ModeChangeSet, ActorKind: "extension", From: ask, To: bypass, Applied: db.ModeAppliedRestart}, restart(db.ModeChangeRestartDropped, bypass)}, bypass, true},
	} {
		got, passed, err := picks.In(t.Context(), tc.changes, "mac", "chat")
		if err != nil || got != tc.want || (passed != "") != tc.passed {
			t.Errorf("%s = %q (passed over %q, %v), want %q", tc.name, got, passed, err, tc.want)
		}
	}
}

// What the hub cannot confirm is not followed, and it is asked again next time; what it confirmed is not asked again.
func TestPicksNeedTheHubsWord(t *testing.T) {
	record := said{onPhone(bypass, ask, db.ModeAppliedNow)}
	picks := &Picks{}
	in := func() (string, string) {
		t.Helper()
		got, passed, err := picks.In(t.Context(), record, "mac", "chat")
		if err != nil {
			t.Fatal(err)
		}
		return got, passed
	}
	if got, why := in(); got != "" || !strings.Contains(why, "no hub") {
		t.Fatalf("with nobody to ask = %q, %q", got, why)
	}
	picks.Ask(asked(func(context.Context, string) (bool, error) { return true, errors.New("not connected") }))
	if got, why := in(); got != "" || !strings.Contains(why, "not connected") {
		t.Fatalf("with a hub that fails = %q, %q", got, why)
	}
	questions := 0
	picks.Ask(asked(func(context.Context, string) (bool, error) { questions++; return true, nil }))
	for range 3 {
		if got, why := in(); got != ask || why != "" || questions != 1 {
			t.Fatalf("once confirmed = %q, %q after %d questions", got, why, questions)
		}
	}
}
