package models

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestQuotaRecoveryStoreDoesNotExposeAccountKeys(t *testing.T) {
	stamp := "relay" + quotaAnswerSep + "anthropic" + quotaAnswerSep + "claude:opaque-account" + quotaAnswerSep + "claude-opus-4-6"
	rec := LauncherHealth{ModelSucceededAt: map[string]time.Time{stamp: time.Now(), "model:gemini-pro": time.Now()}}
	public, err := json.Marshal(executionHealthResponse{Records: []LauncherHealth{rec}})
	if err != nil || strings.Contains(string(public), "opaque-account") || !strings.Contains(string(public), "model:gemini-pro") {
		t.Fatalf("unexpected health projection: %s (%v)", public, err)
	}
	stored, err := json.Marshal(HealthStore{Records: []LauncherHealth{rec}})
	if err != nil || !strings.Contains(string(stored), "opaque-account") {
		t.Fatalf("encoding public response erased durable evidence: %s (%v)", stored, err)
	}
}

func TestLauncherHealthEventAndPublicProjectionStripInternalRecoveryKeys(t *testing.T) {
	const machine, launcher, scope = "server", "gw-multi", "claude:opaque-account"
	const opus = "claude-opus-4-6"
	ctx := t.Context()
	s, f, _ := newCrossVendorGatewayFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	t0, t1, t2 := now.Add(-3*time.Minute), now.Add(-2*time.Minute), now.Add(-time.Minute)
	reset := now.Add(time.Hour)

	oldSess := proto.Session{
		MachineID:         machine,
		SessionID:         "sess-opaque",
		Launcher:          launcher,
		Agent:             "claude",
		Model:             opus,
		UpdatedAt:         t0,
		TurnErrorKind:     proto.TurnErrorUsageLimit,
		TurnError:         "API Error: usage limit reached",
		TurnErrorResetsAt: &reset,
	}
	oldSess.SetQuotaScope(scope)
	s.RecordLauncherSessionLimit(ctx, machine, oldSess)

	launcherHealthEvents := func() []map[string]any {
		var out []map[string]any
		for _, ev := range f.Events() {
			if kind, _ := ev["type"].(string); kind == "launcher_health" {
				out = append(out, ev)
			}
		}
		return out
	}

	assertEventClean := func(t *testing.T, label string, ev map[string]any, forbidScopeAnywhere bool) {
		t.Helper()
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Errorf("%s: marshal event: %v", label, err)
			return
		}
		if strings.Contains(string(raw), quotaAnswerSep) || strings.Contains(string(raw), `\u001f`) {
			t.Errorf("%s: event JSON leaked internal separator: %s", label, raw)
		}
		var decoded struct {
			Type   string `json:"type"`
			Record struct {
				State            string               `json:"state"`
				ModelSucceededAt map[string]time.Time `json:"model_succeeded_at"`
			} `json:"record"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Errorf("%s: unmarshal event: %v", label, err)
			return
		}
		for k := range decoded.Record.ModelSucceededAt {
			if strings.Contains(k, "opaque-account") || strings.Contains(k, quotaAnswerSep) || strings.Contains(k, "anthropic") {
				t.Errorf("%s: event model_succeeded_at leaked internal key %q in %s", label, k, raw)
			}
		}
		if rec, ok := ev["record"].(LauncherHealth); ok {
			for k := range rec.ModelSucceededAt {
				if strings.Contains(k, "opaque-account") || strings.Contains(k, quotaAnswerSep) {
					t.Errorf("%s: event struct record leaked internal key %q", label, k)
				}
			}
		}
		if forbidScopeAnywhere && strings.Contains(string(raw), "opaque-account") {
			t.Errorf("%s: no-scope auth event still leaked internal scope: %s", label, raw)
		}
	}

	// 1. Scoped OK probe triggers state change -> launcher_health event must not leak internal model_succeeded_at key.
	s.RecordHealth(ctx, machine, launcher, HealthResult{
		Ok: true, Agent: "claude", Model: opus, Scope: scope, At: t1, Source: HealthSourceCheck,
	})
	evs := launcherHealthEvents()
	if len(evs) != 1 {
		t.Fatalf("after scoped OK probe: launcher_health events = %d, want 1", len(evs))
	}
	assertEventClean(t, "scoped-ok-event", evs[0], false)

	// 2. Subsequent no-scope auth failure triggers state change -> event must not leak prior internal scope anywhere.
	s.RecordHealth(ctx, machine, launcher, HealthResult{
		Agent: "claude", Kind: ErrKindAuth, Err: "401 Unauthorized", At: t2, Source: HealthSourceCheck,
	})
	evs = launcherHealthEvents()
	if len(evs) != 2 {
		t.Fatalf("after no-scope auth failure: launcher_health events = %d, want 2", len(evs))
	}
	assertEventClean(t, "no-scope-auth-event", evs[1], true)

	// 3. HTTP endpoints and HealthRecords (used by machines_list failing_launchers) must share the same sanitization.
	for _, path := range []string{"/api/v1/launchers/health", "/api/v1/execution/health"} {
		body := getJSON(t, s, path)
		if strings.Contains(string(body), "opaque-account") || strings.Contains(string(body), quotaAnswerSep) || strings.Contains(string(body), `\u001f`) {
			t.Errorf("GET %s leaked internal recovery key: %s", path, body)
		}
	}
	recs := s.HealthRecords(ctx, "", machine)
	recsJSON, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(recsJSON), "opaque-account") || strings.Contains(string(recsJSON), quotaAnswerSep) || strings.Contains(string(recsJSON), `\u001f`) {
		t.Errorf("HealthRecords (machines_list source) leaked internal recovery key: %s", recsJSON)
	}
	for _, r := range recs {
		for k := range r.ModelSucceededAt {
			if strings.Contains(k, "opaque-account") || strings.Contains(k, quotaAnswerSep) {
				t.Errorf("HealthRecords struct leaked internal key %q", k)
			}
		}
	}
	if internalRec, ok := s.LauncherHealth(ctx, machine, launcher); !ok {
		t.Error("expected internal LauncherHealth record")
	} else if rawRec, err := json.Marshal(internalRec); err != nil || strings.Contains(string(rawRec), "opaque-account") || strings.Contains(string(rawRec), `\u001f`) {
		t.Errorf("direct json.Marshal(LauncherHealth) leaked internal recovery key: %s (%v)", rawRec, err)
	}

	// 4. Durable HealthStore and internal recovery logic after reload must remain intact.
	var stored HealthStore
	if ok, err := f.Store().Setting(ctx, LaunchersHealthKey, &stored); err != nil || !ok {
		t.Fatalf("load HealthStore: ok=%v err=%v", ok, err)
	}
	storedJSON, err := json.Marshal(stored)
	if err != nil || !strings.Contains(string(storedJSON), "opaque-account") {
		t.Fatalf("HealthStore lost durable recovery evidence: %s (%v)", storedJSON, err)
	}
	s.health.Mu.Lock()
	s.health.Loaded, s.health.Recs, s.health.QuotaLimits = false, nil, nil
	s.health.Mu.Unlock()
	views, _ := s.QuotaLimitSnapshot(ctx)
	recovered := false
	for _, v := range views {
		if s.QuotaRecoveredForSession(ctx, v, oldSess, true) {
			recovered = true
		}
	}
	if !recovered {
		t.Fatal("sanitizing public projections broke durable internal recovery after reload")
	}

	// 5. Positive control: AGY model_succeeded_at keys remain visible in events and HTTP responses.
	s.RecordHealth(ctx, machine, "agy", HealthResult{
		Agent: "agy", Model: "carbon", Kind: ErrKindUsageLimit, Err: "usage limit reached", At: t0, Source: HealthSourceSession,
	})
	s.RecordHealth(ctx, machine, "agy", HealthResult{
		Ok: true, Agent: "agy", Model: "carbon", At: t1, Source: HealthSourceCheck,
	})
	evs = launcherHealthEvents()
	lastRaw, err := json.Marshal(evs[len(evs)-1])
	if err != nil || !strings.Contains(string(lastRaw), `"model:carbon"`) {
		t.Fatalf("AGY event lost public model_succeeded_at key: %s (%v)", lastRaw, err)
	}
	if body := getJSON(t, s, "/api/v1/launchers/health"); !strings.Contains(string(body), `"model:carbon"`) {
		t.Fatalf("HTTP health response lost AGY model_succeeded_at key: %s", body)
	}
}
