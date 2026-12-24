package codexhistory

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/sqlitecli"
)

// LastTurn is the id and the status ("inProgress" while it runs) of the last turn of thread, a valid thread id, in the
// App's history database; false when it cannot be read or has none.
func LastTurn(ctx context.Context, db, thread string) (id, status string, ok bool) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	q := fmt.Sprintf("SELECT turn_id, status FROM thread_turns WHERE thread_id = '%s' ORDER BY rollout_ordinal DESC LIMIT 1", thread)
	out, err := exec.CommandContext(ctx, sqlite, "-readonly", "-bail", "-noheader", "-list", "-separator", "\x1f", "-cmd", ".timeout 2000", sqlitecli.Target(db), q).Output()
	if err != nil {
		return "", "", false
	}
	parts := strings.SplitN(strings.TrimSpace(string(out)), "\x1f", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}
