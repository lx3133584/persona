package transcript

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func refusalPrompt(uuid, parent string) string {
	return fmt.Sprintf(`{"type":"user","uuid":%q,"parentUuid":%q,"timestamp":"2026-01-01T12:00:00Z","message":{"role":"user","content":"Sample request"}}`, uuid, parent)
}

func refusalRecord(uuid, parent, category string) string {
	return fmt.Sprintf(`{"type":"system","subtype":"model_refusal_no_fallback","uuid":%q,"parentUuid":%q,"timestamp":"2026-01-01T12:00:01Z","apiRefusalCategory":%q}`, uuid, parent, category)
}

func refusalReply(uuid, parent, model, stop string) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":%q,"parentUuid":%q,"timestamp":"2026-01-01T12:00:02Z","message":{"id":"m-%s","role":"assistant","model":%q,%s,"content":[{"type":"text","text":"Sample reply"}]}}`, uuid, parent, uuid, model, stop)
}

// A read back from any line ends on the same stop as the parse of every line up to it.
func TestRefusalTurnAtAgreesWithParse(t *testing.T) {
	const refused, ended = `"stop_reason":"refusal"`, `"stop_reason":"end_turn"`
	for name, lines := range map[string][]string{
		"both records":  {refusalPrompt("u1", ""), refusalRecord("r1", "u1", "frontier_llm"), refusalReply("e1", "r1", "<synthetic>", refused)},
		"the reply":     {refusalPrompt("u1", ""), refusalReply("e1", "u1", "primary-model", refused)},
		"conflicting":   {refusalPrompt("u1", ""), refusalRecord("r1", "u1", "a"), refusalRecord("r2", "r1", "b"), refusalRecord("r3", "r2", "a")},
		"gone on":       {refusalPrompt("u1", ""), refusalRecord("r1", "u1", "a"), refusalReply("a1", "r1", "primary-model", ended)},
		"a new turn":    {refusalPrompt("u1", ""), refusalRecord("r1", "u1", "a"), refusalPrompt("u2", "r1")},
		"refused again": {refusalPrompt("u1", ""), refusalRecord("r1", "u1", "a"), refusalPrompt("u2", "r1"), refusalRecord("r2", "u2", "b")},
	} {
		var parsed Meta
		file, read := strings.Join(lines, "\n")+"\n", int64(0)
		for i, line := range lines {
			ParseLine(i+1, []byte(line), &parsed)
			read += int64(len(line)) + 1
			a, b := parsed.RefusalStop(), RefusalTurnAt(strings.NewReader(file), read, nil).RefusalStop()
			if (a == nil) != (b == nil) || a != nil && *a != *b {
				t.Errorf("%s, line %d: parsed %+v, read back %+v", name, i+1, a, b)
			}
		}
	}
}

// A category two records disagree on stays unknown, whatever a third says, and the turn names the stop.
func TestRefusalStopKeepsAConflict(t *testing.T) {
	var m Meta
	for i, line := range []string{refusalPrompt("u1", ""), refusalRecord("r1", "u1", "a"), refusalRecord("r2", "r1", "b"), refusalRecord("r3", "r2", "a")} {
		ParseLine(i+1, []byte(line), &m)
	}
	if want := (proto.RefusalStop{ID: "u1", Category: proto.RefusalCategoryUnknown, At: time.Date(2026, 1, 1, 12, 0, 1, 0, time.UTC)}); m.RefusalStop() == nil || *m.RefusalStop() != want {
		t.Fatalf("stop %+v, want %+v", m.RefusalStop(), want)
	}
	if m.TurnSucceeded() {
		t.Error("a refused turn succeeded")
	}
}

// A stop is where the conversation stands only while its records are on the branch it goes on from.
func TestTailRefusalStopFollowsTheBranch(t *testing.T) {
	var before Meta
	for i, line := range []string{refusalPrompt("u0", ""), refusalRecord("r0", "u0", "a")} {
		ParseLine(i+1, []byte(line), &before)
	}
	prior := before.RefusalStop()
	settle := func(rewound []string, lines ...string) *proto.RefusalStop {
		m := Meta{RefusalTurn: before.RefusalTurn.Clone()}
		var tail Tail
		tail.PriorRefusal(before.RefusalTurn)
		tail.Rewound(rewound)
		for i, line := range lines {
			items := ParseLine(i+1, []byte(line), &m)
			tail.Line(&m, items)
		}
		tail.Settle(&m)
		return m.RefusalStop()
	}
	if got := settle(nil); got != prior {
		t.Errorf("a tail that says nothing changed the stop: %+v", got)
	}
	if got := settle([]string{"u0", "r0"}); got != nil {
		t.Errorf("a stop gone back over stands: %+v", got)
	}
	// The turn after the stop is refused too, then gone back over: the conversation stands on the first stop again.
	if got := settle([]string{"u1", "r1"}, refusalPrompt("u1", "r0"), refusalRecord("r1", "u1", "b")); got == nil || got.ID != "u0" {
		t.Errorf("stop after the rewind %+v, want u0's", got)
	}
}
