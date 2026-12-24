//go:build !assistant_shard || assistant_launcher

package assistant

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestTierSkipsCachedSessionQuotaUntilReset(t *testing.T) {
	for _, launcher := range []string{"agy", "codex"} {
		t.Run(launcher, func(t *testing.T) {
			s, f := pickerService(t, map[string]models.ModelTier{"dev": {CandidatePolicy: models.CandidatePolicyOrdered, Candidates: []models.TierCandidate{{Launcher: launcher, Model: "gemini-4-carbon"}, {Launcher: "fast"}}}})
			f.launcherList = append(f.launcherList, proto.Launcher{Name: launcher})
			d := newFleetDevs()
			d.add("server", "server")
			s.devs = d
			now, ctx := time.Now().UTC(), t.Context()
			reset, past := now.Add(72*time.Hour), now.Add(-time.Minute)
			sess := proto.Session{SessionID: "limited", Launcher: launcher, Agent: launcher, Model: "gemini-4-carbon", UpdatedAt: now.Add(-time.Hour), TurnError: "Individual quota reached. Resets in 72h.", TurnErrorKind: proto.TurnErrorUsageLimit, TurnErrorResetsAt: &reset}
			d.setSessions("server", []proto.Session{sess})
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/assistant/start-defaults/preview", strings.NewReader(`{"task":{"machine":"server"},"caller":{"tier":"dev"}}`)))
			if recs, lims := s.models().QuotaLimitSnapshot(ctx); rec.Code != 200 || len(recs) != 0 || len(lims) != 0 {
				t.Fatalf("preview wrote health: code=%d recs=%d limits=%d", rec.Code, len(recs), len(lims))
			}
			pick, err := s.models().PickTierCandidate(ctx, "dev", models.TierFacts{Machine: "server"})
			if err != nil || pick.Tier.Launcher != "fast" {
				t.Fatalf("limited launcher selected: %+v %v", pick, err)
			}
			raw, _ := json.Marshal(pick.Dispatch())
			var restored models.TaskDispatch
			if err = json.Unmarshal(raw, &restored); err != nil || !strings.Contains(string(raw), "usage_limit") || !strings.Contains(string(raw), reset.Format(time.RFC3339)) || !strings.Contains(taskPlanRoutingNotes([]PlanTask{{Title: "Check", Dispatch: &restored}}), "usage_limit") || !strings.Contains(taskPlanRoutingNotes([]PlanTask{{Title: "Check", Dispatch: &restored}}), reset.Format(time.RFC3339)) {
				t.Fatalf("receipt lacks skip/reset: err=%v dispatch=%s", err, raw)
			}
			prof := models.ModelProfile{ID: "reverse", Tiers: map[string]models.ModelTier{"dev": {Candidates: []models.TierCandidate{{Launcher: "fast"}, {Launcher: launcher, Model: "gemini-4-carbon"}}}}}
			reverse, err := s.models().PickTierCandidate(ctx, "dev", models.TierFacts{Machine: "server", Profile: &prof})
			if err != nil || reverse.Tier.Launcher != "fast" || !strings.Contains(taskPlanRoutingNotes([]PlanTask{{Dispatch: reverse.Dispatch()}}), "usage_limit") || len(f.checked) != 0 {
				t.Fatalf("later exhausted candidate has no receipt or probed: %+v %v %v", reverse, err, f.checked)
			}
			sess.TurnErrorResetsAt = &past
			d.setSessions("server", []proto.Session{sess})
			b, target := s.models().HealthState(), s.models().ResolveHealthTarget(ctx, "server", launcher)
			b.Mu.Lock()
			if r, _ := b.RecordFor("server", launcher, target); r != nil {
				r.ResetsAt, r.LimitResets = &past, map[string]time.Time{"model:gemini-4-carbon": past}
			}
			for k, row := range b.QuotaLimits {
				row.Reset = past
				b.QuotaLimits[k] = row
			}
			keptLimits := len(b.QuotaLimits)
			b.Mu.Unlock()
			if _, bad := s.models().LauncherUnusable(ctx, "server", launcher); bad {
				t.Fatal("expired limit blocks start")
			}
			if p, err := s.models().PickTierCandidate(ctx, "dev", models.TierFacts{Machine: "server"}); launcher == "codex" && (keptLimits == 0 || err != nil || p.Tier.Launcher != launcher) {
				t.Fatalf("expired limit did not reselect codex: kept=%d pick=%+v err=%v", keptLimits, p, err)
			}
			sess.TurnErrorResetsAt = &reset
			d.setSessions("server", []proto.Session{sess})
			s.models().RecordHealth(ctx, "server", launcher, models.HealthResult{Ok: true, Source: models.HealthSourceCheck})
			if _, bad := s.models().LauncherUnusable(ctx, "server", launcher); bad {
				t.Fatal("old session erased newer success")
			}
		})
	}
}

// b passed after a ran out. Tasks go on by themselves as b, and wait again once the launcher is back on a.
func TestAutopullWaitsForTheAccountsOwnQuota(t *testing.T) {
	const model = "gemini-4-carbon"
	s, f := pickerService(t, nil)
	f.launcherList = append(f.launcherList, proto.Launcher{Name: "agy", Agent: "agy", Source: "antigravity"})
	d, now, ctx := newFleetDevs(), time.Now().UTC(), t.Context()
	d.add("server", "server")
	s.devs = d
	reset := now.Add(3 * time.Hour)
	sess := proto.Session{SessionID: "limited", MachineID: "server", Launcher: "agy", Agent: "agy", Model: model, Status: proto.StatusIdle, UpdatedAt: now.Add(-time.Hour),
		TurnError: "Individual quota reached.", TurnErrorKind: proto.TurnErrorUsageLimit, TurnErrorResetsAt: &reset}
	signIn := func(account string) {
		scope := proto.RuntimeAccountQuotaScope("agy", "agy", account)
		f.launcherList[len(f.launcherList)-1].QuotaScope = scope
		s.models().InvalidateLauncherListCache("server")
		s.models().LaunchersHere(ctx, "server")
		sess.SetQuotaScope(scope) // the node stamps what it lists with who is signed in
		d.setSessions("server", []proto.Session{sess})
	}
	check := func(c proto.LauncherCheck) {
		t.Helper()
		c.Agent, c.QuotaScope = "agy", sess.QuotaScope()
		f.checks = map[string]proto.LauncherCheck{"server/agy": c}
		res, ok := s.models().ProbeLauncherHealth(ctx, "server", "agy", model)
		if !ok {
			t.Fatal("the check did not run")
		}
		s.models().RecordHealth(ctx, "server", "agy", res)
	}
	waits := func() bool {
		snap := s.autopullQuotaSnapshot(ctx, now, map[string]map[string]proto.Session{"server": {sess.SessionID: sess}})
		blocked, _ := snap.Check(s.autopullQuotaTarget(ctx, snap, "server", "agy", model, "agy", ""))
		return blocked
	}
	signIn("a")
	check(proto.LauncherCheck{Error: "Individual quota reached. Resets in 3h."})
	if !waits() {
		t.Fatal("a has no quota left")
	}
	signIn("b")
	check(proto.LauncherCheck{OK: true, Model: model})
	if waits() {
		t.Fatal("b has quota")
	}
	signIn("a")
	if !waits() {
		t.Fatal("b's pass counts for a")
	}
}
