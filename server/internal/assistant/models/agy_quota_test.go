package models

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	agyMain  = "gemini-4-carbon" // the default model
	agyOther = "gemini-4-neon-high"
)

func agyScope(account string) string {
	if account == "" {
		return ""
	}
	return proto.RuntimeAccountQuotaScope("agy", "agy", account)
}

// agyNode is a computer whose agy launcher is signed in to one account at a time: its launcher list and its checks go by
// that account, and it counts what it is asked.
type agyNode struct {
	t *testing.T
	s *Component
	h *serviceHost
	d *fleetDevsT5

	mu        sync.Mutex
	account   string
	exhausted map[string]bool // "account/model"
	down      bool            // a check fails to answer
	nameless  bool            // a check names no account
	unlisted  bool            // the launcher list names none
	block     chan struct{}   // a check waits for it
	meanwhile func()          // happens during the next check
	listing   func()          // happens while the launchers are listed next
	checks    []string        // the models checked
	modelRPCs int
	turns     []proto.Session
}

func newAgyNode(t *testing.T, account string) *agyNode {
	s, h := pickerServiceL2(t, map[string]ModelTier{
		"dev":     {CandidatePolicy: CandidatePolicyOrdered, Candidates: []TierCandidate{{Launcher: "agy", Model: agyMain}, {Launcher: "fast"}}},
		"other":   {CandidatePolicy: CandidatePolicyOrdered, Candidates: []TierCandidate{{Launcher: "agy", Model: agyOther}, {Launcher: "fast"}}},
		"default": {CandidatePolicy: CandidatePolicyOrdered, Candidates: []TierCandidate{{Launcher: "agy"}, {Launcher: "fast"}}},
		"later":   {CandidatePolicy: CandidatePolicyOrdered, Candidates: []TierCandidate{{Launcher: "fast"}, {Launcher: "agy", Model: agyMain}}},
	})
	h.hello.Agents.LauncherHealth.Enabled = nil
	n := &agyNode{t: t, s: s, h: h, d: newFleetDevsT5(), account: account, exhausted: map[string]bool{}}
	n.d.add("server", "server")
	h.setDevsT5(n.d)
	h.answerNode(assistantwire.DeviceLaunchersList, func(string, json.RawMessage) (any, error) {
		n.mu.Lock()
		listing := n.listing
		n.listing = nil
		n.mu.Unlock()
		if listing != nil {
			listing()
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		l := agyRuntimeLauncher
		if l.QuotaScope = agyScope(n.account); n.unlisted {
			l.QuotaScope = ""
		}
		return map[string]any{"launchers": []proto.Launcher{{Name: "claude"}, {Name: "fast", Model: "m-fast"}, l}}, nil
	})
	h.answerNode(assistantwire.DeviceLaunchersModels, func(string, json.RawMessage) (any, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.modelRPCs++
		return proto.LauncherModels{Agent: "agy", Models: []proto.AgentModel{{ID: agyMain, Default: true}, {ID: agyOther}}}, nil
	})
	h.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, raw json.RawMessage) (any, error) {
		var p struct{ Name, Model string }
		if err := json.Unmarshal(raw, &p); err != nil || p.Name != "agy" {
			return proto.LauncherCheck{OK: true, Agent: "claude", Model: "m-fast"}, err
		}
		n.mu.Lock()
		n.checks = append(n.checks, p.Model)
		block, meanwhile := n.block, n.meanwhile
		n.meanwhile = nil
		n.mu.Unlock()
		if block != nil {
			<-block
		}
		if meanwhile != nil {
			meanwhile()
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.down {
			return nil, errors.New("the check did not answer")
		}
		c := proto.LauncherCheck{OK: true, Agent: "agy", Model: p.Model, QuotaScope: agyScope(n.account)}
		if n.exhausted[n.account+"/"+p.Model] {
			c.OK, c.Model, c.Error = false, "", "Individual quota reached. Resets in 3h." // a failed check names no model
		}
		if n.nameless {
			c.QuotaScope = ""
		}
		return c, nil
	})
	return n
}

// lists adds a turn that ended on the usage limit at at to what the node lists, stamped with account.
func (n *agyNode) lists(id, account, model string, at time.Time) proto.Session {
	reset := time.Now().Add(3 * time.Hour).UTC().Truncate(time.Second)
	sess := proto.Session{SessionID: id, Launcher: "agy", Agent: "agy", Model: model, Status: proto.StatusIdle, UpdatedAt: at,
		TurnError: "Individual quota reached.", TurnErrorKind: proto.TurnErrorUsageLimit, TurnErrorResetsAt: &reset}
	sess.SetQuotaScope(agyScope(account))
	n.turns = append(n.turns, sess)
	n.d.setSessions("server", n.turns)
	return sess
}

func (n *agyNode) signIn(account string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.account = account
}

// restamp is the node listing its turns again, with whoever is signed in now.
func (n *agyNode) restamp() {
	for i := range n.turns {
		n.turns[i].SetQuotaScope(agyScope(n.account))
	}
	n.d.setSessions("server", n.turns)
}

// check is one the user or the health round runs.
func (n *agyNode) check(model string) {
	n.t.Helper()
	res, got := n.s.ProbeLauncherHealth(n.t.Context(), "server", "agy", model)
	if !got {
		n.t.Fatal("the check did not run")
	}
	n.s.RecordHealth(n.t.Context(), "server", "agy", res)
	n.checked()
}

// checked is the models checked since it was last asked.
func (n *agyNode) checked() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.checks
	n.checks = nil
	return out
}

// restart makes the hub again on the same store.
func (n *agyNode) restart() { n.s = newServiceOn(n.t, n.h, n.s.host.Store()) }

// later lets the spacing of checks pass.
func (n *agyNode) later() { passRecheckGap(n.s) }

// waitChecks waits until the node was asked for so many checks, waitJoined until so many callers wait for one they share.
func (n *agyNode) waitChecks(count int) {
	n.waitFor(func() bool { n.mu.Lock(); defer n.mu.Unlock(); return len(n.checks) >= count })
}

func (n *agyNode) waitJoined(count int) {
	n.waitFor(func() bool {
		n.s.health.Mu.Lock()
		defer n.s.health.Mu.Unlock()
		for _, rc := range n.s.health.Recheck {
			return rc.Waiters >= count
		}
		return false
	})
}

func (n *agyNode) waitFor(done func() bool) {
	for end := time.Now().Add(5 * time.Second); !done() && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond) // sleep-ok: polls until the other goroutines are where the test needs them
	}
}

func (n *agyNode) picks(when, tier, want string, checked ...string) TierPick {
	n.t.Helper()
	p, err := n.s.PickTierCandidate(n.t.Context(), tier, TierFacts{Machine: "server"})
	if got := n.checked(); err != nil || p.Tier.Launcher != want || !slices.Equal(got, checked) {
		n.t.Fatalf("%s: tier %s runs on %q, want %q; checked %v, want %v; checks %+v, err %v", when, tier, p.Tier.Launcher, want, got, checked, p.Checks, err)
	}
	return p
}

func (n *agyNode) stored() string {
	n.t.Helper()
	var raw json.RawMessage
	if _, err := n.s.host.Store().Setting(n.t.Context(), LaunchersHealthKey, &raw); err != nil {
		n.t.Fatal(err)
	}
	return string(raw)
}

func TestAgyQuotaPassedOverUntilResetOrAnotherAccount(t *testing.T) {
	limited := func(t *testing.T) *agyNode {
		n := newAgyNode(t, "a")
		n.exhausted["a/"+agyMain] = true
		sess := n.lists("limited", "a", agyMain, time.Now().Add(-time.Hour))
		p := n.picks("a failure nobody checked", "dev", "fast", agyMain)
		if reason := p.Checks[0].Reason; !strings.Contains(reason, "usage_limit") || !strings.Contains(reason, sess.TurnErrorResetsAt.Format(time.RFC3339)) {
			t.Fatalf("the reason does not name the limit and its reset: %q", reason)
		}
		n.picks("the default model is the limited one", "default", "fast")
		n.picks("another model has quota left", "other", "agy")
		if !n.s.AgyDefaultModelExhausted(t.Context(), "server", "agy", "agy") {
			t.Fatal("a start with no model would run on the limited default")
		}
		for _, model := range []string{agyMain, ""} {
			err := n.s.ModelQuotaRefusal(t.Context(), "server", "agy", model)
			if err == nil || strings.Contains(err.Error(), "待验证") || !strings.Contains(err.Error(), agyMain) {
				t.Fatalf("a start on the launcher with model %q: %v", model, err)
			}
		}
		if err := n.s.ModelQuotaRefusal(t.Context(), "server", "agy", agyOther); err != nil {
			t.Fatalf("a start on another model: %v", err)
		}
		return n
	}
	t.Run("reset", func(t *testing.T) {
		n := limited(t)
		n.exhausted["a/"+agyMain] = false
		n.check(agyMain)
		n.picks("after the reset", "dev", "agy")
		n.picks("after the reset", "default", "agy")
		if err := n.s.ModelQuotaRefusal(t.Context(), "server", "agy", agyMain); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("account", func(t *testing.T) {
		n := limited(t)
		n.later()
		n.signIn("b")
		n.s.InvalidateLauncherListCache("server")
		n.picks("signed in to an account with quota", "dev", "agy", agyMain)
		n.picks("already checked", "dev", "agy")
	})
	for _, stamp := range []string{"a", ""} {
		t.Run("named launcher after a switch, stamped "+stamp, func(t *testing.T) {
			n := newAgyNode(t, "a")
			n.picks("the launcher list is read", "later", "fast")
			n.lists("limited", stamp, agyMain, time.Now().Add(-time.Hour))
			n.signIn("b")
			if stamp != "" {
				n.s.InvalidateLauncherListCache("server") // else the check is what finds the new account
			}
			for i, want := range [][]string{{agyMain}, nil, nil} {
				err := n.s.ModelQuotaRefusal(t.Context(), "server", "agy", agyMain)
				if got := n.checked(); err != nil || !slices.Equal(got, want) {
					t.Fatalf("start %d: checked %v, want %v: %v", i+1, got, want, err)
				}
				if i == 1 {
					n.restart()
				}
			}
		})
	}
}

// Neither a clock nor a later listing makes an old failure hold back an account that a check found usable, and a hub that
// restarts judges the same records alike. A failure after that counts.
func TestAgyQuotaCheckedAccountKeepsRunning(t *testing.T) {
	for _, clock := range []struct {
		name string
		off  time.Duration
	}{{"same clock", 0}, {"node ahead", 5 * time.Minute}, {"node behind", -5 * time.Minute}} {
		for _, stamp := range []string{"a", "b", ""} {
			t.Run(clock.name+"/stamped "+stamp, func(t *testing.T) {
				n, now := newAgyNode(t, "b"), time.Now().Add(clock.off)
				n.lists("before the switch", stamp, agyMain, now.Add(-time.Minute))
				n.check(agyMain)
				n.picks("checked", "dev", "agy")
				n.restamp()
				n.picks("listed again", "dev", "agy")
				n.restart()
				n.picks("restarted", "dev", "agy")

				late := n.lists("settles late", "a", agyMain, now.Add(-30*time.Second))
				n.s.LauncherLimitTurnSettled(t.Context(), "server", late.SessionID)
				n.picks("an old turn settles late: whose it is, only a check tells", "dev", "agy", agyMain)
				n.picks("checked once", "dev", "agy")
				n.restart()
				n.picks("restarted after it", "dev", "agy")

				late = n.lists("settles later still", "b", agyMain, now.Add(-20*time.Second))
				n.s.LauncherLimitTurnSettled(t.Context(), "server", late.SessionID)
				n.picks("one with the current account's stamp", "dev", "agy", agyMain)
				n.picks("checked once", "dev", "agy")
				n.later()

				n.exhausted["b/"+agyMain] = true
				last := n.lists("new", "b", agyMain, now.Add(time.Second))
				n.s.LauncherLimitTurnSettled(t.Context(), "server", last.SessionID)
				n.picks("a new failure", "dev", "fast", agyMain)
				n.picks("checked: no quota", "dev", "fast")
				n.restart()
				n.picks("restarted after the new failure", "dev", "fast")
			})
		}
	}
}

// However many turns a check settled, one more late turn brings none of them back.
func TestAgyQuotaManySettledTurnsStaySettled(t *testing.T) {
	n, now := newAgyNode(t, "a"), time.Now()
	for i := range 105 {
		n.lists(fmt.Sprint("settled ", i), "a", agyMain, now.Add(-time.Duration(i+1)*time.Minute))
	}
	n.check(agyMain)
	n.picks("checked", "dev", "agy")
	for i := range 3 {
		late := n.lists(fmt.Sprint("late ", i), "b", agyMain, now.Add(-time.Duration(i+1)*time.Second))
		n.s.LauncherLimitTurnSettled(t.Context(), "server", late.SessionID)
	}
	n.picks("late turns of another account", "dev", "agy", agyMain)
	n.picks("one check for them all", "dev", "agy")
}

// A failed turn is known by its session and its own time together: neither another session's of the same moment nor a row
// without a time passes for one that is settled, and both can be settled.
func TestAgyQuotaTurnsGoByTheirSession(t *testing.T) {
	for name, at := range map[string]time.Time{"same moment": time.Now().Add(-time.Minute).Truncate(time.Millisecond), "no time": {}} {
		t.Run(name, func(t *testing.T) {
			n := newAgyNode(t, "a")
			n.lists("first", "a", agyMain, at)
			n.check(agyMain)
			n.picks("checked", "dev", "agy")
			n.restart()
			n.picks("restarted", "dev", "agy")

			n.exhausted["a/"+agyMain] = true
			n.lists("second", "a", agyMain, at)
			n.picks("another session fails", "dev", "fast", agyMain)
			n.exhausted["a/"+agyMain] = false
			n.check(agyMain)
			n.picks("both settled", "dev", "agy")

			n.later()
			n.exhausted["a/"+agyMain] = true
			if !at.IsZero() {
				n.turns[0].UpdatedAt = at.Add(time.Minute)
				n.d.setSessions("server", n.turns)
			}
			n.s.LauncherLimitTurnSettled(t.Context(), "server", "first")
			n.picks("the first session fails again", "dev", "fast", agyMain)
			n.restart()
			n.picks("restarted after it", "dev", "fast")
		})
	}
}

// The account in use runs out while the node names another one: back on it, the failure still has to be checked.
func TestAgyQuotaFailureUnderAnotherAccountsNameIsChecked(t *testing.T) {
	for _, answers := range []bool{true, false} {
		t.Run(fmt.Sprint("the check answers ", answers), func(t *testing.T) {
			n := newAgyNode(t, "b")
			n.check(agyMain)
			n.picks("checked", "dev", "agy")
			n.exhausted["b/"+agyMain] = true
			n.down = !answers
			sess := n.lists("b's, listed as a's", "a", agyMain, time.Now().Add(-time.Second))
			n.s.LauncherLimitTurnSettled(t.Context(), "server", sess.SessionID)
			p := n.picks("the launcher list names b", "dev", "fast", agyMain)
			if unverified := strings.Contains(p.Checks[0].Reason, "待验证"); unverified == answers {
				t.Fatalf("the reason: %q", p.Checks[0].Reason)
			}
			n.restart()
			if p, err := n.s.PickTierCandidate(t.Context(), "dev", TierFacts{Machine: "server"}); err != nil || p.Tier.Launcher != "fast" {
				t.Fatalf("restarted: %+v %v", p.Checks, err)
			}
		})
	}
}

// b's limit gives way to a check of a, or to another fault, and no failed turn is listed: only a check tells whether it
// still holds.
func TestAgyQuotaLimitOffTheRecordIsChecked(t *testing.T) {
	for name, goes := range map[string]func(n *agyNode){
		"another account passes": func(n *agyNode) {
			n.signIn("a")
			n.s.InvalidateLauncherListCache("server")
			n.later()
			n.picks("signed in to a", "dev", "agy", agyMain)
			n.picks("a is checked", "dev", "agy")
			n.signIn("b")
			n.s.InvalidateLauncherListCache("server")
		},
		"signed out": func(n *agyNode) {
			n.s.RecordHealth(n.t.Context(), "server", "agy", HealthResult{Err: "not logged in", NotLoggedIn: true, Kind: ErrKindNotLoggedIn, Agent: "agy", Source: HealthSourceCheck})
			n.check(agyOther)
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newAgyNode(t, "b")
			n.exhausted["b/"+agyMain] = true
			n.check(agyMain)
			n.picks("b has no quota", "dev", "fast")
			goes(n)
			n.restart()
			n.later()
			n.picks("signed in to b", "dev", "fast", agyMain)
			n.picks("the other model", "other", "agy")
			n.picks("b is checked", "dev", "fast")
		})
	}
}

// The health rounds and the starts check a model through one door: together once, and then not again for a while.
func TestAgyQuotaRoundsAndStartsShareTheirChecks(t *testing.T) {
	limited := func(t *testing.T) *agyNode {
		n := newAgyNode(t, "b")
		n.picks("the launcher list is read", "later", "fast")
		for _, model := range []string{agyMain, agyOther} {
			sess := n.lists(model, "a", model, time.Now().Add(-time.Hour))
			n.s.RecordLauncherSessionLimit(t.Context(), "server", sess)
		}
		return n
	}
	t.Run("at once", func(t *testing.T) {
		n := limited(t)
		n.block = make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() { n.s.HealthRound(t.Context(), true) })
		n.waitChecks(1)
		n.mu.Lock()
		tier := map[string]string{agyMain: "dev", agyOther: "other"}[n.checks[0]]
		n.mu.Unlock()
		wg.Go(func() {
			if p, err := n.s.PickTierCandidate(t.Context(), tier, TierFacts{Machine: "server"}); err != nil || p.Tier.Launcher != "agy" {
				t.Errorf("the start: %+v %v", p.Checks, err)
			}
		})
		n.waitJoined(1)
		close(n.block)
		wg.Wait()
		if got := n.checked(); len(got) != 1 {
			t.Fatalf("the round and the start checked %v", got)
		}
	})
	t.Run("one after another", func(t *testing.T) {
		n := limited(t)
		n.down = true
		n.picks("a start", "dev", "fast", agyMain)
		n.picks("a start on the other model", "other", "fast", agyOther)
		n.s.HealthRound(t.Context(), true)
		if got := n.checked(); len(got) != 0 {
			t.Fatalf("a round right after the starts checked %v", got)
		}
		n.later()
		n.s.HealthRound(t.Context(), true)
		got := n.checked()
		if len(got) != 1 {
			t.Fatalf("a round later checked %v", got)
		}
		n.picks("a start right after the round", map[string]string{agyMain: "dev", agyOther: "other"}[got[0]], "fast")
	})
	t.Run("two models pass", func(t *testing.T) {
		n := limited(t)
		n.meanwhile = func() { n.check(agyOther) }
		n.picks("one while the other is checked", "dev", "agy")
		n.picks("the other", "other", "agy")
		n.restart()
		n.picks("restarted", "dev", "agy")
		n.picks("restarted", "other", "agy")
	})
	t.Run("one passes, the other fails", func(t *testing.T) {
		n := newAgyNode(t, "b")
		n.exhausted["b/"+agyMain] = true
		n.meanwhile = func() { n.check(agyOther) }
		n.check(agyMain)
		n.picks("the one without quota", "dev", "fast")
		n.picks("the other", "other", "agy")
	})
	for source, fail := range map[string]func(n *agyNode){
		"turn": func(n *agyNode) {
			sess := n.lists("meanwhile", "b", agyMain, time.Now().Add(-2*time.Hour)) // by a clock that is behind
			n.s.LauncherLimitTurnSettled(n.t.Context(), "server", sess.SessionID)
		},
		"start": func(n *agyNode) {
			n.s.RecordHealth(n.t.Context(), "server", "agy", HealthResult{Agent: "agy", Model: agyMain, Kind: ErrKindUsageLimit, Err: "Individual quota reached.", Source: HealthSourceStart})
		},
	} {
		t.Run("a "+source+" of the model fails meanwhile", func(t *testing.T) {
			n := limited(t)
			n.meanwhile = func() { fail(n); n.check(agyOther) }
			n.picks("the failure stands", "dev", "fast")
			n.picks("the other model passed", "other", "agy")
		})
	}
}

// The hub's list still names the checked account when the next one runs out.
func TestAgyQuotaNextAccountFailureCounts(t *testing.T) {
	n := newAgyNode(t, "a")
	n.check(agyMain)
	n.picks("checked", "dev", "agy")
	n.signIn("b")
	n.exhausted["b/"+agyMain] = true
	sess := n.lists("on b", "b", agyMain, time.Now().Add(-10*time.Minute))
	n.s.LauncherLimitTurnSettled(t.Context(), "server", sess.SessionID)
	n.picks("the next account ran out", "dev", "fast", agyMain)
	n.restart()
	n.picks("restarted", "dev", "fast")

	n.signIn("a")
	n.s.InvalidateLauncherListCache("server")
	n.later()
	n.picks("back to the account with quota", "dev", "agy", agyMain)

	n.restamp()
	n.picks("listed again as that account's", "dev", "agy")
	n.signIn("b")
	n.s.InvalidateLauncherListCache("server")
	n.later()
	n.picks("and to the one without, whose turn still names the other", "dev", "fast", agyMain)
}

// A failure that names no account is not made the current one's by a check or a failure of another model.
func TestAgyQuotaUnnamedFailureStaysInDoubt(t *testing.T) {
	for _, next := range []struct {
		name string
		do   func(n *agyNode)
	}{
		{"another model passes", func(n *agyNode) { n.check(agyOther) }},
		{"another model fails", func(n *agyNode) {
			sess := n.lists("this one's", "a", agyOther, time.Now())
			n.s.LauncherLimitTurnSettled(t.Context(), "server", sess.SessionID)
		}},
	} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, unnamed first %v", next.name, first), func(t *testing.T) {
				n := newAgyNode(t, "a")
				n.picks("the launcher list is read", "later", "fast")
				if !first {
					next.do(n)
				}
				sess := n.lists("unnamed", "", agyMain, time.Now().Add(-time.Hour))
				n.s.LauncherLimitTurnSettled(t.Context(), "server", sess.SessionID)
				if first {
					next.do(n)
				}
				n.picks("the account has quota", "dev", "agy", agyMain)
			})
		}
	}
}

// Another model's failures, whomever they name, leave a checked model alone.
func TestAgyQuotaCheckedModelOutlivesAnothersFailures(t *testing.T) {
	n, now := newAgyNode(t, "a"), time.Now()
	n.picks("the launcher list is read", "later", "fast")
	n.lists("before the check", "a", agyMain, now.Add(-time.Minute))
	n.check(agyMain)
	n.lists("another account's", "b", agyOther, now.Add(-time.Hour))
	n.lists("this one's", "a", agyOther, now.Add(-time.Second))
	n.picks("the checked model", "dev", "agy")
	n.picks("still", "dev", "agy")
}

// A check that names no account speaks for whom the launcher list named, not for the next one.
func TestAgyQuotaNamelessCheckIsNotTheNextAccounts(t *testing.T) {
	for _, listed := range []string{"a", ""} {
		t.Run("listed as "+listed, func(t *testing.T) {
			n := newAgyNode(t, listed)
			n.nameless = true
			n.picks("the launcher list is read", "later", "fast")
			n.lists("old", listed, agyMain, time.Now().Add(-time.Hour))
			n.check(agyMain)
			n.picks("checked", "dev", "agy")
			n.signIn("b")
			n.exhausted["b/"+agyMain] = true
			n.restamp()
			n.s.InvalidateLauncherListCache("server")
			n.picks("another account", "dev", "fast", agyMain)
			n.later()
			n.exhausted["b/"+agyMain] = false
			n.check(agyMain)
			n.picks("checked too", "dev", "agy")
		})
	}
}

// Nor for the one of a list read before the account changed.
func TestAgyQuotaNamelessCheckReadsTheListAgain(t *testing.T) {
	n := newAgyNode(t, "a")
	n.nameless = true
	n.picks("the launcher list is read", "later", "fast")
	n.lists("old", "", agyMain, time.Now().Add(-time.Hour))
	n.signIn("b")
	n.picks("another account since", "dev", "agy", agyMain)
	n.signIn("a")
	n.exhausted["a/"+agyMain] = true
	n.s.InvalidateLauncherListCache("server")
	n.later()
	n.picks("back to the one without quota", "dev", "fast", agyMain)
}

// A limit on record survives another fault that covered it for a while.
func TestAgyQuotaOutlivesAnotherFault(t *testing.T) {
	n := newAgyNode(t, "a")
	n.exhausted["a/"+agyMain] = true
	n.lists("limited", "a", agyMain, time.Now().Add(-time.Hour))
	n.check(agyMain)
	n.picks("no quota", "dev", "fast")
	n.s.RecordHealth(t.Context(), "server", "agy", HealthResult{Err: "not logged in", NotLoggedIn: true, Kind: ErrKindNotLoggedIn, Agent: "agy", Source: HealthSourceCheck})
	n.check(agyOther)
	n.down = true
	if p, err := n.s.PickTierCandidate(t.Context(), "dev", TierFacts{Machine: "server"}); err != nil || p.Tier.Launcher != "fast" {
		t.Fatalf("the limit went with the other fault: %+v %v", p, err)
	}
}

func TestAgyQuotaViewsOnlyRead(t *testing.T) {
	ctx := t.Context()
	n := newAgyNode(t, "b")
	n.picks("no limit", "dev", "agy") // the launcher list is read
	n.s.CacheLauncherModelRows(ctx, "server", "agy", nil)
	n.lists("another account's", "a", agyMain, time.Now().Add(-time.Hour))
	n.mu.Lock()
	n.modelRPCs = 0
	n.mu.Unlock()
	before := n.stored()
	view := WithReadOnlyHealth(ctx)
	if p, err := n.s.PickTierCandidate(view, "dev", TierFacts{Machine: "server"}); err != nil || p.Tier.Launcher != "fast" || !strings.Contains(p.Checks[0].Reason, "待验证") {
		t.Fatalf("the preview does not say that the limit is unverified: %+v %v", p, err)
	}
	if _, blocked := n.s.ModelQuotaUnavailable(view, "server", "agy", agyMain); !blocked {
		t.Fatal("the preview's verdict is not the start's")
	}
	limits, pending := n.s.LauncherModelQuotaView(ctx, "server", "agy", proto.LauncherModels{Agent: "agy", Models: []proto.AgentModel{{ID: agyMain}, {ID: agyOther}}})
	if _, limited := limits[agyMain]; !limited || len(limits) != 1 || !slices.Equal(pending, []string{agyMain}) {
		t.Fatalf("the model list shows limits %v, pending %v", limits, pending)
	}
	launchers, err := n.s.PickerLaunchersOn(ctx, "server", "")
	if err != nil {
		t.Fatal(err)
	}
	n.s.PickerTiers(ctx, "server", launchers)
	if _, err := n.s.MachinePresets(ctx, "server", ""); err != nil {
		t.Fatal(err)
	}
	n.s.LauncherUnusable(view, "server", "agy")
	n.s.AgyDefaultModelExhausted(view, "server", "agy", "agy")
	n.mu.Lock()
	rpcs := n.modelRPCs
	n.mu.Unlock()
	if got := n.checked(); len(got) != 0 || rpcs != 0 || n.stored() != before {
		t.Fatalf("a view checked %v, asked for the models %d times or wrote the records:\n%s\n%s", got, rpcs, before, n.stored())
	}
	n.picks("a start on the same evidence", "dev", "agy", agyMain)
	if n.stored() == before {
		t.Fatal("the start kept nothing of its check")
	}

	// Another fault: a start checks whether it is over, a view does not.
	n.s.RecordHealth(ctx, "server", "agy", HealthResult{Err: "not logged in", NotLoggedIn: true, Kind: ErrKindNotLoggedIn, Agent: "agy", Source: HealthSourceCheck})
	n.later()
	if _, bad := n.s.LauncherUnusableNowForModel(view, "server", "agy", agyMain); !bad || len(n.checked()) != 0 {
		t.Fatalf("a view of a signed-out launcher: unusable %v, or it was checked", bad)
	}
	if _, bad := n.s.LauncherUnusableNowForModel(ctx, "server", "agy", agyMain); bad || len(n.checked()) != 1 {
		t.Fatalf("a start after the launcher signed in: unusable %v, or it was not checked once", bad)
	}
}

// The node lists a recorded failure under the account that signed in since: the preview is as unsure as the start.
func TestAgyQuotaPreviewDoubtsARestampedFailure(t *testing.T) {
	n := newAgyNode(t, "a")
	n.exhausted["a/"+agyMain] = true
	n.lists("a's", "a", agyMain, time.Now().Add(-time.Hour))
	n.check(agyMain)
	n.picks("no quota", "dev", "fast")
	n.later()
	n.signIn("b")
	n.restamp()
	n.s.InvalidateLauncherListCache("server")
	n.s.LaunchersHere(t.Context(), "server")
	if p, err := n.s.PickTierCandidate(WithReadOnlyHealth(t.Context()), "dev", TierFacts{Machine: "server"}); err != nil || p.Tier.Launcher != "fast" || !strings.Contains(p.Checks[0].Reason, "待验证") {
		t.Fatalf("the preview is sure of another account's limit: %+v %v", p.Checks, err)
	}
	n.picks("the start checks it", "dev", "agy", agyMain)
}

// Whom a failed turn or the launcher names, or that one of them names nobody, does not tell whose quota ran out: the model
// is checked once, and the start goes by that.
func TestAgyQuotaUncheckedFailureIsCheckedOnce(t *testing.T) {
	for _, c := range []struct{ name, stamp, listed string }{
		{"the current account's name", "a", "a"},
		{"another's name", "b", "a"},
		{"no name", "", "a"},
		{"the current account cannot be read", "a", ""},
	} {
		for _, answer := range []string{"passes", "names nobody", "no quota", "none"} {
			t.Run(c.name+"/"+answer, func(t *testing.T) {
				n := newAgyNode(t, "a")
				n.unlisted = c.listed == ""
				n.exhausted["a/"+agyMain], n.nameless, n.down = answer == "no quota", answer == "names nobody", answer == "none"
				n.lists("past its reset for all we know", c.stamp, agyMain, time.Now().Add(-time.Hour))
				want := "agy"
				if answer == "no quota" || answer == "none" {
					want = "fast"
				}
				p := n.picks("unchecked", "dev", want, agyMain)
				var again []string // no quota for a, but is it still a?
				if answer == "none" || answer == "no quota" && c.listed == "" {
					again = []string{agyMain}
				}
				if want == "fast" && strings.Contains(p.Checks[0].Reason, "待验证") != (again != nil) {
					t.Fatalf("the reason: %q", p.Checks[0].Reason)
				}
				n.picks("checked just now", "dev", want)
				n.later()
				n.picks("checked before", "dev", want, again...)
				n.restart()
				n.picks("restarted", "dev", want, again...)
			})
		}
	}
	t.Run("a record from before there were proofs, the current account cannot be read", func(t *testing.T) {
		n := newAgyNode(t, "a")
		n.unlisted = true
		n.s.RecordHealth(t.Context(), "server", "agy", HealthResult{Err: "not logged in", NotLoggedIn: true, Kind: ErrKindNotLoggedIn, Agent: "agy", Source: HealthSourceCheck})
		reset := time.Now().Add(time.Hour)
		n.s.health.Mu.Lock()
		for key := range n.s.health.Recs {
			n.s.health.Recs[key] = &LauncherHealth{Machine: "server", Launcher: "agy", Agent: "agy", Model: agyMain, State: HealthFailing, Kind: ErrKindUsageLimit, Error: "Individual quota reached.",
				CheckedAt: time.Now().Add(-time.Hour), QuotaScope: agyScope("b"), LimitModels: []string{"model:" + agyMain}, LimitResets: map[string]time.Time{"model:" + agyMain: reset}, ResetsAt: &reset}
		}
		n.s.health.Mu.Unlock()
		n.picks("b's limit, for all it says", "dev", "agy", agyMain)
	})
	t.Run("nobody is named anywhere", func(t *testing.T) {
		n := newAgyNode(t, "")
		n.lists("limited", "", agyMain, time.Now().Add(-time.Hour))
		n.picks("counts as it is", "dev", "fast")
		n.s.HealthRound(t.Context(), true)
		if got := n.checked(); !slices.Equal(got, []string{agyMain}) {
			t.Fatalf("the health round checked %v", got)
		}
		n.picks("the round found it over", "dev", "agy")
	})
}

// b passed since a ran out, and now nobody can tell who is signed in: that is no pass for a.
func TestAgyQuotaUnreadableAccountIsChecked(t *testing.T) {
	for _, over := range []string{"another account passed", "another fault"} {
		t.Run(over, func(t *testing.T) {
			n := newAgyNode(t, "a")
			n.exhausted["a/"+agyMain] = true
			n.lists("a's", "a", agyMain, time.Now().Add(-time.Hour))
			n.check(agyMain)
			n.picks("no quota", "dev", "fast")
			n.later()
			if over == "another fault" {
				n.s.RecordHealth(t.Context(), "server", "agy", HealthResult{Err: "not logged in", NotLoggedIn: true, Kind: ErrKindNotLoggedIn, Agent: "agy", Source: HealthSourceCheck})
				n.check(agyOther)
			} else {
				n.signIn("b")
				n.s.InvalidateLauncherListCache("server")
				n.picks("b has quota", "dev", "agy", agyMain)
			}
			n.later()
			n.signIn("a")
			n.unlisted = true
			n.s.InvalidateLauncherListCache("server")
			n.picks("signed in to a again", "dev", "fast", agyMain)
		})
	}
}

// A task goes on by itself only when the account it goes on as passed.
func TestAgyQuotaRecoveryIsTheAccountsOwn(t *testing.T) {
	recovered := func(n *agyNode) bool {
		t.Helper()
		recs, _ := n.s.QuotaLimitSnapshot(n.t.Context())
		sess := n.turns[0]
		return slices.ContainsFunc(recs, func(h LauncherHealth) bool { return n.s.QuotaRecoveredForSession(n.t.Context(), h, sess, true) })
	}
	relist := func(n *agyNode, account string) {
		n.signIn(account)
		n.s.InvalidateLauncherListCache("server")
		n.s.LaunchersHere(n.t.Context(), "server")
	}
	t.Run("checked", func(t *testing.T) {
		n := newAgyNode(t, "a")
		n.exhausted["a/"+agyMain] = true
		n.lists("a's", "a", agyMain, time.Now().Add(-time.Hour))
		n.check(agyMain)
		if recovered(n) {
			t.Fatal("a has no quota")
		}
		relist(n, "b")
		n.restamp()
		n.later()
		n.check(agyMain)
		if !recovered(n) {
			t.Fatal("b passed, and the task would go on as b")
		}
		for _, stamp := range []string{"b", "a", ""} { // the node may not have listed it again yet
			relist(n, "a")
			n.turns[0].SetQuotaScope(agyScope(stamp))
			if recovered(n) {
				t.Fatalf("b's pass counts for a, the turn stamped %q", stamp)
			}
		}
		n.restart()
		relist(n, "a")
		if recovered(n) {
			t.Fatal("b's pass counts for a after a restart")
		}
	})
	t.Run("recorded before there were proofs", func(t *testing.T) {
		n := newAgyNode(t, "a")
		relist(n, "a")
		sess := n.lists("a's", "a", agyMain, time.Now().Add(-time.Hour))
		old := LauncherHealth{Machine: "server", Launcher: "agy", Agent: "agy", Model: agyMain, State: HealthOK, CheckedAt: time.Now(), QuotaScope: agyScope("b"),
			ModelSucceededAt: map[string]time.Time{"model:" + agyMain: time.Now()}}
		if n.s.QuotaRecoveredForSession(t.Context(), old, sess, true) {
			t.Fatal("b's pass counts for a because it is later")
		}
		old.QuotaScope = agyScope("a")
		if !n.s.QuotaRecoveredForSession(t.Context(), old, sess, true) {
			t.Fatal("a's own pass does not count")
		}
	})
}

func TestAgyQuotaStartChecksWhatItNeedsOnce(t *testing.T) {
	unclear := func(t *testing.T) *agyNode {
		n := newAgyNode(t, "b")
		n.lists("main", "a", agyMain, time.Now().Add(-time.Hour))
		n.lists("other", "a", agyOther, time.Now().Add(-time.Hour))
		return n
	}
	t.Run("the model it runs", func(t *testing.T) {
		n := unclear(t)
		n.picks("an earlier candidate is usable", "later", "fast")
		n.picks("first candidate", "other", "agy", agyOther)
		n.picks("the default", "default", "agy", agyMain)
	})
	t.Run("no answer", func(t *testing.T) {
		n := unclear(t)
		n.down = true
		p := n.picks("the check fails", "dev", "fast", agyMain)
		if !strings.Contains(p.Checks[0].Reason, "待验证") {
			t.Fatalf("the reason does not say unverified: %q", p.Checks[0].Reason)
		}
		n.picks("too soon for another check", "dev", "fast")
		if err := n.s.ModelQuotaRefusal(t.Context(), "server", "agy", agyMain); err == nil || !strings.Contains(err.Error(), "待验证") {
			t.Fatalf("an explicit start that could not be verified: %v", err)
		}
		n.checked()
		n.down = false
		n.later()
		n.picks("the check answers", "dev", "agy", agyMain)
	})
	t.Run("one model under two names", func(t *testing.T) {
		n := unclear(t)
		n.down = true
		n.s.CacheLauncherModelRows(t.Context(), "server", "agy", []proto.AgentModel{{ID: agyMain, Default: true, Aliases: []string{agyMain + "-001"}}})
		for _, model := range []string{agyMain + "-001", agyMain, ""} {
			if err := n.s.ModelQuotaRefusal(t.Context(), "server", "agy", model); err == nil {
				t.Fatalf("a start with model %q that could not be verified", model)
			}
		}
		n.picks("the tier's name for it", "dev", "fast", agyMain)
	})
	t.Run("another model answers", func(t *testing.T) {
		n := unclear(t)
		n.h.answerNode(assistantwire.DeviceLaunchersCheck, func(string, json.RawMessage) (any, error) {
			return proto.LauncherCheck{OK: true, Agent: "agy", Model: agyOther, QuotaScope: agyScope("b")}, nil
		})
		n.picks("not the model asked for", "dev", "fast")
	})
	t.Run("the check fails under another name", func(t *testing.T) {
		n := unclear(t)
		n.s.CacheLauncherModelRows(t.Context(), "server", "agy", []proto.AgentModel{{ID: agyMain, Default: true, Aliases: []string{agyMain + "-001"}}})
		n.h.answerNode(assistantwire.DeviceLaunchersCheck, func(string, json.RawMessage) (any, error) {
			return proto.LauncherCheck{Agent: "agy", Model: agyMain + "-001", Error: "Individual quota reached. Resets in 3h.", QuotaScope: agyScope("b")}, nil
		})
		if p := n.picks("checked: no quota", "dev", "fast"); strings.Contains(p.Checks[0].Reason, "待验证") {
			t.Fatalf("a checked limit is called unverified: %q", p.Checks[0].Reason)
		}
	})
	t.Run("the check passes under another name", func(t *testing.T) {
		n := unclear(t)
		n.s.CacheLauncherModelRows(t.Context(), "server", "agy", []proto.AgentModel{{ID: agyMain, Default: true, Aliases: []string{agyMain + "-001"}}})
		n.h.answerNode(assistantwire.DeviceLaunchersCheck, func(string, json.RawMessage) (any, error) {
			return proto.LauncherCheck{OK: true, Agent: "agy", Model: agyMain + "-001", QuotaScope: agyScope("b")}, nil
		})
		n.picks("checked", "dev", "agy")
		n.h.answerNode(assistantwire.DeviceLaunchersCheck, func(string, json.RawMessage) (any, error) {
			return nil, errors.New("checked again")
		})
		n.picks("already checked", "dev", "agy")
	})
	for _, settled := range []bool{true, false} {
		t.Run(fmt.Sprintf("the model fails meanwhile, told %v", settled), func(t *testing.T) {
			for _, start := range []func(*agyNode){
				func(n *agyNode) { n.picks("a tier pick", "dev", "fast", agyMain) },
				func(n *agyNode) {
					if err := n.s.ModelQuotaRefusal(t.Context(), "server", "agy", agyMain); err == nil || !slices.Equal(n.checked(), []string{agyMain}) {
						t.Fatalf("an explicit start: %v", err)
					}
				},
			} {
				n := unclear(t)
				n.meanwhile = func() {
					sess := n.lists("meanwhile", "b", agyMain, time.Now())
					if settled {
						n.s.LauncherLimitTurnSettled(t.Context(), "server", sess.SessionID)
					}
				}
				start(n)
				n.picks("the failure stands", "dev", "fast")
				n.check(agyMain)
				n.picks("checked again", "dev", "agy")
			}
		})
	}
	t.Run("starts at once", func(t *testing.T) {
		n := unclear(t)
		n.picks("the launcher list is read", "later", "fast")
		n.block = make(chan struct{})
		var wg sync.WaitGroup
		got := make([]string, 8)
		for i := range got {
			wg.Go(func() {
				if p, err := n.s.PickTierCandidate(t.Context(), "dev", TierFacts{Machine: "server"}); err == nil {
					got[i] = p.Tier.Launcher
				}
			})
		}
		n.waitJoined(len(got) - 1)
		close(n.block)
		wg.Wait()
		if checks := n.checked(); !slices.Equal(checks, []string{agyMain}) || slices.ContainsFunc(got, func(l string) bool { return l != "agy" }) {
			t.Fatalf("checked %v, starts ran on %v", checks, got)
		}
	})
}
