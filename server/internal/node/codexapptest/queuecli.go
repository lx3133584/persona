package codexapptest

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/nwverse/persona/server/internal/osproc"
)

func FallbackCLI(t *testing.T, home, list, add, help string, exit int, diagnostic string) string {
	t.Helper()
	cli := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
if [ "$1" = queue ]; then
  if [ "$2" = --help ]; then
    printf 'probe\n' >> "$CODEX_HOME/help-probes"
    printf '%s' "$CODEX_HOME" > "$CODEX_HOME/help-home"
    printf '%s\n' ` + osproc.ShellQuote(help) + `
    exit 0
  fi
  printf '%s' "$CODEX_HOME" > "$CODEX_HOME/cli-home"
  printf '%s\n' "$@" > "$CODEX_HOME/cli-args"
  printf '%s\n' ` + osproc.ShellQuote(diagnostic) + `
  exit ` + strconv.Itoa(exit) + `
fi
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$CODEX_HOME/requests"
  case "$line" in
    *'"method":"initialize"'*) printf '%s\n' '{"id":1,"result":{}}';;
    *'"method":"thread/queue/list"'*) printf '%s\n' ` + osproc.ShellQuote(list) + `;;
    *'"method":"thread/queue/add"'*) ` + add + `;;
  esac
done
`
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return cli
}

// QueueCLI is a Codex CLI whose app-server serves the thread queue. It has no model catalog: model/list (the first
// page's id is 2) gets the error an app-server without the method gives, so a launcher model list falls back to the
// home's models cache at once instead of waiting out its timeout for an answer.
func QueueCLI(t *testing.T, home, pending, reply string, dropAfterAdd bool) string {
	t.Helper()
	cli := filepath.Join(home, "codex")
	addAction := `printf '%s\n' '` + reply + `'`
	if dropAfterAdd {
		addAction = `exit 0`
	} else if reply == "" {
		addAction = `printf '%s\n' "$line" | sed 's/.*"clientUserMessageId":"\([^"]*\)".*/{"id":3,"result":{"queuedSubmission":{"id":"ack","clientUserMessageId":"\1"}}}/'`
	}
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$CODEX_HOME/requests"
  case "$line" in
    *'"method":"initialize"'*) printf '%s\n' '{"id":1,"result":{}}';;
    *'"method":"thread/queue/list"'*) printf '%s\n' '{"id":2,"result":{"data":[{"clientUserMessageId":"` + pending + `"}]}}';;
    *'"method":"thread/queue/add"'*) ` + addAction + `;;
    *'"method":"model/list"'*) printf '%s\n' '{"id":2,"error":{"code":-32601,"message":"Method not found"}}';;
  esac
done
`
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return cli
}

var queueAdd = regexp.MustCompile(`"thread/queue/add".*"clientUserMessageId":"([^"]*)".*"text":"([^"]*)"`)

// QueueGiven is what a [QueueCLI] was given, in order, as "id: text".
func QueueGiven(home string) (given []string) {
	wire, _ := os.ReadFile(filepath.Join(home, "requests"))
	for _, m := range queueAdd.FindAllSubmatch(wire, -1) {
		given = append(given, string(m[1])+": "+string(m[2]))
	}
	return given
}
