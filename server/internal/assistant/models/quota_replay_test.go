package models

import (
	"context"
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

type quotaWrites struct {
	platform.Store
	writes atomic.Int64
}

func (st *quotaWrites) PutSetting(ctx context.Context, key string, value any) error {
	if key == LaunchersHealthKey {
		st.writes.Add(1)
	}
	return st.Store.PutSetting(ctx, key, value)
}

func TestQuotaReplayRegression(t *testing.T) {
	const machine, launcher, scope = "server", "gw-multi", "claude:scope-a"
	const opus, sonnet, gemini = "claude-opus-4-6", "claude-sonnet-4-6", "gemini-4-neon"
	const gateway = "Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 2026-12-22 08:00 UTC"
	now := time.Now().UTC().Truncate(time.Second)
	t0, t1, t2, t3 := now.Add(-4*time.Minute), now.Add(-3*time.Minute), now.Add(-2*time.Minute), now.Add(-time.Minute)
	reset := now.Add(time.Hour)
	limit := func(model, text, sc string, at time.Time) proto.Session {
		s := proto.Session{MachineID: machine, SessionID: model, Launcher: launcher, Agent: "claude", Model: model,
			UpdatedAt: at, TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: text, TurnErrorResetsAt: &reset}
		s.SetQuotaScope(sc)
		return s
	}
	ok := func(t *testing.T, s *Component, model, sc string, at time.Time) {
		s.RecordHealth(t.Context(), machine, launcher, HealthResult{Ok: true, Agent: "claude", Scope: sc, Model: model, At: at, Source: HealthSourceCheck})
	}
	reload := func(s *Component) {
		s.health.Mu.Lock()
		s.health.Loaded, s.health.Recs, s.health.QuotaLimits = false, nil, nil
		s.health.Mu.Unlock()
	}
	assertQuota := func(t *testing.T, s *Component, model string, want bool) {
		t.Helper()
		if h, got := s.ModelQuotaUnavailable(t.Context(), machine, launcher, model); got != want {
			t.Errorf("quota for %s = %v, want %v (kind %s)", model, got, want, h.Kind)
		}
	}
	catalog := proto.LauncherModels{Agent: "claude", Models: []proto.AgentModel{{ID: opus}, {ID: sonnet}, {ID: gemini}}}
	serveCatalog := func(f *serviceHost) {
		f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, _ json.RawMessage) (any, error) { return catalog, nil })
	}
	t.Run("recovered cache is read only unless a stale row must be removed", func(t *testing.T) {
		ctx := t.Context()
		s, f, d := newCrossVendorGatewayFixture(t)
		if _, err := s.MachineLaunchers(ctx, machine); err != nil || s.LauncherQuotaScope(ctx, machine, launcher) != scope {
			t.Fatalf("launcher inventory did not report the active account: %v", err)
		}
		serveCatalog(f)
		st := &quotaWrites{Store: f.Store()}
		f.SetStore(st)
		sess := limit(opus, gateway, scope, t0)
		s.RecordLauncherSessionLimit(ctx, machine, sess)
		_, before := s.QuotaLimitSnapshot(ctx)
		if len(before) != 1 {
			t.Fatalf("want one seeded persistent row, got %v", before)
		}
		ok(t, s, opus, scope, t1)
		f.setSessions(machine, sess)
		d.setSessions(machine, []proto.Session{sess})
		probe := func() {
			var result struct {
				Unavailable map[string]*time.Time `json:"unavailable_models"`
			}
			if err := json.Unmarshal(getJSON(t, s, "/api/v1/machines/server/launchers/gw-multi/models"), &result); err != nil {
				t.Fatal(err)
			}
			if _, blocked := result.Unavailable[opus]; blocked {
				t.Error("HTTP catalog blocked recovered Opus")
			}
			assertQuota(t, s, opus, false)
		}
		writes := st.writes.Load()
		for range 3 {
			probe()
		}
		if got := st.writes.Load() - writes; got != 0 {
			t.Errorf("already absent recovered row caused %d extra writes; want 0", got)
		}
		var raw HealthStore
		if _, err := st.Setting(ctx, LaunchersHealthKey, &raw); err != nil {
			t.Fatal(err)
		}
		raw.QuotaLimits = before
		if err := st.PutSetting(ctx, LaunchersHealthKey, raw); err != nil {
			t.Fatal(err)
		}
		reload(s)
		writes = st.writes.Load()
		probe()
		if got := st.writes.Load() - writes; got != 1 {
			t.Errorf("residual row reconciliation wrote %d times, want 1", got)
		}
		raw = HealthStore{}
		if _, err := st.Setting(ctx, LaunchersHealthKey, &raw); err != nil || len(raw.QuotaLimits) != 0 {
			t.Errorf("residual recovered row still on disk: %v, %v", raw.QuotaLimits, err)
		}
		writes = st.writes.Load()
		probe()
		if got := st.writes.Load() - writes; got != 0 {
			t.Errorf("following read caused %d writes; want 0", got)
		}
	})

	for _, kind := range []struct{ name, model, text string }{
		{"exact", opus, gateway},
		{"family", sonnet, "You've hit your Sonnet limit · resets 5pm (UTC)"},
		{"vendor", opus, "You've hit your weekly limit · resets 5pm (UTC)"},
	} {
		for _, siblingFails := range []bool{false, true} {
			name := kind.name + "/sibling_OK"
			if siblingFails {
				name = kind.name + "/sibling_limit"
			}
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				s, f, d := newCrossVendorGatewayFixture(t)
				old := limit(kind.model, kind.text, scope, t0)
				s.RecordLauncherSessionLimit(ctx, machine, old)
				ok(t, s, gemini, scope, t0.Add(time.Second))
				assertQuota(t, s, kind.model, true)
				ok(t, s, kind.model, scope, t1)
				if siblingFails {
					s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Model: gemini, Scope: scope,
						Kind: ErrKindUsageLimit, Err: gateway, At: t2, Source: HealthSourceCheck, ResetsAt: &reset})
				} else {
					ok(t, s, gemini, scope, t2)
				}
				f.setSessions(machine, old)
				d.setSessions(machine, []proto.Session{old})
				reload(s)
				views, _ := s.QuotaLimitSnapshot(ctx)
				recovered := false
				for _, h := range views {
					recovered = recovered || s.QuotaRecoveredForSession(ctx, h, old, true)
				}
				if !recovered {
					t.Error("autopull did not recognize the durable recovery")
				}
				assertQuota(t, s, kind.model, false)
				assertQuota(t, s, gemini, siblingFails)
				if _, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, kind.model); blocked {
					t.Error("replay restored an old recovered limit")
				}
				newLimit := limit(kind.model, kind.text, scope, t3)
				s.RecordLauncherSessionLimit(ctx, machine, newLimit)
				assertQuota(t, s, kind.model, true)
				s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Kind: ErrKindAuth, Err: "401 Unauthorized", Source: HealthSourceCheck})
				if h, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, "gpt-5.4"); !blocked || h.Kind != ErrKindAuth {
					t.Errorf("non-quota fault no longer blocks entire launcher: %v %s", blocked, h.Kind)
				}
			})
		}
	}

	t.Run("legacy and resolved exact aliases", func(t *testing.T) {
		ctx := t.Context()
		s, _, _ := newCrossVendorGatewayFixture(t)
		putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: launcher, Agent: "claude", Channel: "ch-multi", BaseURL: "https://gw.example/v1"}})
		assertQuota(t, s, "opusplan", false)
		s.RecordLauncherSessionLimit(ctx, machine, limit(opus, gateway, scope, t0))
		for _, m := range []string{"opus", "opusplan"} {
			assertQuota(t, s, m, true)
		}
		for _, m := range []string{"claude-opus-4-5", "sonnet", gemini} {
			assertQuota(t, s, m, false)
		}
		for _, alias := range []string{"opus", "default"} {
			s, _, _ := newCrossVendorGatewayFixture(t)
			putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: launcher, Agent: "claude", Channel: "ch-multi", BaseURL: "https://gw.example/v1"}})
			sess := limit("<synthetic>", gateway, scope, t0)
			sess.RequestedModel = &alias
			s.RecordLauncherSessionLimit(ctx, machine, sess)
			assertQuota(t, s, opus, true)
			assertQuota(t, s, sonnet, alias == "default")
		}
		s, _, _ = newCrossVendorGatewayFixture(t)
		alias := "opus"
		sess := limit("<synthetic>", gateway, scope, t0)
		sess.RequestedModel = &alias
		s.RecordLauncherSessionLimit(ctx, machine, sess)
		assertQuota(t, s, opus, true)
		assertQuota(t, s, "claude-opus-4-5", false)
		_, rows := s.QuotaLimitSnapshot(ctx)
		if len(rows) != 1 || rows[0].Model != opus {
			t.Errorf("known alias was not stored as concrete model: %v", rows)
		}
	})
}

type replayPauseCtxKey struct{}

type settingBarrierStore struct {
	platform.Store
	targetFrame string
	triggerOn   int64
	hits        atomic.Int64
	paused      chan struct{}
	release     chan struct{}
}

func callerHasFrame(substr string) bool {
	var pcs [32]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if strings.Contains(fr.Function, substr) {
			return true
		}
		if !more {
			return false
		}
	}
}

func (b *settingBarrierStore) Setting(ctx context.Context, key string, dst any) (bool, error) {
	if key == LaunchersManagedKey && ctx.Value(replayPauseCtxKey{}) != nil && callerHasFrame(b.targetFrame) {
		if b.hits.Add(1) == b.triggerOn {
			close(b.paused)
			select {
			case <-b.release:
			case <-ctx.Done():
			}
		}
	}
	return b.Store.Setting(ctx, key, dst)
}

func TestQuotaConcurrentReplayDoesNotResurrectRecoveredLimit(t *testing.T) {
	const machine, launcher, scope = "server", "gw-multi", "claude:scope-a"
	const opus, sonnet, gemini = "claude-opus-4-6", "claude-sonnet-4-6", "gemini-4-neon"
	now := time.Now().UTC().Truncate(time.Second)
	t0, t1, t2, t3 := now.Add(-4*time.Minute), now.Add(-3*time.Minute), now.Add(-2*time.Minute), now.Add(-time.Minute)
	reset := now.Add(time.Hour)

	noScopeNoReset := func(model, text string, at time.Time) proto.Session {
		return proto.Session{
			MachineID:     machine,
			SessionID:     "sess-" + model,
			Launcher:      launcher,
			Agent:         "claude",
			Model:         model,
			UpdatedAt:     at,
			TurnErrorKind: proto.TurnErrorUsageLimit,
			TurnError:     text,
		}
	}

	runInterleaved := func(t *testing.T, targetFrame string, triggerOn int64, sess proto.Session, whilePaused func(context.Context, *Component)) *Component {
		t.Helper()
		ctx := t.Context()
		s, f, _ := newCrossVendorGatewayFixture(t)
		_, _ = s.LauncherHealth(ctx, machine, launcher)
		barrier := &settingBarrierStore{
			Store:       f.Store(),
			targetFrame: targetFrame,
			triggerOn:   triggerOn,
			paused:      make(chan struct{}),
			release:     make(chan struct{}),
		}
		f.SetStore(barrier)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(barrier.release) }) }
		t.Cleanup(release)

		replayCtx := context.WithValue(ctx, replayPauseCtxKey{}, true)
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.RecordLauncherSessionLimit(replayCtx, machine, sess)
		}()

		select {
		case <-barrier.paused:
		case <-done:
			t.Fatalf("replay finished without hitting %s barrier (hits=%d)", targetFrame, barrier.hits.Load())
		}
		whilePaused(ctx, s)
		release()
		<-done
		return s
	}

	t.Run("no_scope_no_reset_exact_model_after_ok_probe", func(t *testing.T) {
		ctx := t.Context()
		sess := noScopeNoReset(opus, "API Error: usage limit reached", t0)
		s := runInterleaved(t, "(*Component).RecordHealth", 1, sess, func(ctx context.Context, s *Component) {
			s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: opus, Scope: scope, At: t1, Source: HealthSourceCheck})
		})
		h, ok := s.LauncherHealth(ctx, machine, launcher)
		if !ok || h.State != HealthOK || h.Kind != "" {
			t.Fatalf("stale replay resurrected main health record: ok=%v state=%q kind=%q limits=%v", ok, h.State, h.Kind, h.LimitModels)
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); blocked {
			t.Fatal("stale replay re-blocked recovered Opus")
		}
		if _, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, opus); blocked {
			t.Fatal("LauncherUnusableForModel blocked recovered Opus after stale replay")
		}
	})

	t.Run("no_scope_no_reset_exact_model_after_ok_then_sibling_limit", func(t *testing.T) {
		ctx := t.Context()
		sess := noScopeNoReset(opus, "API Error: usage limit reached", t0)
		s := runInterleaved(t, "(*Component).RecordHealth", 1, sess, func(ctx context.Context, s *Component) {
			s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: opus, Scope: scope, At: t1, Source: HealthSourceCheck})
			s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Model: gemini, Scope: scope, Kind: ErrKindUsageLimit, Err: "API Error: usage limit reached", At: t2, ResetsAt: &reset, Source: HealthSourceCheck})
		})
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); blocked {
			t.Fatal("stale replay resurrected Opus into sibling-failing health record")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, gemini); !blocked {
			t.Fatal("active Gemini limit should remain blocked")
		}
		h, _ := s.LauncherHealth(ctx, machine, launcher)
		if slices.Contains(h.LimitModels, "model:"+opus) {
			t.Fatalf("Opus limit leaked into LimitModels: %v", h.LimitModels)
		}
	})

	for _, tc := range []struct {
		name, model, text, probeModel string
	}{
		{"family", sonnet, "You've hit your Sonnet limit", sonnet},
		{"vendor", opus, "You've hit your weekly limit", opus},
	} {
		t.Run("no_scope_no_reset_"+tc.name+"_after_ok_probe", func(t *testing.T) {
			ctx := t.Context()
			sess := noScopeNoReset(tc.model, tc.text, t0)
			s := runInterleaved(t, "(*Component).RecordHealth", 1, sess, func(ctx context.Context, s *Component) {
				s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: tc.probeModel, Scope: scope, At: t1, Source: HealthSourceCheck})
			})
			h, ok := s.LauncherHealth(ctx, machine, launcher)
			if !ok || h.State != HealthOK || h.Kind != "" {
				t.Fatalf("stale %s replay resurrected health record: ok=%v state=%q kind=%q limits=%v", tc.name, ok, h.State, h.Kind, h.LimitModels)
			}
			if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, tc.model); blocked {
				t.Fatalf("stale %s replay re-blocked recovered model %s", tc.name, tc.model)
			}
		})
	}

	t.Run("save_account_quota_interleaved_while_sibling_keeps_record_failing", func(t *testing.T) {
		ctx := t.Context()
		s, f, _ := newCrossVendorGatewayFixture(t)
		s.RecordHealth(ctx, machine, launcher, HealthResult{
			Agent: "claude", Model: gemini, Scope: scope,
			Kind: ErrKindUsageLimit, Err: "API Error: usage limit reached",
			At: t0, ResetsAt: &reset, Source: HealthSourceCheck,
		})
		sess := proto.Session{
			MachineID:         machine,
			SessionID:         "sess-dual-family",
			Launcher:          launcher,
			Agent:             "claude",
			Model:             opus,
			UpdatedAt:         t0,
			TurnErrorKind:     proto.TurnErrorUsageLimit,
			TurnError:         "You've hit your Opus limit and Sonnet limit",
			TurnErrorResetsAt: &reset,
		}
		sess.SetQuotaScope(scope)

		barrier := &settingBarrierStore{
			Store:       f.Store(),
			targetFrame: "(*Component).saveAccountQuota",
			triggerOn:   3, // after i=0 (opus) captured Gemini-failing snapshot, before book.Mu.Lock
			paused:      make(chan struct{}),
			release:     make(chan struct{}),
		}
		f.SetStore(barrier)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(barrier.release) }) }
		t.Cleanup(release)

		replayCtx := context.WithValue(ctx, replayPauseCtxKey{}, true)
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.RecordLauncherSessionLimit(replayCtx, machine, sess)
		}()

		select {
		case <-barrier.paused:
		case <-done:
			t.Fatalf("saveAccountQuota finished without hitting barrier (hits=%d)", barrier.hits.Load())
		}
		// Opus OK updates ModelSucceededAt while Gemini keeps record State=HealthFailing, Model=gemini.
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: opus, Scope: scope, At: t1, Source: HealthSourceCheck})
		release()
		<-done

		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); blocked {
			t.Fatal("saveAccountQuota resurrected recovered Opus limit while sibling kept record failing")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, sonnet); !blocked {
			t.Fatal("unrecovered Sonnet limit should remain blocked")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, gemini); !blocked {
			t.Fatal("active Gemini limit should remain blocked")
		}
		_, rows := s.QuotaLimitSnapshot(ctx)
		for _, row := range rows {
			if row.Family == "opus" {
				t.Fatalf("recovered opus row persisted in QuotaLimits: %+v", rows)
			}
		}
	})

	t.Run("sibling_vendor_ok_and_newer_session_limit_still_block", func(t *testing.T) {
		ctx := t.Context()
		sess := noScopeNoReset(opus, "API Error: usage limit reached", t0)
		s := runInterleaved(t, "(*Component).RecordHealth", 1, sess, func(ctx context.Context, s *Component) {
			s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: gemini, Scope: scope, At: t1, Source: HealthSourceCheck})
		})
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); !blocked {
			t.Fatal("unrelated Gemini OK must not suppress Opus session limit")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, gemini); blocked {
			t.Fatal("Opus session limit must not cross-block Gemini")
		}

		// Recovery at t2 followed by a newer Opus session limit at t3 must block Opus again.
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: opus, Scope: scope, At: t2, Source: HealthSourceCheck})
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); blocked {
			t.Fatal("Opus should be available after t2 recovery")
		}
		s.RecordLauncherSessionLimit(ctx, machine, noScopeNoReset(opus, "API Error: usage limit reached", t3))
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); !blocked {
			t.Fatal("newer Opus session limit after recovery must block Opus")
		}
	})

	t.Run("concurrent_race_interleaving", func(t *testing.T) {
		ctx := t.Context()
		s, _, _ := newCrossVendorGatewayFixture(t)
		oldSess := noScopeNoReset(opus, "API Error: usage limit reached", t0)
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: opus, Scope: scope, At: t1, Source: HealthSourceCheck})

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for range 5 {
					s.RecordLauncherSessionLimit(ctx, machine, oldSess)
					_, _ = s.ModelQuotaUnavailable(ctx, machine, launcher, opus)
					_ = s.HealthRecords(ctx, "", machine)
					_, _ = s.QuotaLimitSnapshot(ctx)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 5 {
				s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Model: gemini, Scope: scope, Kind: ErrKindUsageLimit, Err: "API Error: usage limit reached", At: t2, ResetsAt: &reset, Source: HealthSourceCheck})
				s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: gemini, Scope: scope, At: t3, Source: HealthSourceCheck})
			}
		}()
		close(start)
		wg.Wait()

		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); blocked {
			t.Fatal("concurrent old replay resurrected recovered Opus")
		}
	})
}
