package codexapptest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func WriteAppRollout(t *testing.T, home, id, cwd string, written time.Time) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", written.Format("2006"), written.Format("01"), written.Format("02"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "rollout-"+written.Format("2006-01-02T15-04-05")+"-"+id+".jsonl")
	meta := fmt.Sprintf(`{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":%q,"originator":"Codex Desktop","source":"vscode"}}`, id, cwd)
	if err := os.WriteFile(p, []byte(meta+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, written, written); err != nil {
		t.Fatal(err)
	}
	return p
}

// Ran is the line Codex writes for the message that was sent to it as id.
func Ran(id, text string) string {
	return `{"timestamp":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"line of ` + id + `","client_id":"` + id + `","content":[{"type":"text","text":"` + text + `"}]}}}`
}
