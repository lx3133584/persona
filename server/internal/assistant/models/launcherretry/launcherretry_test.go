package launcherretry

import (
	"maps"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)

func ago(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }

func TestAFailureIsCheckedAgainThreeTimes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		f       Failure
		longest time.Duration
		want    time.Time
	}{
		{"none", Failure{checkedAt: now}, time.Hour, time.Time{}},
		{"first", Failure{fails: 1, checkedAt: now}, time.Hour, now.Add(5 * time.Minute)},
		{"second", Failure{fails: 2, checkedAt: now}, time.Hour, now.Add(10 * time.Minute)},
		{"third", Failure{fails: 3, checkedAt: now}, time.Hour, now.Add(20 * time.Minute)},
		{"no wait is longer than the usual one", Failure{fails: 3, checkedAt: now}, 15 * time.Minute, now.Add(15 * time.Minute)},
		{"fourth", Failure{fails: 4, checkedAt: now}, time.Hour, time.Time{}},
		{"an unanswered check counts and is the last one", Failure{fails: 1, checkedAt: ago(30), miss: miss{1, now}}, time.Hour, now.Add(10 * time.Minute)},
		{"many unanswered checks", Failure{fails: 1, checkedAt: ago(30), miss: miss{90, now}}, time.Hour, time.Time{}},
		{"one more is due", Failure{fails: 4, checkedAt: ago(30), granted: ago(20)}, time.Hour, ago(20)},
		{"it was answered", Failure{fails: 4, checkedAt: ago(10), granted: ago(20)}, time.Hour, time.Time{}},
		{"it was not answered", Failure{fails: 3, checkedAt: ago(30), miss: miss{1, ago(10)}, granted: ago(20)}, time.Hour, time.Time{}},
	} {
		if got := tc.f.Due(tc.longest); !got.Equal(tc.want) {
			t.Errorf("%s: due %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestANewConnectionBringsOneMoreCheck(t *testing.T) {
	const gap = 10 * time.Minute
	for _, tc := range []struct {
		name     string
		f        Failure
		upgraded bool
		want     time.Time
	}{
		{"its checks are used up", Failure{fails: 4, checkedAt: ago(95)}, false, ago(85)},
		{"checked a moment ago", Failure{fails: 4, checkedAt: ago(1)}, false, now.Add(9 * time.Minute)},
		{"asked a moment ago", Failure{fails: 4, checkedAt: ago(95), miss: miss{1, ago(1)}}, false, now.Add(9 * time.Minute)},
		{"it has checks left", Failure{fails: 2, checkedAt: ago(1)}, false, time.Time{}},
		{"one is due already", Failure{fails: 4, checkedAt: ago(1), granted: now.Add(9 * time.Minute)}, false, time.Time{}},
		{"another build", Failure{fails: 4, checkedAt: ago(1)}, true, now},
		{"another build, one due later", Failure{fails: 3, checkedAt: ago(1), granted: now.Add(9 * time.Minute)}, true, now},
	} {
		if got := tc.f.Reconnected(now, gap, tc.upgraded); !got.Equal(tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMissesAreCopied(t *testing.T) {
	m := Misses{"work": {1, ago(5)}}
	was := maps.Clone(m)
	more := m.Add("work", now).Add("other", now)
	if more["work"] != (miss{2, now}) || more["other"] != (miss{1, now}) || !maps.Equal(m, was) {
		t.Fatalf("added: %v, from %v", more, m)
	}
	if left := more.Without("work"); len(left) != 1 || left.Without("other") != nil || len(more) != 2 || m.Without("none")["work"] != m["work"] || Misses(nil).Without("work") != nil {
		t.Fatalf("taken out: %v, from %v", left, more)
	}
	clean := func(s string) string { return strings.TrimSuffix(s, "!") }
	merged := m.Merge(Misses{"work!": {1, now}, "third!": {4, now}}, clean).Merge(Misses{"third": {2, now}}, clean)
	if !maps.Equal(merged, Misses{"work": {1, now}, "third": {4, now}}) || !maps.Equal(m, was) || Misses(nil).Merge(nil, clean) != nil {
		t.Fatalf("merged: %v, from %v", merged, m)
	}
}

func TestBuildChanged(t *testing.T) {
	b := Builds{}
	for i, step := range []struct {
		build string
		want  bool
	}{{"", false}, {"v1", false}, {"v1", false}, {"", false}, {"v2", true}, {"v2", false}} {
		if got := b.Changed("mac", step.build); got != step.want {
			t.Fatalf("connection %d with %q: changed %v", i+1, step.build, got)
		}
	}
	if b.Changed("other", "v9") {
		t.Fatal("another computer's build counted")
	}
}
