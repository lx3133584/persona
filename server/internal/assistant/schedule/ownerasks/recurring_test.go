package ownerasks

import "testing"

// TestRecurringCreateColloquial is the bug this slice started from: the owner said
// "至少一个小时要去巡视一遍" in the very turn the model scheduled a 1h follow-up, and the server's own check did not
// recognize it — so a phone card interrupted a request the owner had just made. The span-and-count forms are the
// owner's words; a one-off ("帮我看看部署进展", "一小时后看一次") and a past report ("一小时前看过一次") stay as they
// were, so a model's own guess still gets its card.
func TestRecurringCreateColloquial(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"至少一个小时要去巡视一遍", true},
		{"一小时巡检一次部署", true},
		{"两个小时看一次线上状态", true},
		{"隔一个小时帮我查一遍", true},
		{"每隔30分钟帮我巡检一次部署", true},
		{"每小时看看部署", true},
		{"run a check hourly", true},
		{"帮我看看部署进展", false},
		{"帮我看看部署好了没有", false},
		{"帮我看看这个 PR 进展怎么样", false},
		{"Check why CI failed", false},
		{"一小时后看一次", false},
		{"一小时前看过一次", false},
		{"今天下午三点提醒我看一下", false},
	} {
		if got := RecurringCreate(tc.text, ""); got != tc.want {
			t.Errorf("RecurringCreate(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}
