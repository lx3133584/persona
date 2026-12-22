package autopull

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/usagelimit"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// QuotaTarget identifies one concrete (machine, launcher, model) candidate checked against a QuotaSnapshot.
type QuotaTarget struct {
	machine    string
	launcher   string
	channel    string
	scope      string
	model      string
	aliases    []string
	multiModel bool
}

// NewQuotaTarget constructs an encapsulated QuotaTarget for deterministic quota evaluation.
func NewQuotaTarget(machine, launcher, channel, scope, model string, aliases []string, multiModel bool) QuotaTarget {
	return QuotaTarget{
		machine:    strings.TrimSpace(machine),
		launcher:   strings.TrimSpace(launcher),
		channel:    strings.TrimSpace(channel),
		scope:      strings.TrimSpace(proto.AgyAccountScope(strings.TrimSpace(launcher), strings.TrimSpace(scope))),
		model:      cleanQuotaModel(model),
		aliases:    slices.Clone(aliases),
		multiModel: multiModel,
	}
}

type quotaEntry struct {
	machine     string
	launcher    string
	channel     string
	scope       string
	model       string
	family      string
	vendor      string
	modelScoped bool
	multiModel  bool
	agy         bool
	resetAt     time.Time
}

type cachedChannelMeta struct {
	channel    string
	kind       proto.ChannelKind
	multiModel bool
}

type cachedTargetMeta struct {
	scope    string
	defModel string
}

// QuotaSnapshot holds normalized active usage-limit evidence collected once per sweep or self-check at now.
type QuotaSnapshot struct {
	now        time.Time
	canonical  func(string) string
	entries    []quotaEntry
	chCache    map[[3]string]cachedChannelMeta
	tgtCache   map[[2]string]cachedTargetMeta
	aliasCache map[[3]string][]string
}

// NewQuotaSnapshot creates an empty QuotaSnapshot anchored at explicit timestamp now.
func NewQuotaSnapshot(now time.Time, canonical func(string) string) *QuotaSnapshot {
	return &QuotaSnapshot{now: now, canonical: canonical}
}

// Empty reports whether no active quota limits were recorded in this snapshot.
func (s *QuotaSnapshot) Empty() bool { return s == nil || len(s.entries) == 0 }

// CachedChannel memoizes resolved channel metadata for (machine, launcher, agent) within this snapshot.
func (s *QuotaSnapshot) CachedChannel(machine, launcher, agent string, load func() (string, proto.ChannelKind, bool)) (string, proto.ChannelKind, bool) {
	if s == nil {
		return load()
	}
	k := [3]string{machine, launcher, agent}
	if v, ok := s.chCache[k]; ok {
		return v.channel, v.kind, v.multiModel
	}
	ch, kind, mm := load()
	if s.chCache == nil {
		s.chCache = make(map[[3]string]cachedChannelMeta)
	}
	s.chCache[k] = cachedChannelMeta{channel: ch, kind: kind, multiModel: mm}
	return ch, kind, mm
}

// CachedTarget memoizes resolved (scope, defaultModel) for (machine, launcher) within this snapshot.
func (s *QuotaSnapshot) CachedTarget(machine, launcher string, load func() (string, string)) (string, string) {
	if s == nil {
		return load()
	}
	k := [2]string{machine, launcher}
	if v, ok := s.tgtCache[k]; ok {
		return v.scope, v.defModel
	}
	scope, def := load()
	if s.tgtCache == nil {
		s.tgtCache = make(map[[2]string]cachedTargetMeta)
	}
	s.tgtCache[k] = cachedTargetMeta{scope: scope, defModel: def}
	return scope, def
}

// CachedAliases memoizes model aliases for (machine, launcher, model) within this snapshot.
func (s *QuotaSnapshot) CachedAliases(machine, launcher, model string, load func() []string) []string {
	if s == nil {
		return load()
	}
	k := [3]string{machine, launcher, model}
	if v, ok := s.aliasCache[k]; ok {
		return v
	}
	v := load()
	if s.aliasCache == nil {
		s.aliasCache = make(map[[3]string][]string)
	}
	s.aliasCache[k] = v
	return v
}

func (s *QuotaSnapshot) canon(machine string) string {
	m := strings.TrimSpace(machine)
	if m == "" || s.canonical == nil {
		return m
	}
	if c := strings.TrimSpace(s.canonical(m)); c != "" {
		return c
	}
	return m
}

func (s *QuotaSnapshot) validReset(reset *time.Time, recordedAt time.Time) (time.Time, bool) {
	if reset == nil || reset.IsZero() {
		return time.Time{}, false
	}
	if !reset.After(s.now) {
		return time.Time{}, false
	}
	if reset.Sub(s.now) <= HealthLimitMax && (recordedAt.IsZero() || reset.Sub(recordedAt) <= HealthLimitMax) {
		return reset.UTC(), true
	}
	return time.Time{}, false
}

// AddSession adds active usage-limit evidence from one listed session without consulting time.Now.
func (s *QuotaSnapshot) AddSession(canonMachine string, sess proto.Session, channel string, multiModel bool, aliases ...string) {
	if s == nil || sess.Archived || sess.IsDeleted() || sess.Status == proto.StatusWorking || sess.TurnErrorKind != proto.TurnErrorUsageLimit {
		return
	}
	reset := sess.TurnErrorResetsAt
	if reset == nil && sess.Work != nil && !sess.Work.ResetsAt.IsZero() {
		r := sess.Work.ResetsAt
		reset = &r
	}
	var resetAt time.Time
	if reset != nil {
		if !reset.After(s.now) {
			return
		}
		if rAt, ok := s.validReset(reset, sess.UpdatedAt); ok {
			resetAt = rAt
		} else if !WithinRecentWindow(sess.UpdatedAt, s.now, UsageLimitWindow) {
			return
		}
	} else if !WithinRecentWindow(sess.UpdatedAt, s.now, UsageLimitWindow) {
		return
	}

	launcher := strings.TrimSpace(sess.Launcher)
	agy := sess.Agent == "agy" || proto.IsAgyAccountLauncher(launcher)
	isMulti := multiModel || agy
	entry := quotaEntry{machine: s.canon(cmp.Or(canonMachine, sess.MachineID)), launcher: launcher,
		channel: strings.TrimSpace(channel), scope: strings.TrimSpace(proto.AgyAccountScope(launcher, sess.QuotaScope())),
		multiModel: isMulti, agy: agy, resetAt: resetAt}
	if agy {
		entry.model = SessionModel(sess)
		if entry.model == "" {
			return
		}
		entry.modelScoped = true
	} else {
		attr := usagelimit.AttributeSessionQuota(&sess, multiModel, aliases...)
		if len(attr.Families()) > 0 {
			for _, family := range attr.Families() {
				row := entry
				row.family, row.modelScoped = family, true
				s.entries = append(s.entries, row)
			}
			return
		}
		entry.model, entry.modelScoped, entry.vendor = attr.Model(), attr.Model() != "", attr.Vendor()
		if isMulti && entry.model == "" && entry.vendor == "" && !usagelimit.ConfirmedUsageLimitText(sess.TurnError) {
			return
		}
	}
	s.entries = append(s.entries, entry)
}

// AddHealth adds active usage-limit evidence from one persisted or in-memory launcher health record.
func (s *QuotaSnapshot) AddHealth(
	machine, launcher, channel string,
	channelKind proto.ChannelKind,
	agent, state, kind, model, scope, errText string,
	limitModels []string,
	resetsAt *time.Time,
	limitResets map[string]time.Time,
	checkedAt time.Time,
	multiModel bool,
) {
	if s == nil || kind != "usage_limit" || state == "" || state == "ok" || state == "not_logged_in" {
		return
	}
	l := strings.TrimSpace(launcher)
	ch := strings.TrimSpace(channel)
	sc := strings.TrimSpace(proto.AgyAccountScope(l, strings.TrimSpace(scope)))
	cm := s.canon(machine)
	cleanM := cleanQuotaModel(model)
	agy := agent == "agy" || proto.IsAgyAccountLauncher(l)

	if agy {
		added := false
		for _, lm := range limitModels {
			low := strings.ToLower(strings.TrimSpace(lm))
			id, ok := strings.CutPrefix(low, "model:")
			if !ok || id == "" {
				continue
			}
			rAt, active := s.resolveModelLimitReset(lm, low, resetsAt, limitResets, checkedAt)
			if !active {
				continue
			}
			s.entries = append(s.entries, quotaEntry{
				machine: cm, launcher: l, channel: ch, scope: sc,
				model: id, modelScoped: true, multiModel: true, agy: true, resetAt: rAt,
			})
			added = true
		}
		if !added && cleanM != "" && HealthUsageLimited(resetsAt, limitResets, checkedAt, s.now) {
			rAt := s.aggregateHealthReset(resetsAt, limitResets, checkedAt)
			s.entries = append(s.entries, quotaEntry{
				machine: cm, launcher: l, channel: ch, scope: sc,
				model: cleanM, modelScoped: true, multiModel: true, agy: true, resetAt: rAt,
			})
		}
		return
	}

	if !HealthUsageLimited(resetsAt, limitResets, checkedAt, s.now) {
		return
	}
	if len(limitModels) > 0 {
		for _, lm := range limitModels {
			low := strings.ToLower(strings.TrimSpace(lm))
			rAt, active := s.resolveModelLimitReset(lm, low, resetsAt, limitResets, checkedAt)
			if !active {
				continue
			}
			if v, ok := strings.CutPrefix(low, "vendor:"); ok && v != "" {
				entry := quotaEntry{
					machine: cm, launcher: l, channel: ch, scope: sc,
					modelScoped: false, multiModel: multiModel, resetAt: rAt,
				}
				if v != "*" {
					entry.vendor = v
				}
				s.entries = append(s.entries, entry)
			} else if id, ok := strings.CutPrefix(low, "model:"); ok && id != "" {
				s.entries = append(s.entries, quotaEntry{
					machine: cm, launcher: l, channel: ch, scope: sc,
					model: id, modelScoped: true, multiModel: multiModel, resetAt: rAt,
				})
			} else if low == "opus" || low == "sonnet" || low == "haiku" {
				s.entries = append(s.entries, quotaEntry{
					machine: cm, launcher: l, channel: ch, scope: sc,
					family: low, modelScoped: true, multiModel: multiModel, resetAt: rAt,
				})
			}
		}
		return
	}

	aggReset := s.aggregateHealthReset(resetsAt, limitResets, checkedAt)
	if !assistantwire.GatewayQuotaText(errText) {
		if fams := usagelimit.LimitFamilies(errText); len(fams) > 0 {
			for _, f := range fams {
				s.entries = append(s.entries, quotaEntry{
					machine: cm, launcher: l, channel: ch, scope: sc,
					family: f, modelScoped: true, multiModel: multiModel, resetAt: aggReset,
				})
			}
			return
		}
	}
	nativeAccount := assistantwire.NativeAccountUsageLimitText(errText)
	if (multiModel || assistantwire.GatewayQuotaText(errText)) && !nativeAccount {
		if cleanM != "" {
			s.entries = append(s.entries, quotaEntry{
				machine: cm, launcher: l, channel: ch, scope: sc,
				model: cleanM, modelScoped: true, multiModel: multiModel, resetAt: aggReset,
			})
			return
		}
		if multiModel {
			v := usagelimit.LimitSourceVendor("", "", errText, nil)
			if v != "" || usagelimit.ConfirmedUsageLimitText(errText) {
				s.entries = append(s.entries, quotaEntry{
					machine: cm, launcher: l, channel: ch, scope: sc,
					vendor: v, multiModel: true, resetAt: aggReset,
				})
			}
			return
		}
	}
	vendor := ""
	if multiModel {
		vendor = usagelimit.LimitSourceVendor(cleanM, sc, errText, nil)
	}
	s.entries = append(s.entries, quotaEntry{
		machine: cm, launcher: l, channel: ch, scope: sc,
		vendor: vendor, modelScoped: false, multiModel: multiModel, resetAt: aggReset,
	})
}

func (s *QuotaSnapshot) resolveModelLimitReset(raw, low string, resetsAt *time.Time, limitResets map[string]time.Time, checkedAt time.Time) (time.Time, bool) {
	if lr, ok := limitResets[raw]; ok {
		if !lr.After(s.now) {
			return time.Time{}, false
		}
		if rAt, valid := s.validReset(&lr, checkedAt); valid {
			return rAt, true
		}
		return time.Time{}, WithinRecentWindow(checkedAt, s.now, UsageLimitWindow)
	}
	if low != raw {
		if lr, ok := limitResets[low]; ok {
			if !lr.After(s.now) {
				return time.Time{}, false
			}
			if rAt, valid := s.validReset(&lr, checkedAt); valid {
				return rAt, true
			}
			return time.Time{}, WithinRecentWindow(checkedAt, s.now, UsageLimitWindow)
		}
	}
	if resetsAt != nil {
		if !resetsAt.After(s.now) {
			return time.Time{}, false
		}
		if rAt, valid := s.validReset(resetsAt, checkedAt); valid {
			return rAt, true
		}
		return time.Time{}, WithinRecentWindow(checkedAt, s.now, UsageLimitWindow)
	}
	return time.Time{}, WithinRecentWindow(checkedAt, s.now, UsageLimitWindow)
}

func (s *QuotaSnapshot) aggregateHealthReset(resetsAt *time.Time, limitResets map[string]time.Time, checkedAt time.Time) time.Time {
	if rAt, ok := s.validReset(resetsAt, checkedAt); ok {
		return rAt
	}
	var latest time.Time
	for _, lr := range limitResets {
		cp := lr
		if rAt, ok := s.validReset(&cp, checkedAt); ok && rAt.After(latest) {
			latest = rAt
		}
	}
	return latest
}

// AddAccountLimit adds one active, unrecovered account quota limit entry.
func (s *QuotaSnapshot) AddAccountLimit(
	machine, launcher, fallbackLauncher, channel, scope, model, errText string,
	multiModel bool,
	reset, recordedAt time.Time,
	recovered bool,
	explicitVendor ...string,
) {
	if s == nil || recovered || !AccountQuotaActive(reset, recordedAt, s.now) {
		return
	}
	l := cmp.Or(strings.TrimSpace(launcher), strings.TrimSpace(fallbackLauncher))
	agy := proto.IsAgyAccountLauncher(l)
	isMulti := multiModel || agy
	cleanM := cleanQuotaModel(model)
	sc := strings.TrimSpace(proto.AgyAccountScope(l, strings.TrimSpace(scope)))
	vendor, family := "", ""
	if len(explicitVendor) > 0 {
		vendor = strings.ToLower(strings.TrimSpace(explicitVendor[0]))
	}
	if len(explicitVendor) > 1 {
		family = strings.ToLower(strings.TrimSpace(explicitVendor[1]))
	}
	var resetAt time.Time
	if rAt, ok := s.validReset(&reset, recordedAt); ok {
		resetAt = rAt
	}
	if !agy && cleanM == "" {
		fams := usagelimit.LimitFamilies(errText)
		if family != "" {
			fams = []string{family}
		}
		if len(fams) > 0 {
			for _, f := range fams {
				s.entries = append(s.entries, quotaEntry{
					machine: s.canon(machine), launcher: l, channel: strings.TrimSpace(channel), scope: sc,
					family: f, modelScoped: true, multiModel: isMulti, resetAt: resetAt,
				})
			}
			return
		}
	}
	if isMulti && cleanM == "" {
		vendor = usagelimit.AccountLimitVendor(vendor, sc, errText)
		if vendor == "" && !usagelimit.IsNativeAccountUsageLimitText(errText) && !usagelimit.ConfirmedUsageLimitText(errText) {
			return
		}
	}
	s.entries = append(s.entries, quotaEntry{
		machine:     s.canon(machine),
		launcher:    l,
		channel:     strings.TrimSpace(channel),
		scope:       sc,
		model:       cleanM,
		vendor:      vendor,
		modelScoped: cleanM != "",
		multiModel:  isMulti,
		agy:         agy,
		resetAt:     resetAt,
	})
}

// Check reports whether target is blocked by any entry in s, returning a secret-free diagnostic detail.
// When multiple entries block target, the entry with the latest future reset time is returned.
func (s *QuotaSnapshot) Check(target QuotaTarget) (bool, *assistantwire.SelfCheckAutopullQuotaLimitDetail) {
	if s == nil || len(s.entries) == 0 || (target.launcher == "" && target.channel == "" && target.scope == "") {
		return false, nil
	}
	targetMachine := s.canon(target.machine)
	var best *assistantwire.SelfCheckAutopullQuotaLimitDetail
	for _, entry := range s.entries {
		if entry.machine != "" && targetMachine != "" && entry.machine != targetMachine {
			continue
		}
		if !entryMatchesLauncher(entry, target) {
			continue
		}
		if !entryMatchesModel(entry, target) {
			continue
		}
		detail := &assistantwire.SelfCheckAutopullQuotaLimitDetail{
			Launcher: cmp.Or(entry.launcher, target.launcher),
			Model:    cmp.Or(entry.model, entry.family),
			ResetAt:  entry.resetAt,
		}
		if best == nil || (!detail.ResetAt.IsZero() && (best.ResetAt.IsZero() || detail.ResetAt.After(best.ResetAt))) {
			best = detail
		}
	}
	if best == nil {
		return false, nil
	}
	return true, best
}

// CheckCandidates reports whether every candidate in targets is blocked.
// If any candidate is unblocked it returns (false, nil); otherwise it returns the earliest-recovering detail.
func (s *QuotaSnapshot) CheckCandidates(targets []QuotaTarget) (bool, *assistantwire.SelfCheckAutopullQuotaLimitDetail) {
	if s == nil || len(targets) == 0 || len(s.entries) == 0 {
		return false, nil
	}
	var earliest *assistantwire.SelfCheckAutopullQuotaLimitDetail
	for _, t := range targets {
		blocked, detail := s.Check(t)
		if !blocked {
			return false, nil
		}
		earliest = PickEarliestQuotaDetail(earliest, detail)
	}
	return earliest != nil, earliest
}

func entryMatchesLauncher(entry quotaEntry, target QuotaTarget) bool {
	if proto.IsAgyAccountLauncher(entry.launcher) || proto.IsAgyAccountLauncher(target.launcher) {
		if entry.scope != "" && target.scope != "" {
			return entry.scope == target.scope
		}
		return entry.launcher == target.launcher
	}
	if entry.multiModel != target.multiModel {
		return false
	}
	if entry.multiModel {
		sameLauncher := entry.launcher != "" && entry.launcher == target.launcher
		sameChannel := entry.channel != "" && entry.channel == target.channel
		if !sameLauncher && !sameChannel {
			return false
		}
		if entry.scope != "" && target.scope != "" {
			return entry.scope == target.scope
		}
		return true
	}
	if entry.scope != "" && target.scope != "" {
		return entry.scope == target.scope
	}
	if entry.launcher != "" && entry.launcher == target.launcher {
		return true
	}
	return entry.channel != "" && entry.channel == target.channel
}

func entryMatchesModel(entry quotaEntry, target QuotaTarget) bool {
	if !entry.modelScoped {
		if entry.multiModel && entry.vendor != "" {
			return usagelimit.VendorBlocksTarget(entry.vendor, target.model, target.aliases)
		}
		return true
	}
	if entry.model != "" {
		if entry.agy || proto.IsAgyAccountLauncher(target.launcher) {
			return usagelimit.MatchesModelAliases(entry.model, target.model, target.aliases)
		}
		return usagelimit.LimitEntryBlocksTarget("model:"+entry.model, target.model, target.aliases)
	}
	if entry.family != "" {
		return usagelimit.LimitEntryBlocksTarget(entry.family, target.model, target.aliases)
	}
	return false
}

func cleanQuotaModel(raw string) string { return usagelimit.CleanModel(raw) }

// SessionModel returns the normalized model attributed to sess, ignoring bracketed placeholders
// such as "<synthetic>" and falling back to RequestedModel.
func SessionModel(sess proto.Session) string { return usagelimit.SessionModel(&sess) }

// CloneQuotaDetail returns a defensive shallow copy of d, or nil when d is nil.
func CloneQuotaDetail(d *assistantwire.SelfCheckAutopullQuotaLimitDetail) *assistantwire.SelfCheckAutopullQuotaLimitDetail {
	if d == nil {
		return nil
	}
	cp := *d
	return &cp
}

// PickEarliestQuotaDetail returns whichever of cur and cand has the earlier non-zero ResetAt,
// falling back to whichever is non-nil (preferring cur on ties).
func PickEarliestQuotaDetail(cur, cand *assistantwire.SelfCheckAutopullQuotaLimitDetail) *assistantwire.SelfCheckAutopullQuotaLimitDetail {
	if cand == nil {
		return cur
	}
	if cur == nil {
		return CloneQuotaDetail(cand)
	}
	if !cand.ResetAt.IsZero() && (cur.ResetAt.IsZero() || cand.ResetAt.Before(cur.ResetAt)) {
		return CloneQuotaDetail(cand)
	}
	return cur
}

// ResolveOverallOutcome selects the sweep-level outcome from wake counts, first skip reason,
// and whether at least one direction was actively blocked by quota.
func ResolveOverallOutcome(woken, replenishWoken int, firstSkip assistantwire.SelfCheckAutopullOutcome, hasQuota bool) assistantwire.SelfCheckAutopullOutcome {
	switch {
	case woken > 0 && replenishWoken == woken:
		return assistantwire.SelfCheckAutopullReplenishWoken
	case woken > 0:
		return assistantwire.SelfCheckAutopullWoken
	case hasQuota && (firstSkip == "" ||
		firstSkip == assistantwire.SelfCheckAutopullNoReadyTodos ||
		firstSkip == assistantwire.SelfCheckAutopullCooldown ||
		firstSkip == assistantwire.SelfCheckAutopullAllRestOrExternal ||
		firstSkip == assistantwire.SelfCheckAutopullNoBoundRepo ||
		firstSkip == assistantwire.SelfCheckAutopullQualityBackoff ||
		firstSkip == assistantwire.SelfCheckAutopullPendingDecision):
		return assistantwire.SelfCheckAutopullQuotaLimit
	case firstSkip != "":
		return firstSkip
	default:
		return assistantwire.SelfCheckAutopullNoReadyTodos
	}
}

// SweepTracker accumulates per-direction skip, wake, and quota-limit outcomes during one sweep tick.
type SweepTracker struct {
	woken          int
	replenishWoken int
	dirOutcomes    map[string]assistantwire.SelfCheckAutopullOutcome
	firstSkip      assistantwire.SelfCheckAutopullOutcome
	quotaDetail    *assistantwire.SelfCheckAutopullQuotaLimitDetail
	hasQuota       bool
}

// NewSweepTracker creates a SweepTracker pre-sized for dirCount directions.
func NewSweepTracker(dirCount int) *SweepTracker {
	return &SweepTracker{dirOutcomes: make(map[string]assistantwire.SelfCheckAutopullOutcome, dirCount)}
}

// Woken returns the total number of directions woken during this sweep.
func (t *SweepTracker) Woken() int { return t.woken }

// ReplenishWoken returns the number of directions woken for replenishment during this sweep.
func (t *SweepTracker) ReplenishWoken() int { return t.replenishWoken }

// RecordSkip records a non-wake outcome for dirID, preserving the earliest skip reason.
func (t *SweepTracker) RecordSkip(dirID string, outcome assistantwire.SelfCheckAutopullOutcome) {
	t.dirOutcomes[dirID] = outcome
	if t.firstSkip == "" {
		t.firstSkip = outcome
	}
}

// RecordQuota records a quota-limit skip for dirID along with its earliest-recovering detail.
func (t *SweepTracker) RecordQuota(dirID string, detail *assistantwire.SelfCheckAutopullQuotaLimitDetail) {
	t.hasQuota = true
	t.quotaDetail = PickEarliestQuotaDetail(t.quotaDetail, detail)
	t.RecordSkip(dirID, assistantwire.SelfCheckAutopullQuotaLimit)
}

// RecordWake records a regular or replenishment wake for dirID.
func (t *SweepTracker) RecordWake(dirID string, replenish bool) {
	t.woken++
	if replenish {
		t.replenishWoken++
		t.dirOutcomes[dirID] = assistantwire.SelfCheckAutopullReplenishWoken
		return
	}
	t.dirOutcomes[dirID] = assistantwire.SelfCheckAutopullWoken
}

// Finish persists the resolved sweep outcome and optional quota-limit detail into book and returns Woken().
func (t *SweepTracker) Finish(book *Book, now time.Time) int {
	overall := ResolveOverallOutcome(t.woken, t.replenishWoken, t.firstSkip, t.hasQuota)
	book.RecordSweepWithQuota(now, overall, t.dirOutcomes, t.quotaDetail)
	return t.woken
}
