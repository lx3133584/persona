package models

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// A failed AGY turn says that a model may have no quota, not who the launcher runs as: the node stamps its rows with
// whoever is signed in when it lists them, by its own clock, and may list them late. So no time is compared here. The
// health record holds the failures and what live checks settled, by model; claimHealthRecheck is the one way to a check,
// and everything else only reads. What the record cannot tell counts as used up until a check of that model.

type readOnlyHealthKey struct{}

// WithReadOnlyHealth marks a preview, a catalog or a preflight: it reads the same verdicts as a start, but writes no
// record and checks nothing.
func WithReadOnlyHealth(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyHealthKey{}, true)
}

func isReadOnlyHealth(ctx context.Context) bool { return ctx.Value(readOnlyHealthKey{}) == true }

// agyProof is what is settled about one model of a launcher. It is kept with the records, so a restarted hub judges alike.
type agyProof struct {
	Account string    `json:"account,omitempty"` // whom the latest check ran as, "?" for no one now; before the first, whom the failed turn named
	Doubt   bool      `json:"doubt,omitempty"`   // a limit here is not that check's: it passed, or a turn's stamp is all there is
	Turns   []string  `json:"turns,omitempty"`   // the failed turns (agyTurn) taken into the record, the latest first
	Lifted  time.Time `json:"lifted,omitzero"`   // the reset of a limit that is off the record: until then others may have it
}

// agyTurn names the turn a session failed on: the session and that turn's time, which is only a name and may be missing.
func agyTurn(sess proto.Session) string {
	return sess.SessionID + "@" + sess.UpdatedAt.UTC().Format(time.RFC3339Nano)
}

func agyModelKey(model string) string { return "model:" + strings.ToLower(stripNUL(model)) }

// agyAccount is the account scope names, "" for none: a bare runtime scope (an older node's, a wrapper's) is a digest that
// names only the launcher.
func agyAccount(launcher, scope string) string {
	if scope = proto.AgyAccountScope(launcher, stripNUL(scope)); strings.HasPrefix(scope, "runtime:") && len(scope) == len(proto.RuntimeQuotaScope("agy", launcher)) {
		return ""
	}
	return scope
}

// agyKnows: turn says nothing new of model key.
func (r LauncherHealth) agyKnows(key, turn string) bool {
	return slices.Contains(r.agy[key].Turns, turn)
}

func (r *LauncherHealth) setAgyProof(key string, p agyProof) {
	proofs := map[string]agyProof{key: p}
	for k, v := range r.agy {
		if k != key {
			proofs[k] = v
		}
	}
	r.agy = proofs // a copy: views share the old one
}

// noteAgyTurn notes that r has the limit of the failed turn, which named account.
func (r *LauncherHealth) noteAgyTurn(key, account, turn string) bool {
	p, known := r.agy[key]
	if !known {
		_, succeeded := r.ModelSucceededAt[key] // by a hub that kept no proofs
		p.Account, p.Doubt = account, succeeded || account != ""
	}
	if r.agyKnows(key, turn) {
		return false
	}
	p.Turns = append([]string{turn}, p.Turns[:min(len(p.Turns), 499)]...) // more than a node lists
	r.setAgyProof(key, p)
	return true
}

// agyLifted is the Lifted of model key once its limit in r, if any, gives way.
func (r LauncherHealth) agyLifted(key string) time.Time {
	at := r.agy[key].Lifted
	if reset, limited := r.AgyModelQuota(strings.TrimPrefix(key, "model:")); limited {
		if reset = cmp.Or(reset, new(time.Now().UTC().Add(HealthStale))); reset.After(at) {
			at = *reset
		}
	}
	return at
}

// agyFailedSince: model key failed after a check that saw o began, so the failure stands whatever the check says.
func (r LauncherHealth) agyFailedSince(o LauncherHealth, key string) bool {
	return slices.ContainsFunc(r.agy[key].Turns, func(turn string) bool { return !o.agyKnows(key, turn) })
}

// agyTurns are launcher's failed turns on a usage limit that the node still lists.
func (c *Component) agyTurns(machine, launcher string) []proto.Session {
	turns, _ := c.host.NodeSessionsWhere(machine, func(s *proto.Session) bool {
		return s.Launcher == launcher && (s.Agent == "agy" || proto.IsAgyAccountLauncher(launcher)) && s.Model != "" &&
			s.TurnErrorKind == proto.TurnErrorUsageLimit && s.TurnError != "" && !s.Archived && !s.IsDeleted()
	})
	return turns
}

// agyHealth is launcher's record as it counts for who is signed in now, with the failed turns listed since. False: there
// is no AGY quota evidence, or another fault comes first. Outside read-only views those turns are recorded, so that the
// health rounds check them.
func (c *Component) agyHealth(ctx context.Context, machine, launcher string) (LauncherHealth, bool) {
	r, _ := c.LauncherHealth(ctx, machine, launcher)
	if r.Unusable() && r.Kind != ErrKindUsageLimit || r.Agent != "" && r.Agent != "agy" && !proto.IsAgyAccountLauncher(launcher) {
		return r, false
	}
	turns := c.agyTurns(machine, launcher)
	if len(turns) == 0 && len(r.agy) == 0 && !r.AgyQuota() {
		return r, false
	}
	current := agyAccount(launcher, c.LauncherQuotaScope(ctx, machine, launcher))
	for _, sess := range turns {
		key, lim := agyModelKey(sess.Model), c.host.LimitOfTurn(sess)
		if lim.TurnErrorKind != proto.TurnErrorUsageLimit || r.agyKnows(key, agyTurn(sess)) {
			continue
		}
		if !isReadOnlyHealth(ctx) {
			c.RecordLauncherSessionLimit(ctx, machine, sess)
			r, _ = c.LauncherHealth(ctx, machine, launcher)
			continue
		}
		v := sessionLimitHealth(machine, sess, lim)
		if r.AgyQuota() && r.State != HealthOK {
			FoldLimit(&r, []string{key}, v.ResetsAt)
		} else {
			v.LimitModels, v.agy, v.ModelSucceededAt = []string{key}, r.agy, r.ModelSucceededAt
			r = v
		}
		r.noteAgyTurn(key, agyAccount(launcher, sess.QuotaScope()), agyTurn(sess))
	}
	for key, p := range r.agy {
		_, limited := r.AgyModelQuota(strings.TrimPrefix(key, "model:"))
		if limited || p.Account == current || !time.Now().Before(p.Lifted) {
			continue
		}
		if !r.AgyQuota() || r.State == HealthOK {
			r.State, r.Kind, r.LimitModels, r.LimitResets, r.ResetsAt = HealthFailing, ErrKindUsageLimit, nil, nil, nil
		}
		FoldLimit(&r, []string{key}, &p.Lifted)
	}
	r.agyCurrent = current
	return r, true
}

// sessionLimitHealth is a record of the usage limit lim that sess's turn ended on.
func sessionLimitHealth(machine string, sess, lim proto.Session) LauncherHealth {
	return cleanHealth(LauncherHealth{Machine: machine, Launcher: sess.Launcher, Agent: sess.Agent, Model: sess.Model, QuotaScope: sess.QuotaScope(),
		State: HealthFailing, Kind: lim.TurnErrorKind, Error: lim.TurnError, CheckedAt: lim.UpdatedAt, Source: HealthSourceSession,
		ResetsAt: LimitResetOf(HealthResult{Err: lim.TurnError, ResetsAt: lim.TurnErrorResetsAt}, lim.UpdatedAt)})
}

// agyDoubt: only a check of the model tells whether its limit in a view of agyHealth holds for who is signed in now.
func (r LauncherHealth) agyDoubt(key string) bool {
	p, known := r.agy[key]
	return p.Doubt || p.Account != r.agyCurrent || !known && agyAccount(r.Launcher, r.QuotaScope) != ""
}

// agyLimited is r narrowed to the limit on one of a model's names; unverified only when no name's limit is certain.
func (r LauncherHealth) agyLimited(names ...string) (LauncherHealth, bool) {
	out, found := r, false
	for _, name := range names {
		reset, blocked := r.AgyModelQuota(name)
		if doubt := r.agyDoubt(agyModelKey(name)); blocked && (!found || !doubt) {
			out.Model, out.ResetsAt, out.unverified, found = strings.ToLower(name), reset, doubt, true
		}
	}
	return out, found
}

// agyConfirmWait bounds how long a start waits for its checks. A check goes on after that, and its result is kept.
const agyConfirmWait = 30 * time.Second

// confirmAgyModel has model checked for a start about to use it. The result is in the record: judge again.
func (c *Component) confirmAgyModel(ctx context.Context, machine, launcher, model string) {
	rc, run, _ := c.claimHealthRecheck(ctx, machine, launcher, model, HealthRecheckThrottle, nil)
	if rc == nil {
		return
	}
	if run {
		go c.runHealthRecheck(context.WithoutCancel(ctx), machine, launcher, rc, true, nil)
	}
	wait, cancel := context.WithTimeout(ctx, agyConfirmWait)
	defer cancel()
	select {
	case <-rc.done:
	case <-wait.Done():
	}
}

// modelQuotaUnavailableNow is modelQuotaUnavailable for a start about to use model, by who is signed in now: where the
// evidence cannot tell, the model is checked first.
func (c *Component) modelQuotaUnavailableNow(ctx context.Context, machine, launcher, model string, allowFetch bool) (LauncherHealth, bool) {
	h, blocked := c.modelQuotaUnavailable(ctx, machine, launcher, model, allowFetch)
	if blocked && h.AgyQuota() {
		c.LaunchersHere(ctx, machine)
		h, blocked = c.modelQuotaUnavailable(ctx, machine, launcher, model, allowFetch)
	}
	if h.unverified && !isReadOnlyHealth(ctx) {
		c.confirmAgyModel(ctx, machine, launcher, h.Model) // the limit's name for it, whichever the start has
		if h, blocked = c.modelQuotaUnavailable(ctx, machine, launcher, model, allowFetch); h.unverified {
			h.Error = i18n.T(c.host.Lang(ctx), "assistant-start.model_quota_unverified", i18n.Args{"model": i18n.Verbatim(cmp.Or(model, h.Model))})
		}
	}
	return h, blocked
}

// checkForStart is CheckQuota for a start. first: no candidate before this one can be used, so a model in doubt is checked.
func (a *launcherAvailability) checkForStart(ctx context.Context, launcher, model string, first bool) launcherAvailabilityResult {
	status := a.CheckQuota(ctx, launcher, model)
	if status.unverified == "" || !first || isReadOnlyHealth(ctx) {
		return status
	}
	a.confirmBy = cmp.Or(a.confirmBy, time.Now().Add(agyConfirmWait)) // one wait for all the candidates
	wait, cancel := context.WithDeadline(ctx, a.confirmBy)
	defer cancel()
	a.s.confirmAgyModel(wait, a.machine, launcher, status.unverified)
	a.loaded = false
	return a.CheckQuota(ctx, launcher, model)
}
