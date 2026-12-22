package usagelimit

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

var (
	usageLimitFamilyRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\b(opus|sonnet|haiku)\s+limit\b`)
	})
	confirmedUsageLimitRe = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)\byou(?:'|’)ve hit your [^·\n.]{0,40}\blimit\b|usage limit reached|usage_limit_exceeded|usageLimitExceeded|\b(?:individual|third-party) quota reached\b`)
	})
	modelGroupFiller = map[string]bool{
		"and": true, "models": true, "model": true, "the": true, "all": true, "other": true, "others": true,
	}
	bedrockRegionPrefixes = []string{"us.", "eu.", "ap.", "global."}
	bedrockVendorPrefixes = []string{"anthropic.", "openai.", "google.", "deepseek.", "meta.", "mistral."}
)

// IsNativeAccountUsageLimitText reports whether text starts with a native subscription's account-wide
// usage-limit line (excluding single-family Opus/Sonnet/Haiku limits).
func IsNativeAccountUsageLimitText(text string) bool {
	return assistantwire.NativeAccountUsageLimitText(text)
}

// ConfirmedUsageLimitText reports whether text is a confirmed usage_limit refusal (native subscription
// limit, gateway account quota limit, or explicit usage_limit_exceeded / usage limit reached text),
// excluding plain transient 429 or unconfirmed generic quota phrases.
func ConfirmedUsageLimitText(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	t := strings.TrimSpace(strings.TrimPrefix(trimmed, "API Error:"))
	if strings.HasPrefix(t, "Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at ") {
		return true
	}
	return confirmedUsageLimitRe().MatchString(trimmed)
}

// CleanModel normalizes a raw model id, discarding empty values and bracketed placeholders such as "<synthetic>".
func CleanModel(raw string) string {
	m := strings.ToLower(strings.TrimSpace(raw))
	if m == "" || (strings.HasPrefix(m, "<") && strings.HasSuffix(m, ">")) {
		return ""
	}
	return m
}

// SessionModel returns the normalized model attributed to s, falling back to RequestedModel when Model is blank or synthetic.
func SessionModel(s *proto.Session) string {
	if s == nil {
		return ""
	}
	if m := CleanModel(s.Model); m != "" {
		return m
	}
	if s.RequestedModel != nil {
		return CleanModel(*s.RequestedModel)
	}
	return ""
}

// SessionQuota is the attribution of a non-AGY limited turn. Only one of Model or Families is set.
// A vendor without families represents the account-wide limit; an empty attribution may be an
// unattributed but confirmed quota error. Callers still own evidence lifetime and account scope.
type SessionQuota struct {
	model, vendor string
	families      []string
}

func (q SessionQuota) Model() string      { return q.model }
func (q SessionQuota) Vendor() string     { return q.vendor }
func (q SessionQuota) Families() []string { return q.families }

func AttributeSessionQuota(s *proto.Session, multiModel bool, aliases ...string) SessionQuota {
	model := SessionModel(s)
	if multiModel {
		model = ResolveQuotaModel(model, aliases)
	}
	if assistantwire.GatewayQuotaText(s.TurnError) {
		return SessionQuota{model: model}
	}
	families := LimitFamilies(s.TurnError)
	native := IsNativeAccountUsageLimitText(s.TurnError)
	if len(families) == 0 && multiModel && !native && model != "" {
		return SessionQuota{model: model}
	}
	vendor := LimitSourceVendor(cmp.Or(model, SessionModel(s)), s.QuotaScope(), s.TurnError, families)
	return SessionQuota{vendor: vendor, families: families}
}

// MatchesModelAliases reports whether candidate refers to model or any of its aliases.
func MatchesModelAliases(candidate, model string, aliases []string) bool {
	if proto.SameLauncherModel(candidate, model) {
		return true
	}
	return slices.ContainsFunc(aliases, func(a string) bool { return proto.SameLauncherModel(candidate, a) })
}

// ModelsMatch reports whether probeModel and limitModel refer to the same model across their alias sets.
func ModelsMatch(probeModel, limitModel string, probeAliases, limitAliases []string) bool {
	if proto.SameLauncherModel(probeModel, limitModel) {
		return true
	}
	if slices.ContainsFunc(probeAliases, func(a string) bool { return proto.SameLauncherModel(a, limitModel) }) {
		return true
	}
	if slices.ContainsFunc(limitAliases, func(b string) bool { return proto.SameLauncherModel(probeModel, b) }) {
		return true
	}
	for _, a := range probeAliases {
		for _, b := range limitAliases {
			if proto.SameLauncherModel(a, b) {
				return true
			}
		}
	}
	return false
}

// LimitFamilies extracts single-family Claude limit names ("opus", "sonnet", "haiku") from error text.
func LimitFamilies(text string) []string {
	var out []string
	for _, m := range usageLimitFamilyRe().FindAllStringSubmatch(text, -1) {
		if len(m) == 2 {
			if f := strings.ToLower(m[1]); !slices.Contains(out, f) {
				out = append(out, f)
			}
		}
	}
	return out
}

// LimitFamiliesLeft returns the entries of families not cleared by an answer from model.
func LimitFamiliesLeft(families []string, model string) []string {
	words := alphaWords(model)
	return slices.DeleteFunc(slices.Clone(families), func(f string) bool {
		return slices.Contains(words, f) || strings.HasPrefix(f, "model:") && strings.EqualFold(strings.TrimPrefix(f, "model:"), model)
	})
}

// LimitFamilyMatchesModel requires positive evidence of the exact model or Claude family.
func LimitFamilyMatchesModel(family, model string, aliases []string) bool {
	family = strings.ToLower(strings.TrimSpace(family))
	if id, ok := strings.CutPrefix(family, "model:"); ok {
		return exactQuotaModelsMatch(model, id, aliases, nil)
	}
	return family != "" && TargetVendorFamily(model, aliases) == "claude" && targetClaudeFamily(model, aliases) == family
}

// quotaModelIdentity prefers an actual model ID over an alias and rejects conflicting resolutions.
func quotaModelIdentity(model string, aliases []string) (id string, ambiguous bool) {
	model = CleanModel(model)
	concrete := func(m string) bool {
		return !isTierOrGenericAlias(m) && (ModelVendorFamily(m) != "" || strings.Contains(m, "/"))
	}
	if concrete(model) {
		return model, false
	}
	for _, a := range aliases {
		if a = CleanModel(a); !concrete(a) {
			continue
		}
		if id != "" && !proto.SameLauncherModel(id, a) {
			return "", true
		}
		id = a
	}
	return cmp.Or(id, model), false
}

// ResolveQuotaModel substitutes a proven model ID for an alias. Conflicting aliases do not identify a model.
func ResolveQuotaModel(model string, aliases []string) string {
	id, ambiguous := quotaModelIdentity(model, aliases)
	if ambiguous {
		return ""
	}
	return id
}

func exactQuotaModelsMatch(probe, limit string, probeAliases, limitAliases []string) bool {
	p, ambiguousProbe := quotaModelIdentity(probe, probeAliases)
	l, ambiguousLimit := quotaModelIdentity(limit, limitAliases)
	return !ambiguousProbe && !ambiguousLimit && proto.SameLauncherModel(p, l) &&
		(!isTierOrGenericAlias(p) || normalizeModelLeaf(p) != "opusplan" && ModelVendorFamily(p) != "")
}

func claudeModelFamily(raw string) string {
	for _, w := range alphaWords(normalizeModelLeaf(raw)) {
		switch w {
		case "opus", "sonnet", "haiku", "fable", "mythos":
			return w
		}
	}
	return ""
}

func targetClaudeFamily(model string, aliases []string) string {
	if model != "" && !isTierOrGenericAlias(model) {
		if f := claudeModelFamily(model); f != "" {
			return f
		}
	}
	resolved, hasConcrete := "", false
	for _, a := range aliases {
		if strings.TrimSpace(a) == "" || isTierOrGenericAlias(a) {
			continue
		}
		hasConcrete = true
		f := claudeModelFamily(a)
		if f == "" || ModelVendorFamily(a) != "claude" {
			continue
		}
		if resolved == "" {
			resolved = f
		} else if resolved != f {
			return ""
		}
	}
	if resolved != "" {
		return resolved
	}
	if hasConcrete {
		return ""
	}
	if f := claudeModelFamily(model); f != "" {
		return f
	}
	for _, a := range aliases {
		if f := claudeModelFamily(a); f != "" && ModelVendorFamily(a) == "claude" {
			if resolved == "" {
				resolved = f
			} else if resolved != f {
				return ""
			}
		}
	}
	return resolved
}

func limitFamilyBlocksTarget(family, targetModel string, targetAliases []string) bool {
	famVendor := ModelVendorFamily(family)
	if famVendor == "" {
		return true
	}
	targetVendor := TargetVendorFamily(targetModel, targetAliases)
	if targetVendor == "" {
		return true
	}
	if targetVendor != famVendor {
		return false
	}
	if famVendor != "claude" {
		return true
	}
	tf := targetClaudeFamily(targetModel, targetAliases)
	return tf == "" || tf == family
}

func alphaWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r < 'a' || r > 'z' })
}

func normalizeModelLeaf(raw string) string {
	s := CleanModel(proto.TrimModelWindow(raw))
	if s == "" {
		return ""
	}
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	if idx := strings.IndexAny(s, "@:"); idx >= 0 {
		s = s[:idx]
	}
	for _, p := range bedrockRegionPrefixes {
		if rest, ok := strings.CutPrefix(s, p); ok {
			s = rest
			break
		}
	}
	for _, p := range bedrockVendorPrefixes {
		if rest, ok := strings.CutPrefix(s, p); ok {
			s = rest
			break
		}
	}
	return strings.TrimSpace(s)
}

func hasTokenPrefix(s, prefix string) bool {
	if s == prefix {
		return true
	}
	if !strings.HasPrefix(s, prefix) {
		return false
	}
	next := s[len(prefix)]
	return next == '-' || next == '_' || next == '.' || next == ' '
}

func isTierOrGenericAlias(raw string) bool {
	switch normalizeModelLeaf(raw) {
	case "opus", "sonnet", "haiku", "fable", "mythos", "default", "best", "opusplan", "inherit":
		return true
	}
	return false
}

// ModelVendorFamily returns the canonical vendor family of a model id ("claude", "openai", "gemini",
// "deepseek", "qwen", "glm", "kimi", "minimax", "doubao", "grok", "llama", "mistral"), or "" when unknown.
func ModelVendorFamily(raw string) string {
	s := normalizeModelLeaf(raw)
	if s == "" {
		return ""
	}
	switch {
	case strings.HasPrefix(s, "claude"), s == "anthropic", s == "opusplan",
		hasTokenPrefix(s, "opus"), hasTokenPrefix(s, "sonnet"), hasTokenPrefix(s, "haiku"),
		hasTokenPrefix(s, "fable"), hasTokenPrefix(s, "mythos"):
		return "claude"
	case strings.HasPrefix(s, "gpt"), strings.HasPrefix(s, "chatgpt"), strings.HasPrefix(s, "codex"),
		s == "openai",
		len(s) >= 2 && s[0] == 'o' && (s[1] == '1' || s[1] == '3' || s[1] == '4' || s[1] == '5') && (len(s) == 2 || s[2] == '-' || s[2] == '.' || s[2] == '_'):
		return "openai"
	case strings.HasPrefix(s, "gemini"), strings.HasPrefix(s, "gemma"):
		return "gemini"
	case strings.HasPrefix(s, "deepseek"):
		return "deepseek"
	case strings.HasPrefix(s, "qwen"), strings.HasPrefix(s, "qwq"):
		return "qwen"
	case hasTokenPrefix(s, "glm"), strings.HasPrefix(s, "chatglm"):
		return "glm"
	case strings.HasPrefix(s, "kimi"), strings.HasPrefix(s, "moonshot"):
		return "kimi"
	case strings.HasPrefix(s, "minimax"):
		return "minimax"
	case strings.HasPrefix(s, "doubao"):
		return "doubao"
	case strings.HasPrefix(s, "grok"):
		return "grok"
	case strings.HasPrefix(s, "llama"):
		return "llama"
	case strings.HasPrefix(s, "mistral"), strings.HasPrefix(s, "mixtral"),
		strings.HasPrefix(s, "codestral"), strings.HasPrefix(s, "devstral"):
		return "mistral"
	}
	return ""
}

// TargetVendorFamily resolves the vendor family of a target model and its launcher aliases.
// A concrete model id takes precedence over tier alias names (e.g. a launcher mapping "sonnet" to "gemini-4-neon").
func TargetVendorFamily(model string, aliases []string) string {
	if model != "" && !isTierOrGenericAlias(model) {
		if v := ModelVendorFamily(model); v != "" {
			return v
		}
	}
	resolved, hasConcrete := "", false
	for _, a := range aliases {
		if strings.TrimSpace(a) == "" || isTierOrGenericAlias(a) {
			continue
		}
		hasConcrete = true
		v := ModelVendorFamily(a)
		if v == "" {
			continue
		}
		if resolved == "" {
			resolved = v
		} else if resolved != v {
			return ""
		}
	}
	if resolved != "" {
		return resolved
	}
	if hasConcrete {
		return ""
	}
	return ModelVendorFamily(model)
}

// CanonicalHeadroomProvider normalizes a usage provider id ("agy" -> "antigravity").
func CanonicalHeadroomProvider(p string) string {
	p = strings.ToLower(strings.TrimSpace(p))
	if p == "agy" {
		return "antigravity"
	}
	return p
}

// IsQuotaProvider reports whether p is a recognized usage quota provider.
func IsQuotaProvider(p string) bool {
	return p == "claude" || p == "codex" || p == "antigravity"
}

// ProviderVendorFamily returns the single canonical vendor family served by a usage provider,
// or "" for multi-vendor/unknown providers (such as "antigravity").
func ProviderVendorFamily(provider string) string {
	switch CanonicalHeadroomProvider(provider) {
	case "claude", "anthropic":
		return "claude"
	case "codex", "openai":
		return "openai"
	case "gemini", "google":
		return "gemini"
	}
	return ""
}

// VendorQuotaProvider maps a canonical model vendor family to its gateway quota provider
// ("claude", "codex", or "antigravity" for Gemini), returning "" when no quota provider owns that family.
func VendorQuotaProvider(vendor string) string {
	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "claude":
		return "claude"
	case "openai":
		return "codex"
	case "gemini":
		return "antigravity"
	}
	return ""
}

// ModelQuotaProvider resolves the gateway quota provider ("claude", "codex", or "antigravity") for model
// and its aliases, or "" when the model's vendor is unknown or has no gateway quota provider.
func ModelQuotaProvider(model string, aliases []string) string {
	return VendorQuotaProvider(TargetVendorFamily(model, aliases))
}

// ResolveAliasModelForVendor returns a concrete alias whose vendor matches TargetVendorFamily(model, aliases)
// when model is not a recognized concrete model, otherwise model.
func ResolveAliasModelForVendor(model string, aliases []string) string {
	want := TargetVendorFamily(model, aliases)
	if want == "" || !isTierOrGenericAlias(model) && ModelVendorFamily(model) == want {
		return model
	}
	for _, a := range aliases {
		if !isTierOrGenericAlias(a) && ModelVendorFamily(a) == want {
			return a
		}
	}
	return model
}

// PlanWindowMatchesModel reports whether a provider-level plan window (w.Model == "") applies to model.
// Cross-vendor models are skipped; same-vendor, empty, and unknown-vendor models fail closed (true).
func PlanWindowMatchesModel(provider, model string) bool {
	provVendor := ProviderVendorFamily(provider)
	if provVendor == "" || strings.TrimSpace(model) == "" {
		return true
	}
	modelVendor := ModelVendorFamily(model)
	return modelVendor == "" || modelVendor == provVendor
}

// PoolProviderConflictsModel reports whether poolProvider's single vendor family conflicts with model's known vendor family.
func PoolProviderConflictsModel(poolProvider, model string, aliases []string) bool {
	provVendor := ProviderVendorFamily(poolProvider)
	if provVendor == "" || strings.TrimSpace(model) == "" {
		return false
	}
	targetVendor := TargetVendorFamily(model, aliases)
	return targetVendor != "" && targetVendor != provVendor
}

// WindowForModel reports whether usage window w measures model's use.
func WindowForModel(w proto.UsageWindow, model string) bool {
	if w.Model == "" {
		return true
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	named := strings.ToLower(strings.TrimSpace(w.Model))
	if strings.Contains(named, "-") && !strings.ContainsAny(named, " /") {
		return proto.SameLauncherModel(named, model)
	}
	if named == model || strings.Contains(model, named) || strings.Contains(named, model) {
		return true
	}
	for _, word := range strings.FieldsFunc(named, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(word) < 3 || modelGroupFiller[word] {
			continue
		}
		if strings.Contains(model, word) {
			return true
		}
	}
	return false
}

// AccountWindowForModel reports whether usage window w on account a applies to model.
func AccountWindowForModel(a proto.UsageAccount, w proto.UsageWindow, model string) bool {
	if CanonicalHeadroomProvider(a.Provider) != "antigravity" {
		if w.Model == "" {
			return PlanWindowMatchesModel(a.Provider, model)
		}
		return WindowForModel(w, model)
	}
	family := proto.ModelFamily(proto.ChannelModel{}, strings.TrimSpace(model))
	if family == "" {
		switch ModelVendorFamily(model) {
		case "gemini":
			family = "gemini"
		case "claude":
			family = "claude"
		case "openai":
			family = "gpt"
		}
	}
	switch a.AntigravityQuotaScope(w) {
	case "gemini":
		return family == "gemini"
	case "claude/gpt":
		return family == "claude" || family == "gpt"
	default:
		return w.Model == "" || model != "" && proto.SameLauncherModel(w.Model, model)
	}
}

// GatewayWindowAppliesToModel reports whether gateway inventory window w applies to model.
func GatewayWindowAppliesToModel(w proto.GatewayWindow, model string) bool {
	switch strings.ToLower(strings.TrimSpace(w.Scope)) {
	case "", "account":
		return true
	case "model":
		name := strings.TrimSpace(w.ScopedModel)
		return name != "" && WindowForModel(proto.UsageWindow{Model: name}, model)
	default:
		return false
	}
}

// GatewayModelAnswer is the account's answer for model, matching the id itself or a public alias the gateway reported.
// No base-name/effort inference is made without such an alias.
func GatewayModelAnswer(a proto.GatewayAccount, model string) (proto.GatewayModelAvailability, bool) {
	for _, answer := range a.ModelAvailability {
		if proto.SameLauncherModel(answer.Model, model) {
			return answer, true
		}
		for _, public := range answer.PublicModels {
			if proto.SameLauncherModel(public, model) {
				return answer, true
			}
		}
	}
	return proto.GatewayModelAvailability{}, false
}

// GatewayModelSelectableNow reports whether a gateway model availability answer lets work through now.
// Explicit yes/available answers are authoritative; a support-only entry (no selectable, state or capability
// answer) leaves readiness to the account's scheduling and cooldown fields. An explicit unknown, no,
// unsupported or other blocking state never counts.
func GatewayModelSelectableNow(m proto.GatewayModelAvailability, now time.Time) bool {
	if m.CooldownUntil.After(now) || m.AvailableAt.After(now) {
		return false
	}
	switch m.Selectable {
	case "", "yes":
	default: // no, unknown or an unrecognized value
		return false
	}
	switch m.State {
	case "", "available":
	default:
		return false
	}
	switch m.Capability {
	case "unsupported":
		return false
	case "unknown":
		return m.Selectable == "yes" || m.State == "available"
	default: // "" (not reported) or supported
		return true
	}
}

// PoolWindowsCoverInventory reports whether usage rows in accounts cover every enabled seat of (source, provider).
func PoolWindowsCoverInventory(accounts []proto.UsageAccount, inventory proto.GatewayAccounts, source, provider string) bool {
	provider = CanonicalHeadroomProvider(provider)
	for _, src := range inventory.Sources {
		if src.ID == source && (!src.Complete || src.Error != "") {
			return false
		}
	}
	for _, seat := range inventory.Accounts {
		if seat.Source != source || CanonicalHeadroomProvider(seat.Provider) != provider || seat.Status == "disabled" {
			continue
		}
		ref := seat.Source + ":" + seat.AccountID
		if seat.Stale || !slices.ContainsFunc(accounts, func(a proto.UsageAccount) bool {
			return CanonicalHeadroomProvider(a.Provider) == provider && a.Ref == ref
		}) {
			return false
		}
	}
	return true
}

// PoolWindowsCoverInventoryForModel additionally checks whether another enabled, fresh, non-cooling
// schedulable seat on the same gateway source explicitly reports model as selectable now (via Model or
// PublicModels) under the exact same eligibility rules as inventoryHeadroom. Seats without per-model
// availability answers never clear an exhausted pool block.
func PoolWindowsCoverInventoryForModel(accounts []proto.UsageAccount, inventory proto.GatewayAccounts, source, provider, model string, now time.Time) bool {
	provider = CanonicalHeadroomProvider(provider)
	if !PoolWindowsCoverInventory(accounts, inventory, source, provider) {
		return false
	}
	if model == "" {
		return true
	}
	for _, seat := range inventory.Accounts {
		if seat.Source != source || seat.Status == "disabled" || !seat.Schedulable || seat.Stale ||
			CanonicalHeadroomProvider(seat.Provider) == provider {
			continue
		}
		if seat.CooldownUntil != nil && seat.CooldownUntil.After(now) {
			continue
		}
		if len(seat.ModelAvailability) == 0 {
			continue
		}
		answer, found := GatewayModelAnswer(seat, model)
		if found && !answer.Stale && GatewayModelSelectableNow(answer, now) {
			return false
		}
	}
	return true
}

func textMentionedVendor(errText string) string {
	low := strings.ToLower(strings.TrimSpace(errText))
	if low == "" {
		return ""
	}
	found := ""
	tokens := strings.FieldsFunc(low, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_'
	})
	for _, tok := range tokens {
		v := ModelVendorFamily(tok)
		if v == "" {
			continue
		}
		if found == "" {
			found = v
		} else if found != v {
			return ""
		}
	}
	return found
}

// LimitSourceVendor attributes a usage-limit record, entry, or session to a single canonical vendor family,
// returning "" when the source vendor is unknown or spans multiple vendors.
func LimitSourceVendor(model, scope, errText string, limitFamilies []string) string {
	if len(limitFamilies) > 0 {
		famVendor := ""
		allKnown := true
		for _, f := range limitFamilies {
			low := strings.ToLower(strings.TrimSpace(f))
			var v string
			if pv, ok := strings.CutPrefix(low, "vendor:"); ok {
				if pv != "" && pv != "*" {
					v = pv
				}
			} else {
				v = ModelVendorFamily(strings.TrimPrefix(low, "model:"))
			}
			if v == "" {
				allKnown = false
				break
			}
			if famVendor == "" {
				famVendor = v
			} else if famVendor != v {
				return ""
			}
		}
		if allKnown && famVendor != "" {
			return famVendor
		}
	}
	if IsNativeAccountUsageLimitText(errText) || len(LimitFamilies(errText)) > 0 {
		if v := limitTextVendor(errText, scope); v != "" {
			return v
		}
	}
	return cmp.Or(ModelVendorFamily(model), limitTextVendor(errText, scope))
}

func limitTextVendor(errText, scope string) string {
	if v := textMentionedVendor(errText); v != "" {
		return v
	}
	low := strings.ToLower(strings.TrimSpace(errText))
	if strings.HasPrefix(low, "you've hit your ") || strings.HasPrefix(low, "you\u2019ve hit your ") {
		if strings.Contains(low, "session limit") || strings.Contains(low, "weekly limit") ||
			strings.Contains(low, "5-hour limit") || strings.Contains(low, "· resets") {
			return "claude"
		}
		if strings.Contains(low, "try again at") || strings.Contains(low, "upgrade to plus") ||
			strings.Contains(low, "codex_error_info") {
			return "openai"
		}
		lowScope := strings.ToLower(strings.TrimSpace(scope))
		if strings.HasPrefix(lowScope, "claude:") {
			return "claude"
		}
		if strings.HasPrefix(lowScope, "codex:") {
			return "openai"
		}
	}
	return ""
}

// VendorBlocksTarget reports whether a usage limit belonging to sourceVendor blocks targetModel.
// Both vendors must be known and distinct to allow the target; unknown source or target fails closed (true).
func VendorBlocksTarget(sourceVendor, targetModel string, targetAliases []string) bool {
	if sourceVendor == "" {
		return true
	}
	targetVendor := TargetVendorFamily(targetModel, targetAliases)
	if targetVendor == "" {
		return true
	}
	return sourceVendor == targetVendor
}

// LimitEntryBlocksTarget reports whether a single LimitModels entry ("vendor:*", "vendor:<v>", "model:<id>",
// or family name "opus"/"sonnet"/"haiku") blocks targetModel (with targetAliases).
func LimitEntryBlocksTarget(entry, targetModel string, targetAliases []string) bool {
	low := strings.ToLower(strings.TrimSpace(entry))
	if low == "" {
		return false
	}
	if v, ok := strings.CutPrefix(low, "vendor:"); ok {
		if v == "" || v == "*" {
			return true
		}
		return VendorBlocksTarget(v, targetModel, targetAliases)
	}
	if id, ok := strings.CutPrefix(low, "model:"); ok {
		if id == "" {
			return false
		}
		return exactQuotaBlocks(id, targetModel, targetAliases)
	}
	return limitFamilyBlocksTarget(low, targetModel, targetAliases)
}

func exactQuotaBlocks(limit, model string, aliases []string) bool {
	target, ambiguous := quotaModelIdentity(model, aliases)
	if ambiguous || target == "" || proto.SameLauncherModel(limit, target) ||
		!isTierOrGenericAlias(model) && MatchesModelAliases(limit, model, aliases) {
		return true
	}
	lv, tv := ModelVendorFamily(limit), ModelVendorFamily(target)
	if lv == "" || tv == "" {
		// Two qualified IDs in one otherwise unknown provider's namespace can still be distinguished.
		namespace, _, qualified := strings.Cut(limit, "/")
		return !qualified || !strings.HasPrefix(target, namespace+"/") || isTierOrGenericAlias(limit) || isTierOrGenericAlias(target)
	}
	if lv != tv {
		return false
	}
	if !isTierOrGenericAlias(limit) && !isTierOrGenericAlias(target) {
		return false
	}
	lf, tf := quotaClaudeFamilies(limit), quotaClaudeFamilies(target)
	return len(lf) == 0 || len(tf) == 0 || slices.ContainsFunc(lf, func(f string) bool { return slices.Contains(tf, f) })
}

func quotaClaudeFamilies(model string) []string {
	if normalizeModelLeaf(model) == "opusplan" {
		return []string{"opus", "sonnet"}
	}
	if f := claudeModelFamily(model); f != "" {
		return []string{f}
	}
	return nil
}

// LimitEntriesLeft returns the entries in entries not cleared by a passing answer from okModel.
// On single-model launchers (!multiModel), this preserves LimitFamiliesLeft semantics verbatim.
func LimitEntriesLeft(entries []string, okModel string, okAliases []string, multiModel bool) []string {
	if !multiModel {
		return LimitFamiliesLeft(entries, okModel)
	}
	if strings.TrimSpace(okModel) == "" {
		return slices.DeleteFunc(slices.Clone(entries), func(f string) bool {
			return strings.TrimSpace(f) == ""
		})
	}
	okVendor := TargetVendorFamily(okModel, okAliases)
	return slices.DeleteFunc(slices.Clone(entries), func(f string) bool {
		low := strings.ToLower(strings.TrimSpace(f))
		if low == "" {
			return true
		}
		if v, ok := strings.CutPrefix(low, "vendor:"); ok {
			if v == "*" {
				return okVendor != ""
			}
			return v != "" && okVendor == v
		}
		if id, ok := strings.CutPrefix(low, "model:"); ok {
			return exactQuotaModelsMatch(okModel, id, okAliases, nil)
		}
		return LimitFamilyMatchesModel(low, okModel, okAliases)
	})
}

// AccountLimitEntries derives matching limit entries for a persisted model-less AccountQuotaLimit,
// giving explicit or text-parsed Claude family limits precedence over whole-vendor entries.
func AccountLimitEntries(vendor, family, errText string) []string {
	if f := strings.ToLower(strings.TrimSpace(family)); f != "" {
		return []string{f}
	}
	if fams := LimitFamilies(errText); len(fams) > 0 {
		return fams
	}
	if v := AccountLimitVendor(vendor, "", errText); v != "" {
		return []string{"vendor:" + v}
	}
	return nil
}

// AccountLimitVendor reads persisted attribution, correcting rows written with a synthetic model's requested vendor.
func AccountLimitVendor(vendor, scope, errText string) string {
	if IsNativeAccountUsageLimitText(errText) {
		return cmp.Or(LimitSourceVendor("", "", errText, nil), CleanModel(vendor), LimitSourceVendor("", scope, errText, nil))
	}
	return cmp.Or(CleanModel(vendor), LimitSourceVendor("", scope, errText, nil))
}

// SharedAccountLimitIgnored reports whether a model-less AccountQuotaLimit does NOT apply to targetModel.
func SharedAccountLimitIgnored(multiModel bool, vendor, family, scope, errText string, nativeAccount bool, targetModel string, targetAliases []string) bool {
	vendor = AccountLimitVendor(vendor, scope, errText)
	entries := AccountLimitEntries(vendor, family, errText)
	if len(entries) > 0 && (multiModel || strings.TrimSpace(family) != "" || len(LimitFamilies(errText)) > 0) {
		for _, f := range entries {
			if LimitEntryBlocksTarget(f, targetModel, targetAliases) {
				return false
			}
		}
		return true
	}
	if vendor != "" && !VendorBlocksTarget(vendor, targetModel, targetAliases) {
		return true
	}
	return CrossVendorUsageLimitIgnored(multiModel, nativeAccount || vendor != "", "", scope, errText, entries, targetModel, targetAliases)
}

// MultiModelLimitKeys derives the LimitModels entry keys for one usage_limit failure on a non-AGY
// multi-model launcher so concurrent vendor/model limits on the same launcher, scope, and protocol
// are preserved independently.
func MultiModelLimitKeys(nativeAccount bool, model, scope, errText string, baseFamilies, modelAliases []string) []string {
	if len(baseFamilies) > 0 {
		return slices.Clone(baseFamilies)
	}
	if nativeAccount {
		srcVendor := cmp.Or(LimitSourceVendor("", "", errText, nil), TargetVendorFamily(model, modelAliases), LimitSourceVendor("", scope, errText, nil))
		if srcVendor != "" {
			return []string{"vendor:" + srcVendor}
		}
		return []string{"vendor:*"}
	}
	if m := ResolveQuotaModel(model, modelAliases); m != "" {
		return []string{"model:" + m}
	}
	if v := LimitSourceVendor("", "", errText, nil); v != "" {
		return []string{"vendor:" + v}
	}
	if ConfirmedUsageLimitText(errText) {
		return []string{"vendor:*"}
	}
	return nil
}

// CrossVendorUsageLimitIgnored reports whether a usage_limit record or entry does NOT apply to targetModel
// on a multi-model launcher. Single-model launchers and unknown source/target vendors stay fail-closed (false).
func CrossVendorUsageLimitIgnored(
	multiModel, nativeAccount bool,
	limitModel, limitScope, limitErr string,
	limitFamilies []string,
	targetModel string, targetAliases []string,
) bool {
	if !multiModel {
		return false
	}
	entries := MultiModelLimitKeys(nativeAccount, limitModel, limitScope, limitErr, limitFamilies, nil)
	return !slices.ContainsFunc(entries, func(entry string) bool { return LimitEntryBlocksTarget(entry, targetModel, targetAliases) })
}

// HasUnblockedVendorModel reports whether a launcher offering offeredModels still has at least one runnable
// model from a known vendor family unaffected by a usage_limit record. Unknown limit vendors fail closed (false).
func HasUnblockedVendorModel(limitModel, limitScope, limitErr string, limitFamilies []string, offeredModels []string) bool {
	entries := MultiModelLimitKeys(IsNativeAccountUsageLimitText(limitErr), limitModel, limitScope, limitErr, limitFamilies, nil)
	for _, m := range offeredModels {
		if len(entries) > 0 && ModelVendorFamily(m) != "" && !slices.ContainsFunc(entries, func(entry string) bool {
			return LimitEntryBlocksTarget(entry, m, nil)
		}) {
			return true
		}
	}
	return false
}
