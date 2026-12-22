package truth_test

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/dbpools/pooltest"
	"github.com/nwverse/persona/server/internal/assistant/matter/truth"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

type noWaits struct{}

func (noWaits) ReadWaits(context.Context, *truth.Projection) {}

// A matter that waits for a step of another one is settled in the transaction that also reads the jobs, which only the
// database knows. A job accounts for a wait for its whole matter. Whose step it is is not told, so a wait for one step is
// reported, as if there were no job, rather than never.
func TestMatterWaitsForAStepPostgres(t *testing.T) {
	if os.Getenv(dbtest.Env) == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, conn, _ := pooltest.OpenObserved(t, pooltest.Migrated(t, db.ManagerSet, false))
	ctx, start := t.Context(), time.Now().UTC().Truncate(time.Second)
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []db.TodoRow{{ID: "it"}, {ID: "whole"}, {ID: "first", PartOf: "whole"}, {ID: "next", PartOf: "whole"}} {
		r.Title, r.ItemType, r.CreatedAt, r.UpdatedAt = r.ID, db.ItemTypeTask, start, start
		if err := database.CreateTodo(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO todo_supervision(todo_id,supervisor) VALUES ('it','lead'),('whole','lead')`)
	exec(`INSERT INTO supervised_jobs(id,supervisor_id,todo_id,title,probe_kind,probe_target,dedup_key,enabled,observed_state)
 VALUES ('job','lead','next','Sync','builtin','target','key',false,'running')`)
	grace, at := new(truth.GraceTracker), start
	sweep := func(after time.Duration, dep string, live ...string) string {
		t.Helper()
		at = at.Add(after)
		s := truth.NewSweep(truth.Read(ctx, noWaits{}), at).WithGrace(grace)
		s.SetRoot("first", "whole")
		s.SetRoot("next", "whole")
		for _, id := range []string{"it", "whole", "first", "next"} {
			s.Observe(id, slices.Contains(live, id), time.Time{}, nil)
		}
		if dep != "" {
			s.WaitsFor("it", dep)
		}
		if err := s.Apply(ctx, database, "", func(string, string, string, string) {}); err != nil {
			t.Fatal(err)
		}
		state, _, err := database.MatterContract(ctx, "it")
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	for _, tc := range []struct {
		name, dep string
		live      []string
		job       bool // at work for the next step
		want      string
	}{
		{name: "a step nobody is on, the next one worked on", dep: "first", live: []string{"next"}, want: "violation"},
		{name: "a step that is worked on", dep: "first", live: []string{"first"}, want: "ok"},
		{name: "a whole matter with a step worked on", dep: "whole", live: []string{"next"}, want: "ok"},
		{name: "a whole matter with a job", dep: "whole", job: true, want: "ok"},
		{name: "a step nobody is on, the next one with a job", dep: "first", job: true, want: "violation"},
	} {
		if tc.job {
			exec(`UPDATE supervised_jobs SET enabled=true`)
		}
		if got := sweep(time.Minute, "", "it"); got != "ok" {
			t.Fatalf("%s: worked on, it is %s", tc.name, got)
		}
		if got := sweep(time.Minute, tc.dep, tc.live...); got != "ok" {
			t.Errorf("%s: %s at once", tc.name, got)
		}
		if got := sweep(truth.UnattendedGrace-time.Second, tc.dep, tc.live...); got != "ok" {
			t.Errorf("%s: %s within five minutes", tc.name, got)
		}
		if got := sweep(time.Second, tc.dep, tc.live...); got != tc.want {
			t.Errorf("%s: %s after five minutes, want %s", tc.name, got, tc.want)
		}
	}
}
