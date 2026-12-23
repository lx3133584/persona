package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The partial index task_plans_queued only makes the lookups of queued plans fast (tasks.go): they answer the same
// without it. Building it waits for the writers of task_plans and holds up the ones that come meanwhile, which no start
// may hang or fail on, so it is not a migration: a manager's start tries once to build a missing one, within these
// limits, and goes on either way (EnsureTaskPlansQueuedIndex).
const (
	// From the first look to the commit's answer, the waits included. Writers are held up for less: they fail after 15 s.
	taskPlansQueuedIndexLimit = 5 * time.Second
	// The part of it spent waiting for the table: more than the second after which an autovacuum gives way
	// (deadlock_timeout).
	taskPlansQueuedIndexLockWait = 2 * time.Second
	// How long the look after a failure may take.
	taskPlansQueuedIndexRecheck = 2 * time.Second
)

// EnsureTaskPlansQueuedIndex is a manager's start's one try to have the index. The log says what came of it.
func (d *DB) EnsureTaskPlansQueuedIndex(ctx context.Context, logf func(string, ...any)) {
	began := time.Now()
	built, err := d.BuildTaskPlansQueuedIndex(ctx)
	took := time.Since(began).Round(time.Millisecond)
	switch {
	case err != nil:
		logf("database: index task_plans_queued NOT built, after %s: %v. This manager serves without it, and finding "+
			"queued tasks stays slow; its next start tries again", took, err)
	case built:
		logf("database: index task_plans_queued built, in %s", took)
	default:
		logf("database: index task_plans_queued is there")
	}
}

// BuildTaskPlansQueuedIndex makes sure the index is there; built says whether this call made it. One that is there is
// found without a lock that a writer waits for. After a failure it looks again before it says so: the index may have
// been committed all the same, or made by a start that overlaps this one.
func (d *DB) BuildTaskPlansQueuedIndex(ctx context.Context) (built bool, err error) {
	limited, cancel := context.WithTimeout(ctx, taskPlansQueuedIndexLimit)
	defer cancel()
	if ready, err := d.taskPlansQueuedIndexReady(limited); ready || err != nil {
		return false, err
	}
	created := false
	err = pgx.BeginFunc(limited, d.pool, func(tx pgx.Tx) error {
		// The server keeps the limit too: a client that is cut off after the build would hold the table's lock until
		// its connection is found dead. transaction_timeout covers the whole transaction; before Postgres 17, which has
		// none, each statement and the wait for the commit are limited one by one.
		if _, err := tx.Exec(limited, `SELECT set_config(name, $1, true) FROM pg_settings
			WHERE name IN ('transaction_timeout', 'statement_timeout', 'idle_in_transaction_session_timeout', 'lock_timeout')`,
			fmt.Sprintf("%dms", taskPlansQueuedIndexLimit.Milliseconds())); err != nil {
			return err
		}
		if _, err := tx.Exec(limited, `SELECT pg_advisory_xact_lock($1)`, schemaMigrationLock); err != nil {
			return fmt.Errorf("wait for a migration or another start to end: %w", err)
		}
		ready, create, err := lookForTaskPlansQueuedIndex(limited, tx)
		if ready || err != nil {
			return err // another start made it meanwhile
		}
		if _, err := tx.Exec(limited, `SELECT set_config('lock_timeout', $1, true)`,
			fmt.Sprintf("%dms", taskPlansQueuedIndexLockWait.Milliseconds())); err != nil {
			return err
		}
		if _, err := tx.Exec(limited, create); err != nil {
			return fmt.Errorf("build it (at most %s for the table's lock, %s in all): %w", taskPlansQueuedIndexLockWait, taskPlansQueuedIndexLimit, err)
		}
		created = true
		return nil
	})
	if err == nil {
		return created, nil
	}
	again, cancelAgain := context.WithTimeout(context.WithoutCancel(ctx), taskPlansQueuedIndexRecheck)
	defer cancelAgain()
	if ready, lookErr := d.taskPlansQueuedIndexReady(again); lookErr == nil && ready {
		return created, nil
	}
	if created {
		err = fmt.Errorf("its commit got no answer and it was not seen since, though it may still appear: %w", err)
	}
	return false, err
}

func (d *DB) taskPlansQueuedIndexReady(ctx context.Context) (ready bool, err error) {
	err = ReadSnapshot(ctx, d, func(tx pgx.Tx) error {
		ready, _, err = lookForTaskPlansQueuedIndex(ctx, tx)
		return err
	})
	return ready && err == nil, err
}

// lookForTaskPlansQueuedIndex looks for the index on the very table the queries use, whatever else has its name; create
// is the statement that makes it there, in Postgres's own words for it. The name taken by anything else is an error,
// and so is an index of that table that is not this one or not valid: building would not replace it, and nothing here
// drops what it did not make. Only for an index of that table the error says how to remove it.
func lookForTaskPlansQueuedIndex(ctx context.Context, tx pgx.Tx) (ready bool, create string, err error) {
	var taken, onTable, valid bool
	var name, object, definition string
	err = tx.QueryRow(ctx, `SELECT format('CREATE INDEX task_plans_queued ON %I.task_plans USING btree (id) WHERE jsonb_path_exists(tasks, %L::jsonpath)',
				n.nspname, $1::text::jsonpath::text),
			format('%I.task_plans_queued', n.nspname), x.oid IS NOT NULL, coalesce(i.indrelid = t.oid, false),
			coalesce(i.indisvalid AND i.indisready, false), coalesce(pg_get_indexdef(i.indexrelid), ''),
			CASE WHEN x.oid IS NULL THEN '' ELSE pg_describe_object('pg_class'::regclass, x.oid, 0)
				|| coalesce(' on ' || i.indrelid::regclass, '') END
		FROM pg_class t JOIN pg_namespace n ON n.oid = t.relnamespace
			LEFT JOIN pg_class x ON x.relnamespace = t.relnamespace AND x.relname = 'task_plans_queued'
			LEFT JOIN pg_index i ON i.indexrelid = x.oid
		WHERE t.oid = to_regclass('task_plans')`, taskPlanQueuePath).
		Scan(&create, &name, &taken, &onTable, &valid, &definition, &object)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, "", errors.New("no task_plans table is on the search path")
	case err != nil:
		return false, "", fmt.Errorf("look for it: %w", err)
	case !taken:
		return false, create, nil
	case !onTable:
		return false, "", fmt.Errorf("the name %s is taken by another object (%s), which has nothing to do with this index: "+
			"leave that object as it is and find out whose it is; until the name is free the index cannot be built", name, object)
	case definition == create && valid:
		return true, create, nil
	}
	wrong := "is not valid, as a CREATE INDEX CONCURRENTLY that failed leaves it"
	if definition != create {
		wrong = fmt.Sprintf("has another definition: %s; it should be: %s", definition, create)
	}
	return false, "", fmt.Errorf("the index of that name on the manager's own table %s. It was made by hand and is left alone: "+
		"remove it in the manager's database with SET lock_timeout = '2s'; DROP INDEX %s; and the next start builds it", wrong, name)
}
