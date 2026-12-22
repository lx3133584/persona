package usagelimit

import "testing"

func TestQuotaConvergence(t *testing.T) {
	const sonnet, opus, gemini, otherGemini = "claude-sonnet-4-6", "claude-opus-4-6", "gemini-4-neon", "gemini-2.5-pro"
	const exact = "model:" + gemini
	for _, tc := range []struct {
		entry, model string
		aliases      []string
		block, clear bool
	}{
		{exact, "", nil, true, false},
		{exact, "custom-alias", nil, true, false},
		{exact, gemini, nil, true, true},
		{exact, otherGemini, nil, false, false},
		{exact, opus, nil, false, false},
		{exact, "sonnet", []string{gemini}, true, true},
		{exact, "sonnet", []string{gemini, sonnet}, true, false},
		{"sonnet", "sonnet", []string{gemini, sonnet}, true, false},
		{"sonnet", "sonnet", []string{opus, sonnet}, true, false},
		{"sonnet", "sonnet", []string{gemini}, false, false},
		{"sonnet", "sonnet", []string{sonnet}, true, true},
		{"vendor:claude", "sonnet", []string{gemini, sonnet}, true, false},
		{"vendor:claude", gemini, nil, false, false},
	} {
		if got := LimitEntryBlocksTarget(tc.entry, tc.model, tc.aliases); got != tc.block {
			t.Errorf("%s targeting %q %v: block=%v, want %v", tc.entry, tc.model, tc.aliases, got, tc.block)
		}
		if got := len(LimitEntriesLeft([]string{tc.entry}, tc.model, tc.aliases, true)) == 0; got != tc.clear {
			t.Errorf("%s after OK from %q %v: clear=%v, want %v", tc.entry, tc.model, tc.aliases, got, tc.clear)
		}
	}
	if got := LimitSourceVendor(gemini, "claude:scope-a", "You've hit your Claude weekly limit · resets 5pm (UTC)", nil); got != "claude" {
		t.Errorf("Claude weekly text with a Gemini request attributed to %q", got)
	}
}
