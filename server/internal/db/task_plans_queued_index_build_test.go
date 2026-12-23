package db

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// queuedIndexDatabase is a manager's database as its start opens it, with two plans.
func queuedIndexDatabase(t *testing.T) (*DB, string) {
	t.Helper()
	url := migratedDatabase(t, ManagerSet)
	d, err := Open(t.Context(), url, ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if _, err := d.pool.Exec(t.Context(), `INSERT INTO task_plans (id, conversation, tasks, state)
		VALUES ('held', 'c', '[{"todo_id":"a","queue":{}}]', 'started'), ('other', 'c', '[]', 'started')`); err != nil {
		t.Fatal(err)
	}
	return d, url
}

// wantQueuedIndex asks the catalog itself whether schema's task_plans has the index.
func wantQueuedIndex(t *testing.T, d *DB, want bool) {
	t.Helper()
	wantQueuedIndexIn(t, d, "public", want)
}

func wantQueuedIndexIn(t *testing.T, d *DB, schema string, want bool) {
	t.Helper()
	var got bool
	if err := d.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = to_regclass($1 || '.task_plans') AND c.relname = 'task_plans_queued' AND i.indisvalid AND i.indisready
		AND pg_get_expr(i.indpred, i.indrelid) LIKE 'jsonb_path_exists(tasks, %')`, schema).Scan(&got); err != nil || got != want {
		t.Fatalf("%s.task_plans has the index: %v (%v), want %v", schema, got, err, want)
	}
}

func buildQueuedIndex(t *testing.T, d *DB, want bool) {
	t.Helper()
	if built, err := d.BuildTaskPlansQueuedIndex(t.Context()); err != nil || built != want {
		t.Fatalf("built: %v (%v), want %v", built, err, want)
	}
	wantQueuedIndex(t, d, true)
}

// holdPlans is a transaction that ran sql and stays open until release.
func holdPlans(t *testing.T, d *DB, sql string) (release func()) {
	t.Helper()
	tx, err := d.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }
	t.Cleanup(release)
	if _, err := tx.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
	return release
}

// waitForLock returns once a statement like query waits for a lock.
func waitForLock(t *testing.T, d *DB, query string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var waits bool
		if err := d.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname = current_database()
			AND pid <> pg_backend_pid() AND wait_event_type = 'Lock' AND query LIKE $1)`, query).Scan(&waits); err != nil {
			t.Fatalf("nothing like %q waits for a lock: %v", query, err)
		}
		if waits {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("nothing like %q waits for a lock", query)
		case <-tick.C:
		}
	}
}

const holdPlan = `UPDATE task_plans SET updated_at = now() WHERE id = 'held'`

// Opening a database never builds the index, so no start waits for it there; the lookups answer without it, and once it
// is there it is found without the table's lock.
func TestTaskPlansQueuedIndexIsBuiltApartFromTheMigrations(t *testing.T) {
	d, url := queuedIndexDatabase(t)
	wantQueuedIndex(t, d, false)
	lookup := func() {
		t.Helper()
		all, err := d.TaskPlansQueued(t.Context(), time.Now().Add(time.Hour))
		one, err1 := d.TaskPlansQueuedForTodo(t.Context(), "a")
		many, err2 := d.TaskPlansQueuedForTodos(t.Context(), []string{"a"})
		if err := errors.Join(err, err1, err2); err != nil || len(all) != 1 || len(one) != 1 || len(many) != 1 {
			t.Fatalf("lookups: %d, %d, %d plans (%v), want one each", len(all), len(one), len(many), err)
		}
	}
	lookup()
	buildQueuedIndex(t, d, true)
	lookup()
	defer holdPlans(t, d, holdPlan)()
	buildQueuedIndex(t, d, false)
	again, err := Open(t.Context(), url, ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	buildQueuedIndex(t, again, false)
}

// While a transaction keeps the table, the build gives up by itself: the writers that queued up behind it go on though
// the table is still kept, nothing of the index is left, and the next try builds it.
func TestTaskPlansQueuedIndexBuildGivesUpOnAKeptTable(t *testing.T) {
	d, _ := queuedIndexDatabase(t)
	release := holdPlans(t, d, holdPlan)
	built := make(chan error, 1)
	go func() {
		_, err := d.BuildTaskPlansQueuedIndex(t.Context())
		built <- err
	}()
	waitForLock(t, d, `CREATE INDEX task_plans_queued%`)
	ctx, cancel := context.WithTimeout(t.Context(), 14*time.Second) // a manager's writes fail after 15 s
	defer cancel()
	if _, err := d.pool.Exec(ctx, `UPDATE task_plans SET updated_at = now() WHERE id = 'other'`); err != nil {
		t.Fatalf("a writer behind the build: %v", err)
	}
	if err := <-built; err == nil || !strings.Contains(err.Error(), "lock timeout") {
		t.Fatalf("the build on a kept table: %v, want it to give up on the lock", err)
	}
	wantQueuedIndex(t, d, false)
	release()
	buildQueuedIndex(t, d, true)
}

// A build cut off while it waits, for the table or for its turn, leaves nothing and does not stand in the next one's way.
func TestTaskPlansQueuedIndexBuildCutOffLeavesNothing(t *testing.T) {
	for name, c := range map[string]struct{ hold, waits string }{
		"for the table": {holdPlan, `CREATE INDEX task_plans_queued%`},
		"for its turn":  {`SELECT pg_advisory_xact_lock(424242)`, `SELECT pg_advisory_xact_lock($1)`},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := queuedIndexDatabase(t)
			release := holdPlans(t, d, c.hold)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			built := make(chan error, 1)
			go func() {
				_, err := d.BuildTaskPlansQueuedIndex(ctx)
				built <- err
			}()
			waitForLock(t, d, c.waits)
			cancel()
			if err := <-built; err == nil {
				t.Fatal("a build cut off reports no error")
			}
			release()
			wantQueuedIndex(t, d, false)
			buildQueuedIndex(t, d, true)
		})
	}
}

// Starts may overlap: one builds the index, the others find it, none fails.
func TestTaskPlansQueuedIndexBuildersAtOnce(t *testing.T) {
	d, url := queuedIndexDatabase(t)
	type result struct {
		built bool
		err   error
	}
	const builders = 5
	release := holdPlans(t, d, `SELECT pg_advisory_xact_lock(424242)`) // so that all of them found no index
	results := make(chan result, builders)
	for range builders {
		go func() {
			built, err := d.BuildTaskPlansQueuedIndex(t.Context())
			results <- result{built, err}
		}()
	}
	opened := make(chan error, 1)
	go func() {
		start, err := Open(t.Context(), url, ManagerSet)
		if err == nil {
			start.Close()
		}
		opened <- err
	}()
	waitForLock(t, d, `SELECT pg_advisory_xact_lock($1)`)
	release()
	made := 0
	for range builders {
		r := <-results
		if r.err != nil {
			t.Errorf("a builder next to others: %v", r.err)
		}
		if r.built {
			made++
		}
	}
	if err := <-opened; err != nil {
		t.Errorf("a start next to the builders: %v", err)
	}
	if made != 1 {
		t.Errorf("%d builders say they built it, want one", made)
	}
	wantQueuedIndex(t, d, true)
}

const queuedIndexDDL = `CREATE INDEX task_plans_queued ON task_plans (id) WHERE jsonb_path_exists(tasks, '$[*].queue ? (@.type() == "object")')`

// Only the index as the lookups need it, on the table they read, counts as there. Anything else under its name is an
// error and stays; how to remove it is said only of an index of that table, never of somebody else's object.
func TestTaskPlansQueuedIndexOtherUnderItsName(t *testing.T) {
	const where, invalid = ` WHERE ` + taskPlanHasQueueSQL, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'task_plans_queued'::regclass`
	for name, c := range map[string]struct {
		make []string
		says string
		free string // what makes way for the index
		drop bool   // the error says to drop it
	}{
		"no condition":      {[]string{`CREATE INDEX task_plans_queued ON task_plans (id)`}, "another definition", `DROP INDEX public.task_plans_queued`, true},
		"another condition": {[]string{`CREATE INDEX task_plans_queued ON task_plans (id) WHERE jsonb_path_exists(tasks, '$[*].queue')`}, "another definition", `DROP INDEX public.task_plans_queued`, true},
		"another column":    {[]string{`CREATE INDEX task_plans_queued ON task_plans (conversation)` + where}, "another definition", `DROP INDEX public.task_plans_queued`, true},
		"more columns":      {[]string{`CREATE INDEX task_plans_queued ON task_plans (id, state)` + where}, "another definition", `DROP INDEX public.task_plans_queued`, true},
		"not valid":         {[]string{queuedIndexDDL, invalid}, "not valid", `DROP INDEX public.task_plans_queued`, true},
		"another table's":   {[]string{`CREATE INDEX task_plans_queued ON todos (id)`}, "index task_plans_queued on todos", `ALTER INDEX task_plans_queued RENAME TO todos_work`, false},
		"a table":           {[]string{`CREATE TABLE task_plans_queued (id int)`}, "table task_plans_queued", `ALTER TABLE task_plans_queued RENAME TO queued_work`, false},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := queuedIndexDatabase(t)
			for _, sql := range c.make {
				if _, err := d.pool.Exec(t.Context(), sql); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				built, err := d.BuildTaskPlansQueuedIndex(t.Context())
				if built || err == nil || !strings.Contains(err.Error(), c.says) {
					t.Fatalf("built %v, %v; want an error that says %q", built, err, c.says)
				}
				if strings.Contains(err.Error(), "DROP INDEX public.task_plans_queued;") != c.drop || !c.drop && strings.Contains(err.Error(), "DROP") {
					t.Fatalf("says how to drop it: want %v: %v", c.drop, err)
				}
			}
			if _, err := d.pool.Exec(t.Context(), c.free); err != nil {
				t.Fatalf("what had the name is gone: %v", err)
			}
			buildQueuedIndex(t, d, true)
			buildQueuedIndex(t, d, false)
		})
	}
}

// A task_plans of another schema on the search path may have the very same index: it is not the one the lookups use.
func TestTaskPlansQueuedIndexOfAnotherSchema(t *testing.T) {
	d, url := queuedIndexDatabase(t)
	for _, sql := range []string{`CREATE SCHEMA archive`, `CREATE TABLE archive.task_plans (LIKE public.task_plans INCLUDING ALL)`,
		strings.Replace(queuedIndexDDL, "ON task_plans", "ON archive.task_plans", 1)} {
		if _, err := d.pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	both, err := Attach(t.Context(), url+"&search_path=public,archive", ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	defer both.Close()
	buildQueuedIndex(t, both, true)
	wantQueuedIndexIn(t, d, "archive", true)
	if _, err := d.pool.Exec(t.Context(), `DROP INDEX archive.task_plans_queued`); err != nil {
		t.Fatal(err)
	}
	buildQueuedIndex(t, both, false) // still there, and the other schema's is not missed
	wantQueuedIndexIn(t, d, "archive", false)
}

// The limit is one for the whole attempt: a builder that waits for its turn has no more of it for that.
func TestTaskPlansQueuedIndexLimitCoversTheTurn(t *testing.T) {
	d, _ := queuedIndexDatabase(t)
	release := holdPlans(t, d, `SELECT pg_advisory_xact_lock(424242)`)
	began := time.Now()
	built, err := d.BuildTaskPlansQueuedIndex(t.Context())
	if took := time.Since(began); built || err == nil || took > taskPlansQueuedIndexLimit+1500*time.Millisecond {
		t.Fatalf("built %v (%v) after %s, want it to give up after %s", built, err, took, taskPlansQueuedIndexLimit)
	}
	release()
	buildQueuedIndex(t, d, true)
}

// commitGate passes connections on to a database until one is to commit a build: nothing passes there from then on, but
// for the commit itself when forward says so.
type commitGate struct {
	url     string
	reached chan struct{} // closed when a build is to be committed
}

func newCommitGate(t *testing.T, raw string, forward bool) *commitGate {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	server := u.Host
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	u.Host = l.Addr().String()
	g := &commitGate{url: u.String(), reached: make(chan struct{})}
	var once sync.Once
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			db, err := net.Dial("tcp", server)
			if err != nil {
				_ = client.Close()
				return
			}
			t.Cleanup(func() { _, _ = client.Close(), db.Close() })
			var cut atomic.Bool // nothing passes any more; the server sees an open, silent connection
			go func() {
				buf, building := make([]byte, 1<<16), false
				for {
					n, err := client.Read(buf)
					if err != nil {
						if !cut.Load() {
							_ = db.Close()
						}
						return
					}
					// A message is its kind, its length in 4 bytes and what it says: here the statement itself, not the look
					// for the index, which has the words in it too.
					building = building || n > 5 && bytes.HasPrefix(buf[5:n], []byte("CREATE INDEX task_plans_queued"))
					if building && bytes.Contains(buf[:n], []byte("commit\x00")) {
						cut.Store(true)
						if forward {
							_, _ = db.Write(buf[:n])
						}
						once.Do(func() { close(g.reached) })
						continue
					}
					if !cut.Load() {
						_, _ = db.Write(buf[:n])
					}
				}
			}()
			go func() {
				buf := make([]byte, 1<<16)
				for {
					n, err := db.Read(buf)
					if err != nil {
						return
					}
					if !cut.Load() {
						_, _ = client.Write(buf[:n])
					}
				}
			}()
		}
	}()
	return g
}

// throughGate builds the index behind a commitGate and says how long a writer that comes at the commit is held up.
func throughGate(t *testing.T, d *DB, url string, forward bool) (built bool, err error, writer time.Duration) {
	t.Helper()
	g := newCommitGate(t, url, forward)
	gated, err := Attach(t.Context(), g.url, ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gated.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 14*time.Second) // a manager's writes fail after 15 s
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		built, err = gated.BuildTaskPlansQueuedIndex(ctx)
	}()
	select {
	case <-g.reached:
	case <-ctx.Done():
		t.Fatal("the build got to no commit")
	}
	began := time.Now()
	if _, err := d.pool.Exec(ctx, `UPDATE task_plans SET updated_at = now() WHERE id = 'other'`); err != nil {
		t.Errorf("a writer behind the build: %v", err)
	}
	writer = time.Since(began)
	<-done
	return built, err, writer
}

// A client cut off between the build and its commit holds the table's lock on the server: the server lets go by itself,
// and what came of the build is not claimed to be known.
func TestTaskPlansQueuedIndexCommitThatDoesNotArrive(t *testing.T) {
	d, url := queuedIndexDatabase(t)
	built, err, writer := throughGate(t, d, url, false)
	if built || err == nil || !strings.Contains(err.Error(), "may still appear") {
		t.Errorf("built %v, %v; want an error that does not claim to know", built, err)
	}
	if writer > taskPlansQueuedIndexLimit+time.Second {
		t.Errorf("a writer was held up for %s, want at most %s", writer, taskPlansQueuedIndexLimit)
	}
	wantQueuedIndex(t, d, false)
	buildQueuedIndex(t, d, true)
}

// A commit whose answer got lost did build the index, and that is what is said.
func TestTaskPlansQueuedIndexCommitAnswerLost(t *testing.T) {
	d, url := queuedIndexDatabase(t)
	built, err, _ := throughGate(t, d, url, true)
	if !built || err != nil {
		t.Errorf("built %v, %v; want it found built", built, err)
	}
	wantQueuedIndex(t, d, true)
}

// Whoever deploys reads from the start's log whether the index is there, and if not, why and what comes next.
func TestTaskPlansQueuedIndexAtStart(t *testing.T) {
	d, _ := queuedIndexDatabase(t)
	start := func() string {
		var log strings.Builder
		d.EnsureTaskPlansQueuedIndex(t.Context(), func(format string, args ...any) { fmt.Fprintf(&log, format+"\n", args...) })
		return log.String()
	}
	release := holdPlans(t, d, holdPlan)
	if log := start(); !strings.HasPrefix(log, "database: index task_plans_queued NOT built, after ") || !strings.Contains(log, "lock timeout") ||
		!strings.HasSuffix(log, "serves without it, and finding queued tasks stays slow; its next start tries again\n") {
		t.Errorf("a start on a kept table logs %q", log)
	}
	wantQueuedIndex(t, d, false)
	release()
	if log := start(); !strings.HasPrefix(log, "database: index task_plans_queued built, in ") {
		t.Errorf("the next start logs %q", log)
	}
	wantQueuedIndex(t, d, true)
	if log := start(); log != "database: index task_plans_queued is there\n" {
		t.Errorf("a start that finds the index logs %q", log)
	}
}
