package externalbindingadapt

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestPolicy_RE2RegexValidationCanonicalizationAndLimits(t *testing.T) {
	in := assistantwire.ExternalPolicy{
		PreFilter: &assistantwire.ExternalPreFilter{
			ContentRegexes: []string{"  (?i)review\\s+needed ", `(?i)review\s+needed`, `^patch-\d+$`},
			URLRegexes:     []string{`^https://git\.example\.com/[^/]+/[^/]+/pull/\d+`},
			Exclude: &assistantwire.ExternalPreFilterExclude{
				ContentRegexes: []string{`(?i)\bwip\b`},
				URLRegexes:     []string{`^https://draft\.example\.com/`},
			},
		},
	}

	got, err := Policy(in)
	if err != nil {
		t.Fatalf("Policy rejected valid RE2 filters: %v", err)
	}
	wantContent := []string{`(?i)review\s+needed`, `^patch-\d+$`}
	if !slices.Equal(got.PreFilter.ContentRegexes, wantContent) {
		t.Fatalf("ContentRegexes = %#v, want %#v", got.PreFilter.ContentRegexes, wantContent)
	}
	wantURL := []string{`^https://git\.example\.com/[^/]+/[^/]+/pull/\d+`}
	if !slices.Equal(got.PreFilter.URLRegexes, wantURL) {
		t.Fatalf("URLRegexes = %#v, want %#v", got.PreFilter.URLRegexes, wantURL)
	}
	if got.PreFilter.Exclude == nil || !slices.Equal(got.PreFilter.Exclude.ContentRegexes, []string{`(?i)\bwip\b`}) ||
		!slices.Equal(got.PreFilter.Exclude.URLRegexes, []string{`^https://draft\.example\.com/`}) {
		t.Fatalf("Exclude regexes mismatch: %+v", got.PreFilter.Exclude)
	}

	// Invalid RE2 syntax must be rejected.
	for name, bad := range map[string]assistantwire.ExternalPolicy{
		"invalid_content_re": {PreFilter: &assistantwire.ExternalPreFilter{ContentRegexes: []string{"[unclosed"}}},
		"invalid_url_re":     {PreFilter: &assistantwire.ExternalPreFilter{URLRegexes: []string{"(?P<bad"}}},
		"invalid_exclude_re": {PreFilter: &assistantwire.ExternalPreFilter{Exclude: &assistantwire.ExternalPreFilterExclude{ContentRegexes: []string{"("}}}},
		"empty_regex":        {PreFilter: &assistantwire.ExternalPreFilter{ContentRegexes: []string{"   "}}},
		"control_char_regex": {PreFilter: &assistantwire.ExternalPreFilter{URLRegexes: []string{"abc\ndef"}}},
		"oversized_regex":    {PreFilter: &assistantwire.ExternalPreFilter{ContentRegexes: []string{strings.Repeat("a", 513)}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Policy(bad); err == nil {
				t.Fatalf("expected Policy(%s) to fail validation", name)
			}
		})
	}

	// More than 16 patterns must be rejected.
	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf(`^item-%d$`, i)
	}
	if _, err := Policy(assistantwire.ExternalPolicy{PreFilter: &assistantwire.ExternalPreFilter{ContentRegexes: tooMany}}); err == nil {
		t.Fatal("expected Policy to reject >16 content_regexes")
	}
	if _, err := Policy(assistantwire.ExternalPolicy{PreFilter: &assistantwire.ExternalPreFilter{URLRegexes: tooMany}}); err == nil {
		t.Fatal("expected Policy to reject >16 url_regexes")
	}
}

func TestWatchRuleWrite_Validation(t *testing.T) {
	req := assistantwire.ExternalWatchRuleWriteRequest{
		Title: "PR Review Watch",
		ExternalRef: assistantwire.ExternalRuleRef{
			Provider:  "lark",
			Container: &assistantwire.ExternalRuleRefNode{Kind: "chat", ID: "oc_team_1"},
		},
		PreFilter: assistantwire.ExternalRulePreFilter{
			URLRegexes: []string{`^https://git\.example\.com/.*/pull/\d+`},
		},
		OnMatch: assistantwire.ExternalWatchRuleActionWake,
		Status:  assistantwire.ExternalWatchRuleStatusPaused,
	}
	got, err := WatchRuleWrite(req, false)
	if err != nil {
		t.Fatalf("WatchRuleWrite failed: %v", err)
	}
	if got.Status != assistantwire.ExternalWatchPaused {
		t.Fatalf("Status = %q, want paused", got.Status)
	}

	req.Status = assistantwire.ExternalWatchRuleStatusCompleted
	if _, err := WatchRuleWrite(req, false); err == nil {
		t.Fatal("expected WatchRuleWrite(allowCompleted=false) to reject completed status")
	}
	if gotCompleted, err := WatchRuleWrite(req, true); err != nil || gotCompleted.Status != assistantwire.ExternalWatchCompleted {
		t.Fatalf("expected WatchRuleWrite(allowCompleted=true) to preserve completed status, got (%+v, %v)", gotCompleted, err)
	}
}
