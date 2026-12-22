package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// refusalOf is refusalRecord as Claude Code writes it, naming the message that was refused.
func refusalOf(uuid, parent, refused, category string) string {
	return strings.TrimSuffix(refusalRecord(uuid, parent, category), "}") + fmt.Sprintf(`,"refusedUserMessageUuid":%q}`, refused)
}

func addLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
}

func refusalLines(items []proto.Item) (out []proto.Item) {
	for _, it := range items {
		if it.ModelRefusal != nil {
			out = append(out, it)
		}
	}
	return out
}

const detailsRefused = `"stop_reason":"end_turn","stop_details":{"type":"refusal","category":"%s"}`

// A record of an earlier turn that is written late stops nothing: the turn after it was answered, or was refused itself
// and keeps its own category. A record of the turn the conversation stands in stops it whatever its lines hang from.
func TestALateRefusalRecordIsNotTheTurns(t *testing.T) {
	const ended = `"stop_reason":"end_turn"`
	late := refusalOf("r1", "u1", "u1", "a")
	answered := []string{refusalPrompt("u1", ""), refusalPrompt("u2", "u1"), refusalReply("a2", "u2", "primary-model", ended)}
	wentOn := []string{refusalPrompt("u1", ""), late, refusalReply("a1", "r1", "primary-model", ended)}
	const fellBack = `{"type":"system","subtype":"model_refusal_fallback","uuid":"f1","parentUuid":"u1","timestamp":"2026-01-01T12:00:01Z","originalModel":"primary-model","fallbackModel":"fallback-model","content":"switched"}`
	const failed = `{"type":"assistant","uuid":"e1","parentUuid":"r1","timestamp":"2026-01-01T12:00:02Z","isApiErrorMessage":true,"error":"server_error","apiErrorStatus":503,"message":{"id":"m-e1","role":"assistant","model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"API Error: 503 Service Unavailable"}]}}`
	command := `{"type":"user","uuid":"c1","parentUuid":"r1","timestamp":"2026-01-01T12:00:03Z","message":{"role":"user","content":"<command-name>/sample</command-name>\n<command-message>sample</command-message>\n<command-args></command-args>"}}`
	for _, tc := range []struct {
		name  string
		lines []string
		id    proto.RefusalStopID
		cat   string
		shown int
	}{
		{"after an answered turn", append(answered[:3:3], late), "", "", 0},
		{"an old CLI's, by its parent alone", append(answered[:3:3], refusalRecord("r1", "u1", "a")), "", "", 0},
		{"with the reply that hangs from it", append(answered[:3:3], late, refusalReply("e1", "r1", "<synthetic>", `"stop_reason":"refusal"`)), "", "", 0},
		{"after a refused turn", []string{refusalPrompt("u1", ""), refusalPrompt("u2", "u1"), refusalOf("r2", "u2", "u2", "b"), late}, "u2", "b", 1},
		{"the turn's own", append(answered[:3:3], refusalOf("r2", "a2", "u2", "b")), "u2", "b", 1},
		{"the turn's own, naming nothing known", append(answered[:3:3], refusalRecord("r2", "", "b")), "u2", "b", 1},
		{"a command the agent went on from", []string{refusalPrompt("u1", ""), late, command, refusalOf("r2", "c1", "c1", "b")}, "c1", "b", 2},
		{"an earlier turn's after that command", []string{refusalPrompt("u1", ""), late, command, refusalOf("r2", "c1", "c1", "b"), refusalOf("r3", "u1", "u1", "a")}, "c1", "b", 2},
		{"an earlier message's, hanging from the turn", append(answered[:2:2], refusalOf("r1", "u2", "u1", "a")), "", "", 0},
		{"the turn's own message, hanging from an earlier one", append(answered[:2:2], refusalOf("r2", "u1", "u2", "b")), "u2", "b", 1},
		{"again once the turn went on", append(wentOn[:3:3], refusalOf("r2", "u1", "u1", "a")), "", "", 1},
		{"again once the turn went on, by its parent alone", append(wentOn[:3:3], refusalRecord("r2", "u1", "a")), "", "", 1},
		{"its reply once the turn went on", append(wentOn[:3:3], refusalReply("e1", "r1", "<synthetic>", `"stop_reason":"refusal"`)), "", "", 1},
		{"again once the runtime went on", []string{refusalPrompt("u1", ""), fellBack, refusalReply("a1", "f1", "fallback-model", ended), late}, "", "", 1},
		{"again once the turn failed on something else", []string{refusalPrompt("u1", ""), late, failed, refusalOf("r2", "u1", "u1", "a")}, "", "", 1},
		{"refused anew after the turn went on", append(wentOn[:3:3], refusalOf("r2", "a1", "a1", "b")), "u1", "b", 1},
		{"refused anew after it, still naming its message", append(wentOn[:3:3], refusalOf("r2", "a1", "u1", "b")), "u1", "b", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.jsonl")
			addLines(t, path, tc.lines...)
			f := NewFile(path)
			items, err := f.Refresh()
			if err != nil {
				t.Fatal(err)
			}
			stop := f.Meta().RefusalStop()
			if tc.id == "" && stop != nil || tc.id != "" && (stop == nil || stop.ID != tc.id || stop.Category != tc.cat) {
				t.Errorf("stop %+v, want %q of category %q", stop, tc.id, tc.cat)
			}
			if got := refusalLines(items); len(got) != tc.shown {
				t.Errorf("%d lines shown, want %d: %+v", len(got), tc.shown, got)
			}
		})
	}
}

// One line stands for the turn's refusal, under one id: whichever record comes first, in one read or two, and with the
// first record in a part of the file read later. A client goes by the id, so the later copy takes the first one's place.
func TestOneLineForARefusedTurn(t *testing.T) {
	record, reply := refusalOf("r1", "u1", "u1", "a"), func(category string) string {
		return refusalReply("e1", "u1", "<synthetic>", fmt.Sprintf(detailsRefused, category))
	}
	blob := `{"type":"api-request-blob","content":"` + strings.Repeat("x", int(3*windowBytes)) + `"}`
	for _, tc := range []struct {
		name, category string
		lines          []string
	}{
		{"the record first", "a", []string{record, reply("a")}},
		{"the reply first", "a", []string{reply("a"), record}},
		{"the reply first, without a category", "a", []string{refusalReply("e1", "u1", "<synthetic>", `"stop_reason":"refusal"`), record}},
		{"they disagree", "", []string{record, reply("b")}},
		{"they disagree, the reply first", "", []string{reply("b"), record}},
		{"refused again after going on", "b", []string{record, refusalReply("a1", "r1", "primary-model", `"stop_reason":"tool_use"`), refusalOf("r2", "a1", "u1", "b")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.jsonl")
			addLines(t, path, refusalPrompt("u1", ""))
			f := NewFile(path)
			client := map[string]proto.Item{}
			for _, line := range tc.lines {
				addLines(t, path, line)
				fresh, err := f.Refresh()
				if err != nil {
					t.Fatal(err)
				}
				for _, it := range refusalLines(fresh) {
					client[it.ID] = it
				}
			}
			items, _, _ := f.Page(0, 100)
			kept := refusalLines(items)
			if len(client) != 1 || len(kept) != 1 {
				t.Fatalf("a client has %d lines and the file %d, want one: %+v %+v", len(client), len(kept), client, kept)
			}
			if got := client[kept[0].ID].ModelRefusal; got == nil || got.Category != tc.category || kept[0].ModelRefusal.Category != tc.category {
				t.Errorf("category %+v at a client and %+v in the file, want %q", got, kept[0].ModelRefusal, tc.category)
			}

			apart := filepath.Join(t.TempDir(), "s.jsonl")
			addLines(t, apart, refusalPrompt("u1", ""), tc.lines[0], blob)
			addLines(t, apart, tc.lines[1:]...)
			cold := NewFile(apart)
			if _, err := cold.Refresh(); err != nil {
				t.Fatal(err)
			}
			items, more, _ := cold.Page(0, 100)
			for more {
				var older []proto.Item
				older, more, _ = cold.Page(items[0].Seq, 100)
				items = append(older, items...)
			}
			if got := refusalLines(items); len(got) != 1 || got[0].ID != kept[0].ID || got[0].ModelRefusal.Category != tc.category {
				t.Errorf("read from its end the file shows %+v, want the same line", got)
			}
		})
	}
}
