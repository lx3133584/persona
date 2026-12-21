package devices

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/usagesource"
)

// Account-pool gateways as a source of subscription usage windows (#2595, docs/server/usage-windows.md "Account-pool gateways").
//
// A relay (an account-pool gateway) holds several agent accounts and already knows how much of each one's 5-hour and weekly
// allowance is used. The manager asks it, read-only, every few minutes (usagesource) and keeps the last answer of each
// source in memory; the sidebar's merge (usagewindows.go) puts those accounts next to the ones the machines read and
// shows an account both saw once. The key is only ever in the manager's manager.json (0600; its usage section, beside the
// extensions' sections, docs/operations/config.md "manager.json") and in the request's Authorization header:
// not in a log line, an error, an API answer, the bus or the database.

const (
	usagePollDefault = 5 // minutes
	usagePollMost    = 24 * 60
	usageSourcesMost = 8
	// A gateway's numbers move with the traffic it carries (it harvests them from what upstream attaches to
	// ordinary responses), so an idle account's sample is hours old and still the latest there is: faded only after
	// this, where the machines' own samples fade after usageHubStaleAfter.
	usageGatewayStaleAfter = 6 * time.Hour
	usageGatewayFetchMost  = 45 * time.Second // one source's whole read (its calls are 15 s each)
	usageGatewayTick       = 15 * time.Second // retry backoff for direct extension sources before their first read
	usageGatewayLoopTick   = 5 * time.Second  // how often the loop checks for sources due (supports 10-20s quota_hub polls)
)

// UsageConfig is manager.json's "usage".
type UsageConfig struct {
	// Enabled false: no gateway is asked at all (unset: asked). The machines' own windows are not affected.
	Enabled *bool `json:"enabled,omitempty"`
	// PollMinutes is how often each gateway is asked (default 5, at most a day).
	PollMinutes int                 `json:"poll_minutes,omitempty"`
	Sources     []UsageSourceConfig `json:"sources,omitempty"`
	// HiddenProviders are providers ("codex", "claude"…) the usage bars leave out (#11753). Display only: nodes and
	// gateways are still read and the scheduler's capacity view still counts them.
	HiddenProviders []string `json:"hidden_providers,omitempty"`
	// DisabledDirectSources lists stable direct extension usage source IDs (e.g. "extension:<ext>/<contrib>")
	// whose subscription-window polling is disabled while leaving their quota/1 budget cards and UI pages intact.
	DisabledDirectSources []string `json:"disabled_direct_sources,omitempty"`
}

// UsageSourceConfig is one gateway.
type UsageSourceConfig struct {
	ID string `json:"id"`
	// Name is what the sidebar calls the source ("Relay").
	Name string `json:"name"`
	// Type: relay | relay_key | generic | quota_hub | extension (usagesource; an older manager.json's earlier name of relay reads as relay).
	Type string `json:"type"`
	URL  string `json:"url"`
	// Extension and Launcher are for the extension type only (usagesource.TypeExtension): the extension that reads, by
	// id, and the launcher whose gateway it reads. URL and Key stay empty; the launcher has both.
	Extension string `json:"extension,omitempty"`
	Launcher  string `json:"launcher,omitempty"`
	// Key is the gateway's management key, for relay_key an ordinary API key of the gateway (a secret either way:
	// manager.json is 0600; no API answer or log ever has it).
	Key      string                       `json:"key,omitempty"`
	Enabled  *bool                        `json:"enabled,omitempty"`
	QuotaHub *usagesource.QuotaHubOptions `json:"quota_hub,omitempty"`
	direct   *DirectUsageSource
}

// DirectUsageSource is an installed contribution, separate from persisted manager settings.
type DirectUsageSource struct {
	extension    string
	contribution string
	name         string
	updatedAt    time.Time
}

// NewDirectUsageSource describes an installed direct usage contribution at a settings revision.
func NewDirectUsageSource(extension, contribution, name string, updatedAt time.Time) DirectUsageSource {
	return DirectUsageSource{extension: extension, contribution: contribution, name: name, updatedAt: updatedAt}
}

func (s DirectUsageSource) ID() string           { return "extension:" + s.extension + "/" + s.contribution }
func (s DirectUsageSource) Extension() string    { return s.extension }
func (s DirectUsageSource) Contribution() string { return s.contribution }
func (s DirectUsageSource) Name() string         { return s.name }
func (s DirectUsageSource) UpdatedAt() time.Time { return s.updatedAt }

// UnmarshalJSON reads a source as manager.json has it, older type names included (usagesource.StoredType): a section
// written before the relay type had its name keeps working, and the next edit of the source saves the new name.
func (s *UsageSourceConfig) UnmarshalJSON(b []byte) error {
	type plain UsageSourceConfig
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*s = UsageSourceConfig(p)
	s.Type = usagesource.StoredType(s.Type)
	return nil
}

func (c UsageConfig) on() bool       { return c.Enabled == nil || *c.Enabled }
func (s UsageSourceConfig) on() bool { return s.Enabled == nil || *s.Enabled }
func (c UsageConfig) directDisabled(id string) bool {
	return slices.Contains(c.DisabledDirectSources, id)
}
func (c UsageConfig) interval() time.Duration {
	m := c.PollMinutes
	if m <= 0 {
		m = usagePollDefault
	}
	return time.Duration(min(m, usagePollMost)) * time.Minute
}

func (s UsageSourceConfig) pollInterval(defaultInterval time.Duration) time.Duration {
	if s.Type == usagesource.TypeQuotaHub {
		return time.Duration(s.QuotaHub.EffectivePollSeconds()) * time.Second
	}
	return defaultInterval
}

func (s UsageSourceConfig) cacheTTL() time.Duration {
	return time.Duration(s.QuotaHub.EffectiveCacheTTLSeconds()) * time.Second
}

// fingerprint changes when what a source reads changes (its type, address, key or options): the samples of the old one
// are not the new one's.
func (s UsageSourceConfig) fingerprint() string {
	var optBytes []byte
	if s.QuotaHub != nil {
		optBytes, _ = json.Marshal(s.QuotaHub)
	}
	sum := sha256.Sum256([]byte(s.Type + "\x00" + s.URL + "\x00" + s.Key + "\x00" + s.Extension + "\x00" + s.Launcher + "\x00" + string(optBytes)))
	if s.direct != nil {
		sum = sha256.Sum256([]byte(s.ID + "\x00" + s.direct.updatedAt.Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(sum[:8])
}

// gatewayState is what is known of one source.
type gatewayState struct {
	fingerprint string
	samples     []proto.UsageAccount // the last answer that worked; Sources and Ref are put on when read
	okAt        time.Time            // when it worked
	triedAt     time.Time            // the last attempt, worked or not
	errCode     string               // usagesource code of the last attempt; "" when it worked
	seen        usagesource.Seen
	// inventory is the last answer's account list (usage.gateway_accounts; relay only) and complete whether it
	// was the whole list.
	inventory []proto.GatewayAccount
	complete  bool
	reading   bool
	// quota is the quota document the last answer that worked carried (usagesource.Result.Quota), kept and replaced
	// together with samples; nil when that answer had none.
	quota json.RawMessage
	// boardMeta and agyCache hold TypeQuotaHub board summaries and the last successful Antigravity sub-feed snapshot.
	boardMeta *proto.UsageBoardMeta
	agyCache  *usagesource.QuotaHubAntigravityCache
	// manualCooldownUntil debounces explicit manual refreshes per quota_hub source (60s).
	manualCooldownUntil time.Time
	manualWait          chan struct{}
	manualSeq           uint64
}

// usageGateways polls the sources and holds their last answers.
type usageGateways struct {
	mu    sync.Mutex
	cfg   UsageConfig
	state map[string]*gatewayState
	wake  chan struct{}
	// now is an optional clock seam for deterministic tests; nil uses time.Now.
	now func() time.Time
	// fetch reads one source (usagesource.Fetch; tests put their own).
	fetch func(ctx context.Context, cfg usagesource.Config, now time.Time) (usagesource.Result, error)
	// fetchExtension reads one extension source (Options.UsageExtension; nil: none can be read here).
	fetchExtension func(ctx context.Context, extension, launcher string) (json.RawMessage, error)
	discoverDirect func() []DirectUsageSource
	fetchDirect    func(context.Context, DirectUsageSource) (json.RawMessage, error)
	direct         []UsageSourceConfig
	// changed is called when the answers changed (the merged list is stale).
	changed func()
	logf    func(string, ...any)
}

func (g *usageGateways) clockNow() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *usageGateways) init(cfg UsageConfig, changed func(), logf func(string, ...any)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.changed, g.logf = changed, logf
	g.setLocked(cfg)
}

// setConfig is the admin UI's edit, applied at once: sources added or changed are read soon, removed ones forgotten.
func (g *usageGateways) setConfig(cfg UsageConfig) {
	g.mu.Lock()
	g.setLocked(cfg)
	changed := g.changed
	g.mu.Unlock()
	g.poke()
	if changed != nil {
		changed()
	}
}

func cloneUsageSources(in []UsageSourceConfig) []UsageSourceConfig {
	out := slices.Clone(in)
	for i := range out {
		out[i].QuotaHub = usagesource.CloneQuotaHubOptions(out[i].QuotaHub)
	}
	return out
}

func (g *usageGateways) setLocked(cfg UsageConfig) {
	cfg.Sources = cloneUsageSources(cfg.Sources)
	cfg.HiddenProviders = canonicalHiddenUsageProviders(cfg.HiddenProviders)
	cfg.DisabledDirectSources = canonicalDisabledDirectSources(cfg.DisabledDirectSources)
	g.cfg = cfg
	g.pruneLocked()
}

func (g *usageGateways) sourcesLocked() []UsageSourceConfig {
	return slices.Concat(g.cfg.Sources, g.direct)
}

func (g *usageGateways) pruneLocked() {
	if g.state == nil {
		g.state = map[string]*gatewayState{}
	}
	keep := map[string]bool{}
	for _, s := range g.sourcesLocked() {
		if s.direct != nil && g.cfg.directDisabled(s.ID) {
			continue
		}
		keep[s.ID] = true
		if st := g.state[s.ID]; st != nil && st.fingerprint != s.fingerprint() {
			delete(g.state, s.ID)
		}
	}
	for id := range g.state {
		if !keep[id] {
			delete(g.state, id)
		}
	}
}

func canonicalHiddenUsageProviders(in []string) []string {
	var out []string
	for _, provider := range in {
		out = append(out, canonicalUsageProvider(provider))
	}
	return uniqueSorted(out)
}

func canonicalDisabledDirectSources(in []string) []string {
	var out []string
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id != "" {
			out = append(out, id)
		}
	}
	return uniqueSorted(out)
}

func (g *usageGateways) config() UsageConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.cfg
	c.Sources = cloneUsageSources(c.Sources)
	c.HiddenProviders = slices.Clone(c.HiddenProviders)
	c.DisabledDirectSources = slices.Clone(c.DisabledDirectSources)
	return c
}

func (g *usageGateways) discoveredDirectSources() []DirectUsageSource {
	if g.discoverDirect != nil {
		return g.discoverDirect()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]DirectUsageSource, 0, len(g.direct))
	for _, s := range g.direct {
		if s.direct != nil {
			out = append(out, *s.direct)
		}
	}
	return out
}

func (g *usageGateways) buildDirectConfigs() []UsageSourceConfig {
	var direct []UsageSourceConfig
	if g.discoverDirect != nil {
		for _, d := range g.discoverDirect() {
			dCopy := d
			direct = append(direct, UsageSourceConfig{
				ID: "extension:" + dCopy.extension + "/" + dCopy.contribution, Name: dCopy.name, Type: usagesource.TypeExtension,
				Extension: dCopy.extension, direct: &dCopy,
			})
		}
	}
	return direct
}

func (g *usageGateways) poke() {
	g.mu.Lock()
	if g.wake == nil {
		g.wake = make(chan struct{}, 1)
	}
	w := g.wake
	g.mu.Unlock()
	select {
	case w <- struct{}{}:
	default:
	}
}

// run asks every source that is due, and again when the config changes, until ctx ends.
func (g *usageGateways) run(ctx context.Context) {
	g.mu.Lock()
	if g.wake == nil {
		g.wake = make(chan struct{}, 1)
	}
	wake := g.wake
	g.mu.Unlock()
	tick := time.NewTicker(usageGatewayLoopTick)
	defer tick.Stop()
	for {
		g.pollDue(ctx, g.clockNow())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-wake:
		}
	}
}

type dueRead struct {
	source   UsageSourceConfig
	startSeq uint64
	prevAgy  *usagesource.QuotaHubAntigravityCache
}

// pollDue reads, in parallel, the sources that were never read or whose last attempt is older than the interval.
func (g *usageGateways) pollDue(ctx context.Context, now time.Time) {
	direct := g.buildDirectConfigs()
	g.mu.Lock()
	changedSources := !slices.EqualFunc(g.direct, direct, func(a, b UsageSourceConfig) bool { return *a.direct == *b.direct })
	if changedSources {
		g.direct = direct
		g.pruneLocked()
	}
	changed := g.changed
	defer func() {
		if changedSources && changed != nil {
			changed()
		}
	}()
	if !g.cfg.on() {
		g.mu.Unlock()
		return
	}
	var due []dueRead
	for _, s := range g.sourcesLocked() {
		if !s.on() || (s.direct != nil && g.cfg.directDisabled(s.ID)) {
			continue
		}
		interval := s.pollInterval(g.cfg.interval())
		st := g.state[s.ID]
		if s.direct != nil && st != nil && st.okAt.IsZero() {
			interval = usageGatewayTick
		}
		if st != nil && (st.reading || st.manualWait != nil || now.Sub(st.triedAt) < interval) {
			continue
		}
		if st == nil {
			st = &gatewayState{fingerprint: s.fingerprint()}
			g.state[s.ID] = st
		}
		st.reading = true
		due = append(due, dueRead{
			source:   s,
			startSeq: st.manualSeq,
			prevAgy:  usagesource.CloneAntigravityCache(st.agyCache),
		})
	}
	g.mu.Unlock()
	var wg sync.WaitGroup
	for _, item := range due {
		wg.Add(1)
		go func(item dueRead) {
			defer wg.Done()
			g.read(ctx, item.source, now, item.startSeq, item.prevAgy)
		}(item)
	}
	wg.Wait()
}

func (g *usageGateways) read(ctx context.Context, s UsageSourceConfig, now time.Time, startSeq uint64, prevAgy *usagesource.QuotaHubAntigravityCache) {
	timeout := usageGatewayFetchMost
	if s.Type == usagesource.TypeQuotaHub {
		timeout = usagesource.QuotaHubAutoTimeout
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fetch := g.fetch
	if fetch == nil {
		fetch = usagesource.Fetch
	}
	var res usagesource.Result
	var err error
	if s.Type == usagesource.TypeExtension {
		res, err = g.readExtension(c, s, now)
	} else {
		res, err = fetch(c, usagesource.Config{
			SourceID:            s.ID,
			Type:                s.Type,
			URL:                 s.URL,
			Key:                 s.Key,
			QuotaHub:            usagesource.CloneQuotaHubOptions(s.QuotaHub),
			PreviousAntigravity: prevAgy,
		}, now)
	}
	g.mu.Lock()
	st := g.state[s.ID]
	if st == nil || st.fingerprint != s.fingerprint() { // edited or removed while it was being read
		g.mu.Unlock()
		return
	}
	if st.manualSeq != startSeq { // a newer manual refresh superseded this background poll
		if st.manualWait == nil {
			st.reading = false
		}
		g.mu.Unlock()
		return
	}
	st.reading = false
	st.triedAt = now
	if err != nil {
		code := usagesource.CodeOf(err)
		if st.errCode != code && g.logf != nil { // once per change, and only the code: never the gateway's text or the key
			g.logf("usage source %s: %s", s.ID, code)
		}
		st.errCode = code
	} else {
		if st.errCode != "" && g.logf != nil {
			g.logf("usage source %s: reading again", s.ID)
		}
		st.errCode, st.samples, st.okAt, st.seen, st.quota = "", res.Accounts, now, res.Seen, res.Quota
		st.inventory, st.complete = res.Inventory, res.Complete
		if res.BoardMeta != nil {
			st.boardMeta = usagesource.CloneBoardMeta(res.BoardMeta)
		} else {
			st.boardMeta = nil
		}
		if res.AntigravityCache != nil {
			st.agyCache = usagesource.CloneAntigravityCache(res.AntigravityCache)
		}
	}
	changed := g.changed
	g.mu.Unlock()
	if changed != nil {
		changed()
	}
}

// RefreshNow actively probes enabled gateway sources that support active probing (TypeQuotaHub, with 60s timeout
// and 60s per-source cooldown) and accounts for other enabled gateway sources that hold or fetch a valid snapshot.
// Returns the number of gateway sources that succeeded or served a valid cached snapshot.
func (g *usageGateways) RefreshNow(ctx context.Context) int {
	direct := g.buildDirectConfigs()
	now := g.clockNow()

	type probeTask struct {
		source  UsageSourceConfig
		fp      string
		wait    chan struct{}
		prevAgy *usagesource.QuotaHubAntigravityCache
	}
	type joinTask struct {
		sourceID string
		wait     chan struct{}
	}
	type coldReadTask struct {
		source   UsageSourceConfig
		startSeq uint64
	}

	g.mu.Lock()
	if !slices.EqualFunc(g.direct, direct, func(a, b UsageSourceConfig) bool { return *a.direct == *b.direct }) {
		g.direct = direct
		g.pruneLocked()
	}
	if !g.cfg.on() {
		g.mu.Unlock()
		return 0
	}

	var (
		answered int
		probes   []probeTask
		joins    []joinTask
		cold     []coldReadTask
	)
	for _, s := range g.sourcesLocked() {
		if !s.on() || (s.direct != nil && g.cfg.directDisabled(s.ID)) {
			continue
		}
		st := g.state[s.ID]
		if s.Type == usagesource.TypeQuotaHub {
			if st == nil {
				st = &gatewayState{fingerprint: s.fingerprint()}
				g.state[s.ID] = st
			}
			if st.manualWait != nil {
				joins = append(joins, joinTask{sourceID: s.ID, wait: st.manualWait})
				continue
			}
			if !st.manualCooldownUntil.IsZero() && now.Before(st.manualCooldownUntil) {
				if !st.okAt.IsZero() {
					answered++
				}
				continue
			}
			wait := make(chan struct{})
			st.manualWait = wait
			st.reading = true
			st.manualSeq++
			probes = append(probes, probeTask{
				source:  s,
				fp:      st.fingerprint,
				wait:    wait,
				prevAgy: usagesource.CloneAntigravityCache(st.agyCache),
			})
			continue
		}
		// Non-quota_hub sources (relay/relay_key/generic/extension) remain read-only: count valid snapshots and do one
		// cold read if never fetched yet.
		if st != nil && !st.okAt.IsZero() && st.errCode == "" {
			answered++
			continue
		}
		if st == nil {
			st = &gatewayState{fingerprint: s.fingerprint()}
			g.state[s.ID] = st
		}
		if !st.reading {
			st.reading = true
			cold = append(cold, coldReadTask{source: s, startSeq: st.manualSeq})
		}
	}
	g.mu.Unlock()

	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		add = func(n int) {
			mu.Lock()
			answered += n
			mu.Unlock()
		}
	)

	fetch := g.fetch
	if fetch == nil {
		fetch = usagesource.Fetch
	}

	for _, task := range probes {
		wg.Add(1)
		go func(task probeTask) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, usagesource.QuotaHubManualTimeout)
			defer cancel()
			res, err := fetch(c, usagesource.Config{
				SourceID:            task.source.ID,
				Type:                task.source.Type,
				URL:                 task.source.URL,
				Key:                 task.source.Key,
				QuotaHub:            usagesource.CloneQuotaHubOptions(task.source.QuotaHub),
				Refresh:             true,
				PreviousAntigravity: task.prevAgy,
			}, g.clockNow())

			doneAt := g.clockNow()
			g.mu.Lock()
			st := g.state[task.source.ID]
			if st != nil && st.manualWait == task.wait {
				st.manualWait = nil
			}
			close(task.wait)
			if st == nil || st.fingerprint != task.fp {
				g.mu.Unlock()
				return
			}
			st.reading = false
			st.triedAt = doneAt
			ok := false
			if err != nil {
				code := usagesource.CodeOf(err)
				if st.errCode != code && g.logf != nil {
					g.logf("usage source %s: %s", task.source.ID, code)
				}
				st.errCode = code
			} else {
				if st.errCode != "" && g.logf != nil {
					g.logf("usage source %s: reading again", task.source.ID)
				}
				st.errCode, st.samples, st.okAt, st.seen, st.quota = "", res.Accounts, doneAt, res.Seen, res.Quota
				st.inventory, st.complete = res.Inventory, res.Complete
				st.boardMeta = usagesource.CloneBoardMeta(res.BoardMeta)
				if res.AntigravityCache != nil {
					st.agyCache = usagesource.CloneAntigravityCache(res.AntigravityCache)
				}
				st.manualCooldownUntil = doneAt.Add(usagesource.QuotaHubManualCooldown)
				ok = true
			}
			changed := g.changed
			g.mu.Unlock()
			if ok {
				add(1)
			}
			if changed != nil {
				changed()
			}
		}(task)
	}

	for _, task := range joins {
		wg.Add(1)
		go func(task joinTask) {
			defer wg.Done()
			select {
			case <-task.wait:
			case <-ctx.Done():
				return
			}
			g.mu.Lock()
			st := g.state[task.sourceID]
			ok := st != nil && !st.okAt.IsZero() && st.errCode == ""
			g.mu.Unlock()
			if ok {
				add(1)
			}
		}(task)
	}

	for _, task := range cold {
		wg.Add(1)
		go func(task coldReadTask) {
			defer wg.Done()
			g.read(ctx, task.source, g.clockNow(), task.startSeq, nil)
			g.mu.Lock()
			st := g.state[task.source.ID]
			ok := st != nil && !st.okAt.IsZero() && st.errCode == ""
			g.mu.Unlock()
			if ok {
				add(1)
			}
		}(task)
	}

	wg.Wait()
	return answered
}

// freshTTL returns the effective response freshness window, capped by the shortest enabled quota_hub cache_ttl_seconds
// (default 25s) so quota_hub updates are never masked by the 30s hub default.
func (g *usageGateways) freshTTL() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	ttl := usageHubFresh
	if !g.cfg.on() {
		return ttl
	}
	for _, s := range g.cfg.Sources {
		if s.on() && s.Type == usagesource.TypeQuotaHub {
			if c := s.cacheTTL(); c > 0 && c < ttl {
				ttl = c
			}
		}
	}
	return ttl
}

// boardMeta returns the aggregated UsageBoardMeta across enabled TypeQuotaHub sources (nil when none is active).
func (g *usageGateways) boardMeta(now time.Time) *proto.UsageBoardMeta {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.cfg.on() {
		return nil
	}
	type sourceMeta struct {
		meta            *proto.UsageBoardMeta
		cooldownUntil   time.Time
		hasCodexRows    bool
		hasCodexActive  bool
		hasClaudeRows   bool
		hasClaudeActive bool
	}
	var metas []sourceMeta
	for _, s := range g.cfg.Sources {
		if !s.on() || s.Type != usagesource.TypeQuotaHub {
			continue
		}
		st := g.state[s.ID]
		if st == nil || st.boardMeta == nil {
			continue
		}
		item := sourceMeta{meta: st.boardMeta, cooldownUntil: st.manualCooldownUntil}
		for _, a := range st.samples {
			switch canonicalUsageProvider(a.Provider) {
			case "codex":
				item.hasCodexRows = true
				if a.Board != nil && a.Board.SeatState == proto.UsageSeatActive {
					item.hasCodexActive = true
				}
			case "claude":
				item.hasClaudeRows = true
				if a.Board != nil && a.Board.SeatState == proto.UsageSeatActive {
					item.hasClaudeActive = true
				}
			}
		}
		metas = append(metas, item)
	}
	if len(metas) == 0 {
		return nil
	}
	if len(metas) == 1 {
		out := usagesource.CloneBoardMeta(metas[0].meta)
		if !metas[0].cooldownUntil.IsZero() && now.Before(metas[0].cooldownUntil) {
			out.RefreshCooldownUntilUnix = metas[0].cooldownUntil.Unix()
		} else {
			out.RefreshCooldownUntilUnix = 0
		}
		return out
	}
	// Aggregate across multiple quota_hub sources deterministically.
	out := &proto.UsageBoardMeta{}
	var (
		weeklyWeightedSum, fableWeightedSum int
		codexHasActive                      bool
		codexActiveOldest                   int64
		codexFallbackNewest                 int64
		claudeHasActive                     bool
		claudeActiveOldest                  int64
		claudeFallbackNewest                int64
	)
	agyRank := func(s proto.UsageAntigravityStatus) int {
		switch s {
		case proto.UsageAntigravityError:
			return 3
		case proto.UsageAntigravityStale:
			return 2
		case proto.UsageAntigravityOK:
			return 1
		default:
			return 0
		}
	}
	for _, item := range metas {
		m := item.meta
		if m.ShownCheckedAtUnix > 0 && (out.ShownCheckedAtUnix == 0 || m.ShownCheckedAtUnix < out.ShownCheckedAtUnix) {
			out.ShownCheckedAtUnix = m.ShownCheckedAtUnix
		}
		if item.hasCodexActive || (!item.hasCodexRows && m.CodexCheckedAtUnix > 0) {
			codexHasActive = true
			if m.CodexCheckedAtUnix > 0 && (codexActiveOldest == 0 || m.CodexCheckedAtUnix < codexActiveOldest) {
				codexActiveOldest = m.CodexCheckedAtUnix
			}
		} else if m.CodexCheckedAtUnix > codexFallbackNewest {
			codexFallbackNewest = m.CodexCheckedAtUnix
		}
		if item.hasClaudeActive || (!item.hasClaudeRows && m.ClaudeCheckedAtUnix > 0) {
			claudeHasActive = true
			if m.ClaudeCheckedAtUnix > 0 && (claudeActiveOldest == 0 || m.ClaudeCheckedAtUnix < claudeActiveOldest) {
				claudeActiveOldest = m.ClaudeCheckedAtUnix
			}
		} else if m.ClaudeCheckedAtUnix > claudeFallbackNewest {
			claudeFallbackNewest = m.ClaudeCheckedAtUnix
		}
		out.WeeklyReported += m.WeeklyReported
		out.WeeklyTotal += m.WeeklyTotal
		if m.WeeklyAvgRemainingPct != nil && m.WeeklyReported > 0 {
			weeklyWeightedSum += (*m.WeeklyAvgRemainingPct) * m.WeeklyReported
		}
		out.FableReported += m.FableReported
		out.FableTotal += m.FableTotal
		out.FablePlanExcluded += m.FablePlanExcluded
		if m.FableAvgRemainingPct != nil && m.FableReported > 0 {
			fableWeightedSum += (*m.FableAvgRemainingPct) * m.FableReported
		}
		if m.TightestFable != nil {
			if out.TightestFable == nil ||
				m.TightestFable.RemainingPct < out.TightestFable.RemainingPct ||
				(m.TightestFable.RemainingPct == out.TightestFable.RemainingPct && m.TightestFable.ResetsAtUnix > out.TightestFable.ResetsAtUnix) {
				tf := *m.TightestFable
				out.TightestFable = &tf
			}
		}
		if agyRank(m.AntigravityStatus) > agyRank(out.AntigravityStatus) {
			out.AntigravityStatus = m.AntigravityStatus
			out.AntigravityError = m.AntigravityError
		}
		if m.AntigravityLatestFetchedAtUnix > out.AntigravityLatestFetchedAtUnix {
			out.AntigravityLatestFetchedAtUnix = m.AntigravityLatestFetchedAtUnix
		}
		if !item.cooldownUntil.IsZero() && now.Before(item.cooldownUntil) {
			if u := item.cooldownUntil.Unix(); u > out.RefreshCooldownUntilUnix {
				out.RefreshCooldownUntilUnix = u
			}
		}
	}
	if codexHasActive {
		out.CodexCheckedAtUnix = codexActiveOldest
	} else {
		out.CodexCheckedAtUnix = codexFallbackNewest
	}
	if claudeHasActive {
		out.ClaudeCheckedAtUnix = claudeActiveOldest
	} else {
		out.ClaudeCheckedAtUnix = claudeFallbackNewest
	}
	if out.WeeklyReported > 0 {
		avg := (weeklyWeightedSum + out.WeeklyReported/2) / out.WeeklyReported
		out.WeeklyAvgRemainingPct = &avg
	}
	if out.FableReported > 0 {
		avg := (fableWeightedSum + out.FableReported/2) / out.FableReported
		out.FableAvgRemainingPct = &avg
	}
	return out
}

// readExtension asks the extension of an extension source (usage.query): its answer is checked and cut to size
// (usagesource.FromExtension). The extension's own errors are not kept: only that it failed.
func (g *usageGateways) readExtension(ctx context.Context, s UsageSourceConfig, now time.Time) (usagesource.Result, error) {
	var raw json.RawMessage
	var err error
	switch {
	case s.direct != nil && g.fetchDirect != nil:
		raw, err = g.fetchDirect(ctx, *s.direct)
	case s.direct == nil && g.fetchExtension != nil && s.Extension != "" && s.Launcher != "":
		raw, err = g.fetchExtension(ctx, s.Extension, s.Launcher)
	default:
		return usagesource.Result{}, &usagesource.Error{Code: usagesource.CodeBadConfig}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return usagesource.Result{}, &usagesource.Error{Code: usagesource.CodeTimeout}
		}
		return usagesource.Result{}, &usagesource.Error{Code: usagesource.CodeUnreachable}
	}
	return usagesource.FromExtension(raw, now)
}

// accounts are the samples of every source that is on, as the sidebar's merge takes them: named after their source,
// with the gateway's account id (qualified by the source) as their identity. A source whose last read failed still
// gives its last answer, marked as such.
func (g *usageGateways) accounts(now time.Time) []proto.UsageAccount {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.cfg.on() {
		return nil
	}
	var out []proto.UsageAccount
	for _, s := range g.sourcesLocked() {
		st := g.state[s.ID]
		if !s.on() || st == nil || (s.direct != nil && g.cfg.directDisabled(s.ID)) {
			continue
		}
		if s.Type == usagesource.TypeQuotaHub && !st.okAt.IsZero() && now.Sub(st.okAt) > usageHubMaxAge {
			continue
		}
		extensionIDs := make(map[[2]string]int)
		for _, a := range st.samples {
			if a.Pass && a.Ref != "" {
				extensionIDs[[2]string{canonicalUsageProvider(a.Provider), a.Ref}]++
			}
		}
		for n, a := range st.samples {
			if a.Board == nil && now.Sub(a.SampledAt) > usageHubMaxAge {
				continue
			}
			a = usagesource.CloneUsageAccount(a)
			a.Sources = []string{s.Name}
			if a.Pass {
				// Extension and quota_hub rows never merge with other pool rows. Prefer their own account ID so a reorder does not retarget a pin.
				a.Origin = s.ID + "#" + strconv.Itoa(n)
				if a.Ref != "" && extensionIDs[[2]string{canonicalUsageProvider(a.Provider), a.Ref}] == 1 {
					a.Origin = s.ID + ":account:" + a.Ref
				}
				a.Ref = ""
			} else if a.Ref != "" {
				a.Ref = s.ID + ":" + a.Ref
				a.Origin = a.Ref
			} else {
				a.Origin = s.ID + "#" + strconv.Itoa(n)
			}
			if st.errCode != "" {
				a.Problem, a.Stale = usageReadProblem(st.errCode), true
			}
			if now.Sub(a.SampledAt) > usageGatewayStaleAfter {
				a.Stale = true
			}
			out = append(out, a)
		}
	}
	return out
}

// usageReadProblem is what the usage bars say about a source whose last read failed, from its error code (#1902): the
// gateway turned the key away (the fix is a new key under Admin → Usage sources), could not be reached (the network),
// or answered with something else that went wrong. The words for each code stay on the admin page; the bars only need
// to point the right way. It replaces a relay's own "error" on an account: the source failing is the newer news.
func usageReadProblem(code string) string {
	switch code {
	case usagesource.CodeUnauthorized, usagesource.CodeForbidden:
		return "rejected"
	case usagesource.CodeUnreachable, usagesource.CodeTimeout:
		return "unreachable"
	default:
		return "failed"
	}
}

// gatewayAccounts is usage.gateway_accounts (#4576, docs/server/usage-windows.md "The gateway's account list"): every account the
// gateway sources that are on listed, disabled ones included, from their last read that worked (nothing is asked of a
// gateway for it). A source whose last read failed still gives that list, its accounts marked stale and its error
// code said; one not read yet is listed with no accounts and the error usagesource.CodePending, so that a consumer
// does not take it for a gateway with no accounts. Only the relay type has an account list. No key, no
// address: a source is its id, name and type.
func (g *usageGateways) gatewayAccounts() proto.GatewayAccounts {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := proto.GatewayAccounts{Sources: []proto.GatewaySource{}, Accounts: []proto.GatewayAccount{}}
	if !g.cfg.on() {
		return out
	}
	for _, s := range g.cfg.Sources {
		if !s.on() || s.Type != usagesource.TypeRelay {
			continue
		}
		src := proto.GatewaySource{ID: s.ID, Name: s.Name, Type: s.Type}
		st := g.state[s.ID]
		if st != nil {
			src.Error, src.Complete = st.errCode, st.complete
			if !st.okAt.IsZero() {
				t := st.okAt.UTC()
				src.CheckedAt = &t
				src.Listed = st.seen.Listed
			}
		}
		if src.CheckedAt == nil && src.Error == "" {
			src.Error = usagesource.CodePending
		}
		if st != nil {
			for _, a := range st.inventory {
				a.Source = s.ID
				a.Windows = slices.Clone(a.Windows)
				if src.Error != "" {
					a.Stale = true
				}
				out.Accounts = append(out.Accounts, a)
			}
		}
		out.Sources = append(out.Sources, src)
	}
	return out
}

// UsageQuotaDocument is the quota document one usage source last sent with its accounts, for the dispatch scorer
// (internal/assistant/quotaroute). It carries no key and no address: a source is its id and the launcher it reads.
type UsageQuotaDocument struct {
	source   string
	launcher string
	document json.RawMessage
	readAt   time.Time
	failing  bool
}

// NewUsageQuotaDocument describes a quota document read from source at readAt; launcher is the launcher whose gateway
// the source reads ("" for none) and failing whether the source's latest read failed.
func NewUsageQuotaDocument(source, launcher string, document json.RawMessage, readAt time.Time, failing bool) UsageQuotaDocument {
	return UsageQuotaDocument{source: source, launcher: launcher, document: document, readAt: readAt, failing: failing}
}

// Source is the usage source's id.
func (q UsageQuotaDocument) Source() string { return q.source }

// Launcher is the launcher whose gateway the source reads; "" for a source that reads none.
func (q UsageQuotaDocument) Launcher() string { return q.launcher }

// Document is the document as the source sent it, unchecked.
func (q UsageQuotaDocument) Document() json.RawMessage { return q.document }

// ReadAt is when the answer that carried the document was read.
func (q UsageQuotaDocument) ReadAt() time.Time { return q.readAt }

// Failing: the source's latest read failed, so the document is from an earlier one.
func (q UsageQuotaDocument) Failing() bool { return q.failing }

// quotaDocuments are the quota documents of the sources that are on and sent one, in the sources' order. Read-only:
// nothing is asked of a source for it.
func (g *usageGateways) quotaDocuments() []UsageQuotaDocument {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.cfg.on() {
		return nil
	}
	var out []UsageQuotaDocument
	for _, s := range g.sourcesLocked() {
		st := g.state[s.ID]
		if !s.on() || st == nil || len(st.quota) == 0 {
			continue
		}
		out = append(out, UsageQuotaDocument{source: s.ID, launcher: s.Launcher, document: slices.Clone(st.quota),
			readAt: st.okAt, failing: st.errCode != ""})
	}
	return out
}

// UsageQuotaDocuments returns the quota documents the usage sources last sent, for the dispatch scorer in the same
// process. It never reads a source.
func (d *Devices) UsageQuotaDocuments() []UsageQuotaDocument { return d.usageGW.quotaDocuments() }

// gatewayStatus is one source as the admin page shows it.
type gatewayStatus struct {
	OKAt    *time.Time        `json:"ok_at,omitempty"`    // the last read that worked
	TriedAt *time.Time        `json:"tried_at,omitempty"` // the last attempt
	Error   string            `json:"error,omitempty"`    // its code, when it failed
	Seen    *usagesource.Seen `json:"seen,omitempty"`
}

func (g *usageGateways) status(id string) gatewayStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.state[id]
	if st == nil {
		return gatewayStatus{}
	}
	out := gatewayStatus{Error: st.errCode}
	if !st.okAt.IsZero() {
		t := st.okAt
		out.OKAt = &t
		seen := st.seen
		seen.Providers = map[string]int{}
		for k, v := range st.seen.Providers {
			seen.Providers[k] = v
		}
		out.Seen = &seen
	}
	if !st.triedAt.IsZero() {
		t := st.triedAt
		out.TriedAt = &t
	}
	return out
}

func uniqueSorted(list []string) []string {
	out := slices.Clone(list)
	sort.Strings(out)
	return slices.Compact(out)
}

// UsageGatewayAccounts returns the last-read gateway account lists for the bus and the local extension manager.
func (d *Devices) UsageGatewayAccounts() proto.GatewayAccounts { return d.usageGW.gatewayAccounts() }

// UsageGatewaySourceForURL returns the unique enabled usage source id whose configured gateway URL matches baseURL
// (ignoring scheme/host case, trailing slashes, and trailing /v1, /v1/messages or /v1/responses suffixes). Returns
// false when no enabled source matches or when multiple distinct sources share the URL. Never exposes URLs or keys.
func (d *Devices) UsageGatewaySourceForURL(baseURL string) (string, bool) {
	return d.usageGW.sourceForURL(baseURL)
}

func normalGatewayEndpoint(raw string) string {
	return strings.ToLower(proto.MessagesBaseURL(proto.APIBaseURL(raw, "responses")))
}

func (g *usageGateways) sourceForURL(baseURL string) (string, bool) {
	want := normalGatewayEndpoint(baseURL)
	if want == "" {
		return "", false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.cfg.on() {
		return "", false
	}
	matched := ""
	for _, s := range g.cfg.Sources {
		if !s.on() || strings.TrimSpace(s.URL) == "" {
			continue
		}
		if normalGatewayEndpoint(s.URL) != want {
			continue
		}
		if matched != "" && matched != s.ID {
			return "", false
		}
		matched = s.ID
	}
	return matched, matched != ""
}
