package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/bus"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/update"
)

// A manager may serve without the index task_plans_queued, but never past a migration that failed: its start ends with
// the migration's own error, before it builds the index, takes the writer lease or reaches the hub. With the migration
// in order, the same start does all three.
func TestManagerStartStopsAtAFailedMigration(t *testing.T) {
	freshDatabases(t)
	url := newMigratedDatabase(t, db.ManagerSet)
	const migration = "20261218062617_supervised_job_management.sql"
	const token = "jb_x"
	var calls atomic.Int32 // what came with the manager's token, as every dial of its bus does
	hello := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token { // a computer's node looks at every port opened on it
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn := bus.NewConn(r.Context(), ws)
		p := rpc.New("h", conn)
		p.OnRequest = func(_ context.Context, method string, _ json.RawMessage) (any, error) {
			if method == assistantwire.MethodHello {
				select {
				case hello <- struct{}{}:
				default:
				}
			}
			return map[string]any{}, nil
		}
		_ = p.Serve(r.Context(), conn)
	}))
	defer srv.Close()
	// start runs the built-in manager as the hub's child until it ends by itself or shakes hands with the hub.
	start := func() (greeted bool, logs string, err error) {
		t.Helper()
		var log logBuffer
		o := builtinFiles(t.TempDir())
		o.ID, o.Hub, o.Token, o.Deploy = assistantwire.AssistantID, srv.URL, token, "child"
		o.DatabaseURL, o.HostDataDir, o.Logf = url, o.Dir, log.logf
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ended := make(chan error, 1)
		go func() { ended <- run(ctx, update.Build{Version: "test"}, o) }()
		select {
		case err = <-ended:
			return false, log.String(), err
		case <-hello:
			cancel()
			return true, log.String(), recvWithin(t, ended, time.Minute, "the manager did not stop")
		case <-time.After(time.Minute):
			t.Fatalf("the manager neither ended nor reached the hub:\n%s", log.String())
			return false, "", nil
		}
	}
	leases := func() int { return countIn(t, url, `SELECT count(*) FROM manager_writer_leases`) }
	indexes := func() int {
		return countIn(t, url, `SELECT count(*) FROM pg_indexes WHERE indexname = 'task_plans_queued'`)
	}
	if leases() != 0 || indexes() != 0 {
		t.Fatalf("before any start: %d leases, %d indexes", leases(), indexes())
	}

	// The migration's column is there but its record is not, so the start runs it again and it fails.
	execIn(t, url, `DELETE FROM schema_migrations WHERE part = 'manager' AND name = '`+migration+`'`)
	greeted, logs, err := start()
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "42701" || !strings.Contains(err.Error(), "migration manager/"+migration) {
		t.Errorf("the start ended with %v, want the error of %s", err, migration)
	}
	if greeted || calls.Load() != 0 {
		t.Errorf("reached the hub (%d calls, hello %v) past the failed migration", calls.Load(), greeted)
	}
	if strings.Contains(logs, "task_plans_queued") || indexes() != 0 {
		t.Errorf("turned to the index past the failed migration (%d there):\n%s", indexes(), logs)
	}
	if n := leases(); n != 0 {
		t.Errorf("took the writer lease past the failed migration: %d", n)
	}

	execIn(t, url, `INSERT INTO schema_migrations (version, name, part) VALUES (20261218062617, '`+migration+`', 'manager')`)
	greeted, logs, err = start()
	if err != nil || !greeted {
		t.Fatalf("with the record back: hello %v, %v\n%s", greeted, err, logs)
	}
	if !strings.Contains(logs, "index task_plans_queued built") || indexes() != 1 || leases() != 1 {
		t.Fatalf("with the record back: %d indexes, %d leases:\n%s", indexes(), leases(), logs)
	}
}
