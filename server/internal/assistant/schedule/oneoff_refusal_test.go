package schedule

import (
	"context"
	"testing"
	"time"
)

// A one-off whose run never got to a conversation is sent once more later; not when what the run kept says its turn was
// refused for safety.
func TestOneOffRetryLeavesARefusedRun(t *testing.T) {
	for _, tc := range []struct {
		name, kept string
		again      bool
	}{
		{"it never got there", "the machine is offline", true},
		{"refused by its words", "API Error: 503 safety classifier refused", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, _, _ := newTransientHarness(t, "job", nil)
			at := time.Now().UTC().Add(-time.Hour)
			task := Task{ID: "job", Title: "Once", Prompt: "Check status", Repeat: RepeatOnce, At: at, LastRun: at, MachineID: "mac", CreatedBy: "assistant"}
			failed := ScheduleRun{ID: "run_0", Kind: "routine", RefID: task.ID, Due: at, At: at, Status: RunFailed, Error: tc.kept}
			c.sched.Tasks, c.sched.Runs = []Task{task}, []ScheduleRun{failed}
			w := DelayedWait{ID: "oneoff", Kind: DelayedOneOffRetry, At: at, OneOff: &oneOffRetryWait{Run: failed}}
			if err := c.PersistScheduledRetry(ctx, w); err != nil {
				t.Fatal(err)
			}
			if _, due, err := c.scheduledLimitRetryDue(ctx, w); err != nil || due != tc.again {
				t.Fatalf("sent again %t (%v), want %t", due, err, tc.again)
			}
			if tc.again {
				return
			}
			c.RunScheduledLimitRetry(ctx, w, true)
			if doc, err := c.ReadDelayedWaits(ctx); err != nil || len(doc.Waits) != 0 {
				t.Errorf("the wait remains: %+v, %v", doc.Waits, err)
			}
		})
	}
}
