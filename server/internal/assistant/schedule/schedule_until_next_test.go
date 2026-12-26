package schedule

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A task that ends before a run does not make it (planDue turns it off instead), so nothing that says when it runs next
// lists that run: the apps' list, the hub's snapshot and what the assistant reads.
func TestNoNextRunAtOrAfterTheEnd(t *testing.T) {
	first := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
	if time.Until(first) < time.Minute {
		first = first.Add(time.Hour) // the hour must not turn while the test reads
	}
	runs := func(n int) []time.Time {
		out := make([]time.Time, n)
		for i := range out {
			out[i] = first.Add(time.Duration(i) * time.Hour)
		}
		return out
	}
	cron := Task{Repeat: RepeatCron, Cron: "0 * * * *"}
	daily := Task{Repeat: RepeatDaily, Time: first.Format("15:04")}
	interval := Task{Repeat: RepeatInterval, EveryMinutes: 60, At: first}
	for _, c := range []struct {
		name  string
		task  Task
		until time.Time
		next  bool
		runs  int // a cron task's next few
	}{
		{"cron, no end", cron, time.Time{}, true, CronRuns},
		{"cron, ends after two more runs", cron, first.Add(90 * time.Minute), true, 2},
		{"cron, ends as the second run comes", cron, first.Add(time.Hour), true, 1},
		{"cron, ends as the next run comes", cron, first, false, 0},
		{"cron, ends before the next run", cron, first.Add(-time.Second), false, 0},
		{"daily, no end", daily, time.Time{}, true, 0},
		{"daily, ends before the next run", daily, first.Add(-time.Second), false, 0},
		{"interval, ends after the next run", interval, first.Add(time.Second), true, 0},
		{"interval, ends before the next run", interval, first.Add(-time.Second), false, 0},
		{"a one-off has no end", Task{Repeat: RepeatOnce, At: first}, first.Add(-time.Second), true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			task := c.task
			task.ID, task.Title, task.Prompt, task.Enabled, task.Until = "t", "Report", "Look", true, c.until
			task.ArmedAt = first.Add(-24 * time.Hour)
			s, _, _ := skipFixture(t, task)
			want := time.Time{}
			if c.next {
				want = first
			}
			row := skipRequest(t, s, "GET", "", "", "", http.StatusOK)
			if !row.NextRun.Equal(want) || !row.Enabled || !row.Until.Equal(c.until) || !row.At.Equal(task.At) {
				t.Errorf("the list has next run %v, want %v: %+v", row.NextRun, want, row)
			}
			if row.CanSkipNext != (c.next && task.Repeat != RepeatOnce) {
				t.Errorf("can skip the next run: %v", row.CanSkipNext)
			}
			if len(row.NextRuns) != c.runs {
				t.Errorf("next runs %v, want the first %d", row.NextRuns, c.runs)
			}
			for i, at := range runs(len(row.NextRuns)) {
				if !row.NextRuns[i].Equal(at) {
					t.Errorf("next run %d is %v, want %v", i, row.NextRuns[i], at)
				}
			}
			if views := s.TaskViews(t.Context()); len(views) != 1 || task.Repeat != RepeatDaily && !views[0].At.Equal(want) {
				t.Errorf("the snapshot has %+v, want at %v", views, want)
			}
			said := s.DescribeSchedule(t.Context(), "")
			if task.Repeat != RepeatOnce && strings.Contains(said, ", next ") != c.next {
				t.Errorf("the assistant reads %q", said)
			}
			if said = stopsAt(task, time.UTC); strings.Contains(said, "does not run again") == (c.next || task.Repeat == RepeatOnce) {
				t.Errorf("the tools' reply says %q", said)
			}
		})
	}
}

// The scheduler still wakes for the run past the end: that is when it turns the task off (TestUntilExpiresADailyThatIsNotDueYet).
func TestTheSchedulerStillWakesPastTheEnd(t *testing.T) {
	now := time.Date(2026, 12, 26, 9, 30, 0, 0, time.UTC)
	next := now.Add(30 * time.Minute)
	sc := &Schedule{Tasks: []Task{{ID: "t", Repeat: RepeatCron, Cron: "0 * * * *", Enabled: true, Until: next.Add(-time.Minute)}}}
	asIs := func(_ context.Context, _ Task, at, _ time.Time) time.Time { return at }
	if got := sc.nextDue(t.Context(), now, time.UTC, asIs); !got.Equal(next) {
		t.Fatalf("it wakes at %v, want %v", got, next)
	}
}
