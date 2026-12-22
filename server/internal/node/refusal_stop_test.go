package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/nodekit"
	"github.com/nwverse/persona/server/internal/proto"
)

// A conversation's latest turn that ended on a safety refusal is one piece of evidence on its session row
// (Session.RefusalStop), read here as a client reads it: from the row's JSON. The records are minimal synthetic ones;
// only their types, categories and order matter.

const stopID = "33333333-0000-0000-0000-000000000001"

func stopLine(typ, uuid, parent, rest string) string {
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).Add(time.Duration(len(uuid)) * time.Second)
	return fmt.Sprintf(`{"type":%q,"uuid":%q,"parentUuid":%q,"timestamp":%q,%s}`, typ, uuid, parent, at.Format(time.RFC3339), rest)
}

func stopPrompt(uuid, parent string) string {
	return stopLine("user", uuid, parent, `"message":{"role":"user","content":"Sample request"}`)
}

// stopNotice is the runtime's own record; category is raw JSON, "" leaves the field out.
func stopNotice(uuid, parent, subtype, category string) string {
	if category != "" {
		category = `,"apiRefusalCategory":` + category
	}
	return stopLine("system", uuid, parent, `"subtype":"`+subtype+`","originalModel":"primary-model","fallbackModel":"fallback-model","scope":"session"`+category)
}

func stopReply(uuid, parent, model, stop string) string {
	if stop != "" {
		stop += ","
	}
	return stopLine("assistant", uuid, parent, `"message":{"id":"m-`+uuid+`","role":"assistant","model":"`+model+`",`+stop+`"content":[{"type":"text","text":"Sample reply"}]}`)
}

func stopFailure(uuid, parent, code string, status int) string {
	return stopLine("assistant", uuid, parent, fmt.Sprintf(`"isApiErrorMessage":true,"error":%q,"apiErrorStatus":%d,"message":{"id":"m-%s","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"API Error: %d"}]}`, code, status, uuid, status))
}

const (
	noFallback    = "model_refusal_no_fallback"
	reasonRefusal = `"stop_reason":"refusal"`
)

func detailsRefusal(category string) string {
	return `"stop_reason":"end_turn","stop_details":{"type":"refusal","category":` + category + `}`
}

type refusalStopView struct {
	ID, Category string
	At           time.Time
}

// refusalStopSaid is the row's refusal evidence as its JSON says it; nil when it says none.
func refusalStopSaid(t *testing.T, s proto.Session) *refusalStopView {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		RefusalStop *refusalStopView `json:"refusal_stop"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	return row.RefusalStop
}

// refusalStopRow is conversation stopID's row over a transcript of lines, on a node that has not read it before.
func refusalStopRowOf(t *testing.T, busy bool, lines ...string) proto.Session {
	t.Helper()
	n := assistantNode(t)
	path := filepath.Join(t.TempDir(), stopID+".jsonl")
	writeLines(t, path, lines)
	n.paths[stopID] = path
	n.processes.Register(stopID, "", &assistantProc{id: stopID, agent: "claude", launcher: "claude", busy: busy})
	return n.assistantSessions()[0]
}

func TestRefusalStopEvidence(t *testing.T) {
	prompt := stopPrompt("u", "")
	for _, tc := range []struct {
		name  string
		lines []string
		want  string // the category; "" for no evidence
	}{
		{"both records are one stop", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopReply("e11", "r1", "<synthetic>", reasonRefusal)}, "frontier_llm"},
		{"the runtime's record alone", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`)}, "frontier_llm"},
		{"stop_reason alone", []string{prompt, stopReply("e1", "u", "<synthetic>", reasonRefusal)}, "unknown"},
		{"stop_details alone", []string{prompt, stopReply("e1", "u", "<synthetic>", detailsRefusal(`"frontier_llm"`))}, "frontier_llm"},
		{"a model's own reply refused", []string{prompt, stopReply("e1", "u", "primary-model", detailsRefusal(`"frontier_llm"`))}, "frontier_llm"},
		{"the reply names the category the record left out", []string{prompt, stopNotice("r1", "u", noFallback, ""), stopReply("e11", "r1", "<synthetic>", detailsRefusal(`"frontier_llm"`))}, "frontier_llm"},
		{"the records name different categories", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopReply("e11", "r1", "<synthetic>", detailsRefusal(`"other_policy"`))}, "unknown"},
		{"no category", []string{prompt, stopNotice("r1", "u", noFallback, ""), stopReply("e11", "r1", "<synthetic>", detailsRefusal(`null`))}, "unknown"},
		{"a category that is no string", []string{prompt, stopNotice("r1", "u", noFallback, `{"name":"frontier_llm"}`)}, "unknown"},
		{"a category that is no identifier", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier llm <b>"`)}, "unknown"},
		{"a closed turn is still stopped", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopLine("system", "d11", "r1", `"subtype":"turn_duration","durationMs":5`)}, "frontier_llm"},
		{"a refusal wrapped in a server error", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`),
			stopLine("assistant", "e11", "r1", `"isApiErrorMessage":true,"error":"server_error","apiErrorStatus":500,"message":{"id":"m","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"API Error: 500 safeguards"}]}`)}, "frontier_llm"},

		{"the runtime went on with a fallback", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopNotice("r11", "r1", "model_refusal_fallback", `"frontier_llm"`)}, ""},
		{"a newer reply recovered", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopReply("e11", "r1", "primary-model", `"stop_reason":"end_turn"`)}, ""},
		{"a newer turn began", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopPrompt("u11", "r1")}, ""},
		{"the user interrupted", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopLine("user", "i11", "r1", `"message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}`)}, ""},
		{"the turn ended on a server error instead", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopFailure("e11", "r1", "server_error", 503)}, ""},
		{"an unknown refusal record", []string{prompt, stopNotice("r1", "u", "model_refusal_future", `"frontier_llm"`)}, ""},
		{"an ordinary bad request", []string{prompt, stopFailure("e1", "u", "invalid_request", 400)}, ""},
		{"an ordinary 503", []string{prompt, stopFailure("e1", "u", "server_error", 503)}, ""},
		{"an ordinary 429", []string{prompt, stopFailure("e1", "u", "rate_limit", 429)}, ""},
		{"a subagent's refusal", []string{prompt, stopReply("a1", "u", "primary-model", `"stop_reason":"end_turn"`),
			strings.Replace(stopReply("e11", "a1", "<synthetic>", reasonRefusal), `"type":"assistant"`, `"type":"assistant","isSidechain":true`, 1)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := refusalStopSaid(t, refusalStopRowOf(t, false, tc.lines...))
			if tc.want == "" {
				if got != nil {
					t.Fatalf("a conversation that is not stopped on a refusal says one: %+v", got)
				}
				return
			}
			if got == nil || got.Category != tc.want {
				t.Fatalf("refusal evidence %+v, want category %q", got, tc.want)
			}
			if got.ID == "" || got.At.IsZero() {
				t.Fatalf("the stop has no identity or time: %+v", got)
			}
			if busy := refusalStopSaid(t, refusalStopRowOf(t, true, tc.lines...)); busy != nil {
				t.Fatalf("a turn still working is called stopped: %+v", busy)
			}
		})
	}
}

// The same stop keeps its identity over a reread, a restarted node, an answer written far past the quick tail and the
// row's later records; a rewind over it takes it away.
func TestRefusalStopSurvivesRereadsAndGoesWithARewind(t *testing.T) {
	path := filepath.Join(t.TempDir(), stopID+".jsonl")
	row := func(n *Node) *refusalStopView {
		t.Helper()
		n.paths[stopID] = path
		if n.processes.Session(stopID) == nil {
			n.processes.Register(stopID, "", &assistantProc{id: stopID, agent: "claude", launcher: "claude"})
		}
		n.mu.Lock()
		m := n.metas[path]
		m.readAt = time.Time{}
		n.metas[path] = m
		n.mu.Unlock()
		return refusalStopSaid(t, n.assistantSessions()[0])
	}
	lines := []string{stopPrompt("u", ""), stopNotice("r1", "u", noFallback, `"frontier_llm"`)}
	reply := stopReply("e11", "r1", "<synthetic>", reasonRefusal)
	for _, behind := range []bool{false, true} {
		if behind { // the list's scan waits, and has not come this far
			old := bgSyncLimit
			bgSyncLimit = 0
			bgSlot <- struct{}{}
			t.Cleanup(func() { <-bgSlot; bgSyncLimit = old })
		}
		for name, after := range map[string][]string{"all of it behind the tail": {reply, pastTheTail()}, "its first record behind the tail": {pastTheTail(), reply}} {
			seen := assistantNode(t)
			writeLines(t, path, lines)
			first := row(seen)
			if first == nil {
				t.Fatal("no refusal evidence")
			}
			writeLines(t, path, append(lines[:2:2], after...))
			if got := refusalStopSaid(t, seen.assistantSessions()[0]); got == nil || *got != *first {
				t.Errorf("%s, not read again yet: evidence %+v, want %+v", name, got, first)
			}
			for node, n := range map[string]*Node{"a reread": seen, "a restarted node": assistantNode(t)} {
				if got := row(n); got == nil || *got != *first {
					t.Errorf("%s, %s, scan behind %t: evidence %+v, want %+v", name, node, behind, got, first)
				}
			}
		}
	}

	rewound := assistantNode(t)
	rewound.state.put(stopID, sessionState{Launcher: "claude", Cwd: rewound.home})
	writeLines(t, path, append(lines, reply))
	if row(rewound) == nil {
		t.Fatal("no refusal evidence before the rewind")
	}
	rewound.mu.Lock()
	m := rewound.metas[path]
	m.rewound, m.mtime = []string{"u", "r1", "e11"}, time.Time{} // as applyRewound leaves it
	rewound.metas[path] = m
	rewound.mu.Unlock()
	if got := row(rewound); got != nil {
		t.Errorf("a refusal gone back over still stops the conversation: %+v", got)
	}
}

// A category that arrives with a later record changes nothing else in the row, and must still reach the clients.
func TestRefusalStopReachesTheListKey(t *testing.T) {
	prompt := stopPrompt("u", "")
	rows := map[string]string{}
	for name, lines := range map[string][]string{
		"none":     {prompt},
		"unknown":  {prompt, stopNotice("r1", "u", noFallback, "")},
		"category": {prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`)},
	} {
		s := refusalStopRowOf(t, false, lines...)
		s.Rev, s.UpdatedAt = 1, time.Time{}
		key := nodekit.ListKey([]proto.Session{s}, 0)
		for other, k := range rows {
			if k == key {
				t.Errorf("%s and %s have one list key: the change would not be sent", name, other)
			}
		}
		rows[name] = key
	}
}

// A refused reply may have no words and no record of the runtime's own: the conversation still shows one line for it,
// and never two for one stop.
func TestRefusalStopShowsOneLine(t *testing.T) {
	prompt := stopPrompt("u", "")
	for _, tc := range []struct {
		name, category string
		lines          []string
	}{
		{"both records", "frontier_llm", []string{prompt, stopNotice("r1", "u", noFallback, `"frontier_llm"`), stopReply("e11", "r1", "<synthetic>", detailsRefusal(`"frontier_llm"`))}},
		{"the reply alone", "frontier_llm", []string{prompt, stopReply("e1", "u", "<synthetic>", detailsRefusal(`"frontier_llm"`))}},
		{"a reply with no words", "", []string{prompt, stopLine("assistant", "e1", "u", `"message":{"id":"m","role":"assistant","model":"primary-model","stop_reason":"refusal","content":[]}`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := assistantNode(t)
			path := filepath.Join(t.TempDir(), stopID+".jsonl")
			if err := os.WriteFile(path, []byte(strings.Join(tc.lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			n.paths[stopID] = path
			f, err := n.Transcript(stopID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Refresh(); err != nil {
				t.Fatal(err)
			}
			var shown []proto.ModelRefusal
			items, _, _ := f.Page(0, 100)
			for _, it := range items {
				if it.ModelRefusal != nil {
					shown = append(shown, *it.ModelRefusal)
				}
			}
			if len(shown) != 1 || shown[0].Category != tc.category {
				t.Fatalf("refusal lines %+v, want one of category %q", shown, tc.category)
			}
		})
	}
}

// ---- the refused turn stays in the transcript ----

const pruneID = "11111111-2222-3333-4444-555555555555"

func pruningLine(typ string, extra ...string) string {
	parts := []string{`"type":"` + typ + `"`}
	for _, e := range extra {
		if e = strings.TrimSuffix(e, ","); e != "" {
			parts = append(parts, e)
		}
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func prunePrompt(uuid, text string) string {
	return pruningLine("user", `"uuid":"`+uuid+`"`, `"message":{"role":"user","content":`+quote(text)+`}`)
}

// pruneVirtualPrompt is a user row Claude Code writes itself (a summary line, a tool note): no turn starts there.
func pruneVirtualPrompt(uuid, text string) string {
	return pruningLine("user", `"uuid":"`+uuid+`"`, `"isVirtual":true`, `"message":{"role":"user","content":`+quote(text)+`}`)
}

func pruneToolResult(uuid string) string {
	return pruningLine("user", `"uuid":"`+uuid+`"`,
		`"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}`)
}

func pruneAssistant(uuid, stopReason, content string) string {
	return pruningLine("assistant", `"uuid":"`+uuid+`"`, `"message":{"role":"assistant","model":"primary-model",`+
		stopReason+`"content":`+content+`}`)
}

func pruneSynthetic(uuid, extra, content string) string {
	return pruningLine("assistant", `"uuid":"`+uuid+`"`, extra,
		`"message":{"role":"assistant","model":"<synthetic>","content":`+content+`}`)
}

func pruneText(s string) string { return `[{"type":"text","text":` + quote(s) + `}]` }

// quote is JSON string quoting for the fixtures.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func cleanTurn(text string) []string {
	return []string{prunePrompt("u-"+text, text), pruneAssistant("a-"+text, `"stop_reason":"end_turn",`, pruneText("done "+text))}
}

func refusalTurnLines(text string) []string {
	return []string{
		prunePrompt("u-r-"+text, text),
		pruningLine("system", `"subtype":"model_refusal_no_fallback"`),
		pruneSynthetic("e-r-"+text, `"error":"invalid_request",`,
			pruneText("API Error: Opus 5.5 can't help with this. Start a new session to continue.")),
	}
}

// writePruneFile writes lines as a transcript file and returns its path.
func writePruneFile(t *testing.T, lines []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), pruneID+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readPruneFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A refused turn stays in the transcript: the next message, a compaction and a Resume leave every line of it, so the
// user can still read what was stopped and nothing rewrites the conversation behind them.
func TestAssistantSendKeepsARefusedTurn(t *testing.T) {
	f := cliTestBash(t)
	id, err := f.n.assistantSend(context.Background(), "", t.TempDir(), "claude", "first", nil, "", "", cliExec())
	if err != nil {
		t.Fatal(err)
	}
	f.idle(t, id)
	old := f.proc(id)
	if old == nil || old.cmd == nil || old.cmd.Process == nil {
		t.Fatal("no process for the first message")
	}
	writeClaudeSession(t, f.n.home, old.cmd.Process.Pid, id, "sdk-cli")
	path := filepath.Join(f.dir, id+".jsonl")
	lines := append([]string{}, cleanTurn("kept")...)
	lines = append(lines, refusalTurnLines("refused")...)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.n.mu.Lock()
	f.n.paths[id] = path
	f.n.metas[path] = quickMeta{}
	f.n.mu.Unlock()
	if _, err := f.n.assistantSend(context.Background(), id, "", "claude", "second", nil, "", "", cliExec()); err != nil {
		t.Fatal(err)
	}
	if got := f.proc(id); got == nil || got != old {
		t.Error("the idle process was replaced because of the refused turn")
	}
	if got := readPruneFile(t, path); !strings.HasPrefix(got, strings.Join(lines, "\n")+"\n") {
		t.Errorf("the refused turn was cut from the transcript:\n%s", got)
	}
	if left, _ := filepath.Glob(path + "*.bak"); len(left) != 0 {
		t.Errorf("the transcript was backed up for a cut: %v", left)
	}
	f.idle(t, id)
}

func TestAssistantCompactKeepsARefusedTurn(t *testing.T) {
	f := cliTestBash(t)
	id, err := f.n.assistantSend(context.Background(), "", t.TempDir(), "claude", "first", nil, "", "", cliExec())
	if err != nil {
		t.Fatal(err)
	}
	f.idle(t, id)
	path := filepath.Join(f.dir, id+".jsonl")
	whole := strings.Join(append(cleanTurn("kept"), refusalTurnLines("refused")...), "\n") + "\n"
	if err := os.WriteFile(path, []byte(whole), 0o600); err != nil {
		t.Fatal(err)
	}
	f.n.mu.Lock()
	f.n.paths[id] = path
	f.n.metas[path] = quickMeta{}
	held := f.n.takeAssistantLocked(id) // the compaction starts the process again over the transcript
	f.n.mu.Unlock()
	stopAndWait([]*assistantProc{held})
	if err := f.n.assistantCompact(context.Background(), id, false); err != nil {
		t.Fatal(err)
	}
	if got := readPruneFile(t, path); !strings.HasPrefix(got, whole) {
		t.Errorf("compacting cut the refused turn:\n%s", got)
	}
	if left, _ := filepath.Glob(path + "*.bak"); len(left) != 0 {
		t.Errorf("the transcript was backed up for a cut: %v", left)
	}
}

// Even a conversation whose only turn was refused is resumed as it is, not started again under its id.
func TestHerdrResumeKeepsARefusedOnlyTurn(t *testing.T) {
	n, f, home := herdrNode(t)
	cwd := mkdir(t, filepath.Join(home, "work"))
	n.state.put(pruneID, sessionState{Launcher: "claude", Cwd: cwd})
	path := writePruneFile(t, refusalTurnLines("one"))
	whole := readPruneFile(t, path)
	n.mu.Lock()
	n.paths[pruneID] = path
	n.mu.Unlock()
	f.reply("workspace.list", map[string]any{"workspaces": []any{}})
	f.reply("workspace.create", map[string]any{"workspace": map[string]any{"workspace_id": "w8"},
		"tab": map[string]any{"tab_id": "w8:t1"}, "root_pane": map[string]any{"pane_id": "w8:p1"}})
	startHerdr(f, "w8:p1", proto.StatusDone)
	f.setScreen("w8:p1", screenFixture(t, "claude-2.1.312-empty-162.txt"))
	if _, err := request(t, n, "session.start", map[string]any{"cwd": cwd, "launcher": "claude", "resume_session_id": pruneID}); err != nil {
		t.Fatal(err)
	}
	if sent := strings.Join(f.trace("pane.send_input"), "\n"); !strings.Contains(sent, "--resume "+pruneID) || strings.Contains(sent, "--session-id "+pruneID) {
		t.Errorf("the refused conversation was not resumed: %s", sent)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != whole {
		t.Errorf("the refused turn was cut before the resume: %v\n%s", err, b)
	}
}

const refusalTurnID = "44444444-0000-0000-0000-000000000001"

// pastTheTail is one line longer than the tail a quick read takes.
func pastTheTail() string {
	return `{"type":"api-request-blob","content":"` + strings.Repeat("x", quickTail+1) + `"}`
}

// recoverySends ends a turn with text over lines on a strict launcher and returns the model the request went out on
// again, "" when it did not.
func recoverySends(t *testing.T, text string, lines ...string) string {
	t.Helper()
	models, send := assistantRecoveryModels, assistantRecoverySend
	t.Cleanup(func() { assistantRecoveryModels, assistantRecoverySend = models, send })
	assistantRecoveryModels = func(context.Context, *Node, string) (proto.LauncherModels, error) {
		return proto.LauncherModels{Models: []proto.AgentModel{{ID: "primary-model"}, {ID: "fallback-model"}}}, nil
	}
	sent := make(chan string, 1)
	assistantRecoverySend = func(_ context.Context, _ *Node, _ *assistantProc, _, _ string, execution modelExecution) error {
		sent <- execution.Model
		return nil
	}
	n := assistantNode(t)
	writeRefusalTranscript(t, n, refusalTurnID, lines...)
	p := &assistantProc{id: refusalTurnID, agent: "claude", launcher: "claude", model: modelExecution{Model: "primary-model", Strict: true}}
	n.processes.Register(refusalTurnID, "", p)
	if !n.recoverAssistantResult(p, true, text, n.claudeResultKinds(refusalTurnID)...) {
		return ""
	}
	select {
	case model := <-sent:
		return model
	case <-time.After(10 * time.Second):
		t.Fatal("the turn was taken for recovery and never sent")
		return ""
	}
}

// A refused turn is not sent again however far behind the end of the transcript its record is, nor when only the error's
// words say so; the same failure without a refusal still is.
func TestRecoveryAsksWhetherTheTurnWasRefused(t *testing.T) {
	const down = "API Error: 503 no eligible upstream"
	reply := refusalFrontierReply(`"isApiErrorMessage":true,`)
	for _, tc := range []struct {
		name, text string
		lines      []string
		again      bool
	}{
		{"refused, its records behind the tail", down, []string{refusalStopPrompt, refusalStopRow, reply, pastTheTail()}, false},
		{"not refused, a line as long", down, []string{refusalStopPrompt, pastTheTail()}, true},
		{"an earlier turn was refused", down, []string{refusalStopPrompt, refusalStopRow, reply, stopPrompt("u2", "e"), pastTheTail()}, true},
		{"refused by its words alone", "API Error: 503 safety classifier refused", []string{refusalStopPrompt}, false},
		{"an ordinary 503", "API Error: 503 Service Unavailable", []string{refusalStopPrompt}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if model := recoverySends(t, tc.text, tc.lines...); (model != "") != tc.again {
				t.Errorf("sent again on %q, want sent again %t", model, tc.again)
			}
		})
	}
}

// The record of an earlier turn's refusal can be written after the next turn began: that turn did not stop on it, and one
// that did keeps its own.
func TestRefusalStopOfAnEarlierTurn(t *testing.T) {
	late := stopNotice("r1", "u", noFallback, `"cyber"`)
	next := []string{stopPrompt("u", ""), stopPrompt("u22", "u")}
	answered := append(next[:2:2], stopReply("a22", "u22", "primary-model", `"stop_reason":"end_turn"`), late)
	if got := refusalStopSaid(t, refusalStopRowOf(t, false, answered...)); got != nil {
		t.Errorf("an answered turn stopped on the one before: %+v", got)
	}
	refused := append(next[:2:2], stopReply("e22", "u22", "<synthetic>", detailsRefusal(`"frontier_llm"`)))
	want := refusalStopSaid(t, refusalStopRowOf(t, false, refused...))
	if want == nil || want.Category != "frontier_llm" {
		t.Fatalf("the turn's own refusal: %+v", want)
	}
	if got := refusalStopSaid(t, refusalStopRowOf(t, false, append(refused, late)...)); got == nil || got.ID != want.ID || got.Category != want.Category {
		t.Errorf("with the late record of the turn before: %+v, want %+v", got, want)
	}
}
