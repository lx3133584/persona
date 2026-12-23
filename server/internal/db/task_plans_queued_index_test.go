package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const taskPlansQueuedIndex = "task_plans_queued"

// The lookups as they were before the partial index: the answers they give are the contract.
const (
	taskPlansQueuedBefore = `SELECT id, conversation, tasks, state, created_at, updated_at FROM task_plans
		WHERE state IN ('started', 'dismissed')
		AND (updated_at >= $1 OR jsonb_path_exists(tasks, '$[*].queue ? (@.type() == "object")')) ORDER BY updated_at, id`
	taskPlansQueuedForTodoBefore = `SELECT id, conversation, tasks, state, created_at, updated_at FROM task_plans
		WHERE state = 'started' AND jsonb_path_exists(tasks, '$[*] ? (@.todo_id == $id && @.queue.type() == "object")',
			jsonb_build_object('id', $1::text)) ORDER BY updated_at, id`
	taskPlansQueuedForTodosBefore = `SELECT id, conversation, tasks, state, created_at, updated_at FROM task_plans p
		WHERE p.state = 'started' AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(
				CASE WHEN jsonb_typeof(p.tasks) = 'array' THEN p.tasks ELSE '[]'::jsonb END
			) task
			WHERE task->>'todo_id' = ANY($1) AND jsonb_typeof(task->'queue') = 'object'
		) ORDER BY p.updated_at, p.id`
)

// openWithQueuedIndex is open with the index the lookups are fast with.
func openWithQueuedIndex(t *testing.T) *DB {
	t.Helper()
	d := open(t)
	if _, err := d.BuildTaskPlansQueuedIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	return d
}

// The queued plans are looked up again and again while started plans only accumulate: no lookup may unpack the tasks of
// the plans without a queue, whichever way Postgres plans the prepared statement. Tasks are stored out of line, so
// unpacking them reads several buffers a plan; going through the plans' own rows alone reads far fewer than one.
func TestTaskPlansQueuedLookupsReadOnlyQueuedPlans(t *testing.T) {
	d, ctx := openWithQueuedIndex(t), t.Context()
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	const queued, plain = 8, 2000
	reads := regexp.MustCompile(`Buffers: shared(?: hit=(\d+))?(?: read=(\d+))?`)
	if _, err := tx.Exec(ctx, `INSERT INTO task_plans (id, conversation, tasks, state)
		SELECT 'plan_reads_'||g, 'reads', jsonb_build_array(jsonb_build_object('todo_id', 'todo_reads_'||g,
			'prompt', (SELECT string_agg(md5((g*1000+j)::text), ' ') FROM generate_series(1, 160) j))
			|| CASE WHEN g <= $1 THEN '{"queue":{"key":"reconnect"}}'::jsonb ELSE '{}'::jsonb END), 'started'
		FROM generate_series(1, $2::int) g`, queued, queued+plain); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `ANALYZE task_plans`); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		if _, err := tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode); err != nil {
			t.Fatal(err)
		}
		for name, c := range map[string]struct {
			sql string
			arg any
		}{
			"all":  {taskPlansQueuedSQL, time.Now().AddDate(10, 0, 0)}, // none updated since: only those with a queue
			"one":  {taskPlansQueuedForTodoSQL, "todo_reads_3"},
			"many": {taskPlansQueuedForTodosSQL, []string{"todo_reads_3", "todo_reads_500"}},
		} {
			rows, err := tx.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS, TIMING OFF) `+c.sql, c.arg)
			if err != nil {
				t.Fatal(err)
			}
			lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			plan := strings.Join(lines, "\n")
			m := reads.FindStringSubmatch(plan)
			if m == nil {
				t.Fatalf("no buffers in the plan:\n%s", plan)
			}
			hit, _ := strconv.Atoi(m[1])
			read, _ := strconv.Atoi(m[2])
			if !strings.Contains(plan, taskPlansQueuedIndex) || hit+read >= plain {
				t.Errorf("%s (%s) unpacks the started plans without a queue (%d buffers):\n%s", name, mode, hit+read, plan)
			}
		}
	}
}

// The added condition only narrows what is read: on every shape of tasks the answers are those of the old statements.
func TestTaskPlansQueuedLookupsAnswerAsBefore(t *testing.T) {
	d, ctx := openWithQueuedIndex(t), t.Context()
	prefix := fmt.Sprintf("plan_same_%d", time.Now().UnixNano())
	a, b := prefix+"_a", prefix+"_b"
	queues := []string{``, `"queue":null`, `"queue":{}`, `"queue":{"key":"start","claimed":true}`, `"queue":[]`, `"queue":[{}]`,
		`"queue":[[{}]]`, `"queue":"x"`, `"queue":0`, `"queue":false`, `"Queue":{}`, `"nested":{"queue":{}}`}
	bindings := []string{fmt.Sprintf(`"todo_id":%q`, a), fmt.Sprintf(`"todo_id":%q`, b), fmt.Sprintf(`"todo_id":[%q]`, a),
		fmt.Sprintf(`"reuse_todo":%q`, a), `"todo_id":null`, `"todo_id":""`, `"todo_id":7`, `"title":"unbound"`}
	var tasks []string
	object := func(parts ...string) string {
		return "{" + strings.Join(slices.DeleteFunc(parts, func(p string) bool { return p == "" }), ",") + "}"
	}
	for _, q := range queues {
		for _, binding := range bindings {
			one := object(binding, q)
			tasks = append(tasks, one, "["+one+"]", "[["+one+"]]", `[1,null,"x",`+one+`]`,
				"["+object(fmt.Sprintf(`"todo_id":%q`, b))+","+one+"]", "["+one+","+object(fmt.Sprintf(`"todo_id":%q`, a), `"queue":{}`)+"]")
		}
	}
	tasks = append(tasks, `[]`, `{}`, `null`, `"queue"`, `7`)
	batch, at := &pgx.Batch{}, time.Now().UTC().Truncate(time.Second)
	for i, body := range tasks {
		for _, state := range []string{"started", "open", "dismissed"} {
			batch.Queue(`INSERT INTO task_plans (id, conversation, tasks, state, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $5)`,
				fmt.Sprintf("%s_%d_%s", prefix, i, state), prefix, []byte(body), state, at.Add(-time.Duration(i%7)*time.Second))
		}
	}
	if err := d.pool.SendBatch(ctx, batch).Close(); err != nil {
		t.Fatal(err)
	}
	read := func(sql string, arg any) []TaskPlanRow {
		t.Helper()
		rows, err := d.pool.Query(ctx, sql, arg)
		if err != nil {
			t.Fatal(err)
		}
		plans, err := scanTaskPlans(rows)
		if err != nil {
			t.Fatal(err)
		}
		return plans
	}
	same := func(name string, got, want []TaskPlanRow) {
		t.Helper()
		if !slices.EqualFunc(got, want, func(x, y TaskPlanRow) bool {
			return x.ID == y.ID && x.Conversation == y.Conversation && x.State == y.State && string(x.Tasks) == string(y.Tasks) &&
				x.CreatedAt.Equal(y.CreatedAt) && x.UpdatedAt.Equal(y.UpdatedAt)
		}) {
			t.Errorf("%s: %d plans, want the %d the old statement answers", name, len(got), len(want))
		}
	}
	for _, since := range []time.Time{at.Add(-time.Hour), at.Add(-3 * time.Second), at, at.Add(time.Hour)} { // every plan, some, those of at, none
		got, err := d.TaskPlansQueued(ctx, since)
		if err != nil {
			t.Fatal(err)
		}
		same("since "+since.Format(time.TimeOnly), got, read(taskPlansQueuedBefore, since))
	}
	for _, id := range []string{a, b, "", "7", prefix + "_none"} {
		got, err := d.TaskPlansQueuedForTodo(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(got, func(x, y TaskPlanRow) int { // it promises no order
			if c := x.UpdatedAt.Compare(y.UpdatedAt); c != 0 {
				return c
			}
			return strings.Compare(x.ID, y.ID)
		})
		want := read(taskPlansQueuedForTodoBefore, id)
		if (id == a || id == b) && len(want) == 0 {
			t.Fatalf("no plan is queued for %s: the comparison shows nothing", id)
		}
		same("one "+id, got, want)
	}
	for _, ids := range [][]string{{a}, {b}, {a, b}, {"", "7"}, {prefix + "_none"}} {
		got, err := d.TaskPlansQueuedForTodos(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		same(fmt.Sprintf("many %q", ids), got, read(taskPlansQueuedForTodosBefore, ids))
	}
}

// Dispatchers that find their work through the lookups start each queued task once: none is missed, none starts twice,
// and a plan leaves the lookups with its queue and comes back with a new one.
func TestTaskPlansQueuedLookupsLoseAndRepeatNoStart(t *testing.T) {
	d, ctx := openWithQueuedIndex(t), t.Context()
	prefix := fmt.Sprintf("plan_once_%d", time.Now().UnixNano())
	const plans, workers = 24, 6
	waiting, claimed := json.RawMessage(`{"key":"reconnect"}`), json.RawMessage(`{"key":"reconnect","claimed":true}`)
	at := time.Now().UTC().Truncate(time.Microsecond)
	ids := make([]string, plans)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s_%d", prefix, i)
		if err := d.CreateTaskPlan(ctx, TaskPlanRow{ID: ids[i], Conversation: prefix, State: "started", CreatedAt: at, UpdatedAt: at,
			Tasks: json.RawMessage(fmt.Sprintf(`[{"title":"done","todo_id":"%[1]s_done"},{"title":"wait","todo_id":%[1]q}]`, ids[i]))}); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func(want int) {
		t.Helper()
		many, err := d.TaskPlansQueuedForTodos(ctx, ids)
		if err != nil || len(many) != want {
			t.Fatalf("batch lookup: %d plans (%v), want %d", len(many), err, want)
		}
		one, err := d.TaskPlansQueuedForTodo(ctx, ids[0])
		if err != nil || len(one) != min(want, 1) {
			t.Fatalf("single lookup: %d plans (%v), want %d", len(one), err, min(want, 1))
		}
	}
	set := func(before, after json.RawMessage) {
		t.Helper()
		for _, id := range ids {
			if ok, err := d.CompareTaskQueue(ctx, id, 1, id, before, after, nil, nil, time.Now(), nil); err != nil || !ok {
				t.Fatalf("set the queue of %s: %v, %v", id, ok, err)
			}
		}
	}
	lookup(0)
	for round := range 2 { // queued, started, cleared, and queued again
		set(json.RawMessage(`null`), waiting)
		lookup(plans)
		var starts [plans]atomic.Int32
		var wg sync.WaitGroup
		errs := make([]error, workers)
		for w := range workers {
			wg.Go(func() {
				for {
					rows, err := d.TaskPlansQueuedForTodos(ctx, ids)
					if err != nil {
						errs[w] = err
						return
					}
					left := false
					for _, row := range rows {
						var tasks []struct {
							Queue struct {
								Claimed bool `json:"claimed"`
							} `json:"queue"`
						}
						if err := json.Unmarshal(row.Tasks, &tasks); err != nil {
							errs[w] = err
							return
						}
						if tasks[1].Queue.Claimed {
							continue
						}
						left = true
						ok, err := d.CompareTaskQueue(ctx, row.ID, 1, row.ID, waiting, claimed, nil, nil, time.Now(), nil)
						if err != nil {
							errs[w] = err
							return
						}
						if ok {
							starts[slices.Index(ids, row.ID)].Add(1)
						}
					}
					if !left {
						return
					}
				}
			})
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		for i := range starts {
			if n := starts[i].Load(); n != 1 {
				t.Errorf("round %d: %s started %d times, want once", round, ids[i], n)
			}
		}
		lookup(plans) // a claimed queue is still one
		set(claimed, json.RawMessage(`null`))
		lookup(0)
	}
}
