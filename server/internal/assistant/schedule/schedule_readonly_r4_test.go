package schedule

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
)

func TestTaskViewsReadOnlyDoNotInitializeOrUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name      string
		oldPrompt bool
	}{
		{name: "cold empty schedule"},
		{name: "expired legacy default template", oldPrompt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeHub().withMachine()
			st := &platformtest.MemStore{}
			if tc.oldPrompt {
				tasks := TasksFrom(DefaultRoutines(i18n.En), nil)
				tasks[0].Prompt = prompts.FormerMorningRoutines()[0]
				if err := st.PutSetting(context.Background(), TasksKey, tasks); err != nil {
					t.Fatal(err)
				}
			}
			c := newServiceVia(t, host, host, st)
			before := st.Puts()
			ctx := models.WithLauncherViewMemo(context.Background())
			if views := c.TaskViews(ctx); views == nil {
				t.Fatal("read-only task view was unavailable")
			}
			if got := st.Puts(); got != before {
				t.Fatalf("synchronous read-only task view wrote %d settings", got-before)
			}
			time.Sleep(50 * time.Millisecond)
			if got := st.Puts(); got != before {
				t.Fatalf("asynchronous read-only task view wrote %d settings", got-before)
			}
		})
	}
}
