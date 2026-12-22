package usagelimit

import "testing"

func TestQuotaReplayRegression(t *testing.T) {
	const opus, sonnet, haiku, gemini = "claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5", "gemini-4-neon"
	for _, c := range []struct {
		limit, target string
		aliases       []string
		want          bool
	}{
		{opus, "opusplan", []string{"opusplan"}, true}, {sonnet, "opusplan", []string{"opusplan"}, true}, {haiku, "opusplan", nil, false},
		{opus, "opus", nil, true}, {sonnet, "sonnet", nil, true}, {haiku, "haiku", nil, true},
		{opus, "sonnet", nil, false}, {opus, "claude-opus-4-5", nil, false}, {opus, gemini, nil, false},
		{opus, "opus", []string{"claude-opus-4-5"}, false}, {opus, "opus", []string{gemini}, false},
		{"opus", opus, nil, true}, {"opus", sonnet, nil, false}, {"opus", "gpt-5.4", nil, false},
		{"default", opus, nil, true}, {"custom-limit", gemini, nil, true}, {gemini, "inherit", nil, true},
	} {
		if got := LimitEntryBlocksTarget("model:"+c.limit, c.target, c.aliases); got != c.want {
			t.Errorf("limit %q targeting %q %v = %v, want %v", c.limit, c.target, c.aliases, got, c.want)
		}
	}
	if got := MultiModelLimitKeys(false, "opus", "", "usage_limit_exceeded", nil, []string{"opus", gemini}); len(got) != 1 || got[0] != "model:"+gemini {
		t.Errorf("known remap recorded %v, want model:%s", got, gemini)
	}
}
