package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/fleetview"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/wireids"
)

// relayText is a message another conversation sent, as its manager hands it over.
func relayText(id string) string {
	return prompts.RelayMessageText("HOLD_UNTIL_CANCEL stop the build", &proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "lead"}, id)
}

const relayOne, relayTwo = "relay-0123456789abcdef01234567", "relay-89abcdef0123456789abcdef"

// queueEdits is a queue whose messages the user takes out in an app. A manager sends a message of another conversation again when it
// finds it nowhere, so the row names the ones that the user took out here, and no other.
type queueEdits struct {
	n      *Node
	id     string
	queue  func(text string) // one more waits
	read   func()            // the Agent takes the first
	settle func()            // what the Agent still says after an edit
	starts bool              // the Agent says which message it started: an edit of that one is told so
}

// edit is what an app sends: the places that stay, and the queue that it shows, nil from one that does not say.
func (q queueEdits) edit(t *testing.T, saw []string, keep ...int) string {
	t.Helper()
	params := map[string]any{"session_id": q.id, "keep": append([]int{}, keep...)}
	if saw != nil {
		params["expected_queue"] = saw
	}
	_, err := nodeCall(t, q.n, "session.queue.edit", params)
	q.settle()
	return rpcCode(err)
}

func testRelaysTakenOut(t *testing.T, start func(*testing.T) queueEdits) {
	const own = "HOLD_UNTIL_CANCEL the user's own"
	one, two := relayText(relayOne), relayText(relayTwo)
	for name, tc := range map[string]struct {
		run         func(*testing.T, queueEdits) string // answers the code of the last edit's refusal
		left, named []string
	}{
		"the only one": {func(t *testing.T, q queueEdits) string {
			q.queue(one)
			return q.edit(t, []string{one})
		}, nil, []string{relayOne}},
		"one of two with the same words": {func(t *testing.T, q queueEdits) string {
			q.queue(one)
			q.queue(two)
			return q.edit(t, []string{one, two}, 1)
		}, []string{two}, []string{relayOne}},
		"they change places": {func(t *testing.T, q queueEdits) string {
			q.queue(one)
			q.queue(two)
			return q.edit(t, []string{one, two}, 1, 0)
		}, []string{two, one}, nil},
		"another came in before the edit did": {func(t *testing.T, q queueEdits) string {
			q.queue(own)
			q.queue(one)
			return q.edit(t, []string{own})
		}, []string{own, one}, nil},
		"it was read, and another is in its place": {func(t *testing.T, q queueEdits) string {
			q.queue(one)
			q.read()
			q.queue(two)
			return q.edit(t, []string{one})
		}, []string{two}, nil},
		"two in a row, and another is in the second one's place": {func(t *testing.T, q queueEdits) string {
			q.queue(own)
			q.queue(one)
			if code := q.edit(t, []string{own, one}, 1); code != "" {
				t.Fatalf("the first edit was refused: %s", code)
			}
			q.read()
			q.queue(two)
			return q.edit(t, []string{one})
		}, []string{two}, nil},
		"an app that does not say what it shows": {func(t *testing.T, q queueEdits) string {
			q.queue(own)
			q.queue(one)
			return q.edit(t, nil)
		}, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			q := start(t)
			want := ""
			if len(tc.left) > 0 && tc.named == nil && name != "they change places" {
				want = "queue_changed"
				if q.starts && strings.Contains(name, "another is in") {
					want = "queue_taken"
				}
			}
			if code := tc.run(t, q); code != want {
				t.Fatalf("the edit answered %q, want %q", code, want)
			}
			var named []wireids.ClientMsgID
			for _, id := range tc.named {
				named = append(named, wireids.ClientMsgID(proto.SegmentOnceIDPrefix+id))
			}
			row := listed(t, q.n)[q.id]
			if !slices.Equal(row.Queued, tc.left) {
				t.Errorf("%q waits, want %q", row.Queued, tc.left)
			}
			if got := row.WithdrawnQueuedIDs(); !slices.Equal(got, named) {
				t.Errorf("named %q, want %q", got, named)
			}
		})
	}
}

// Claude Code answers that it gave a message back, and says so on a line of its own, in either order.
func TestClaudeQueueNamesARelayTakenOut(t *testing.T) {
	for name, lineFirst := range map[string]bool{"the answer first": false, "the line first": true} {
		t.Run(name, func(t *testing.T) {
			testRelaysTakenOut(t, func(t *testing.T) queueEdits {
				n, p, f := queueTestProc(t)
				var late []string
				f.onControl = func(req map[string]any) {
					id, _ := req["message_uuid"].(string)
					if lineFirst {
						lifecycle(n, p, id, "cancelled")
					} else {
						late = append(late, id)
					}
				}
				return queueEdits{n, queueTestID, func(text string) { writeQueued(t, n, p, f, text) }, func() {
					p.mu.Lock()
					id := p.queuedLocked()[0].id
					p.mu.Unlock()
					lifecycle(n, p, id, "started")
				}, func() {
					for _, id := range late {
						lifecycle(n, p, id, "cancelled")
					}
					late = nil
					for _, l := range f.userLines() { // one that changed places was written again
						lifecycle(n, p, l.id, "queued")
					}
				}, true}
			})
		})
	}
	t.Run("claude took it first", func(t *testing.T) {
		n, _, f := queueTestProc(t, relayText(relayOne))
		f.taken[f.userLines()[0].id] = true
		q := queueEdits{n: n, id: queueTestID, settle: func() {}}
		if code := q.edit(t, []string{relayText(relayOne)}); code != "queue_taken" {
			t.Errorf("the edit answered %q, want queue_taken", code)
		}
		if row := listed(t, n)[queueTestID]; len(row.WithdrawnQueuedIDs()) > 0 {
			t.Errorf("named %q, which claude has", row.WithdrawnQueuedIDs())
		}
	})
}

// stuckList is a node's connection to its manager on which a session list does not get through until it is let go.
type stuckList struct {
	io.Writer
	free chan struct{}
}

func (w *stuckList) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte(`"sessions.changed"`)) {
		<-w.free
	}
	return w.Writer.Write(b)
}

// The refusal of an edit goes first and the list with the new queue after it: a list that is slow to write does not hold it up.
func TestRefusedQueueEditDoesNotWaitForTheList(t *testing.T) {
	n, _, _ := queueTestProc(t, "another")
	n2hR, n2hW := io.Pipe()
	h2nR, h2nW := io.Pipe()
	wire := &stuckList{Writer: n2hW, free: make(chan struct{})}
	n.peer = rpc.New("n", wire)
	n.peer.OnRequest, n.peer.TrackReplies = n.handle, true // as Serve does
	hub := rpc.New("h", h2nW)
	lists := make(chan []proto.Session, 1)
	hub.OnEvent = func(event string, params json.RawMessage) {
		var p struct {
			Sessions []proto.Session `json:"sessions"`
		}
		if event == "sessions.changed" && json.Unmarshal(params, &p) == nil {
			lists <- p.Sessions
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	go func() { _ = n.peer.Serve(ctx, h2nR) }()
	go func() { _ = hub.Serve(ctx, n2hR) }()
	letGo := sync.OnceFunc(func() { close(wire.free) })
	defer func() { letGo(); _, _ = n2hW.Close(), h2nW.Close() }()

	edit, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	err := hub.Call(edit, "session.queue.edit", map[string]any{"session_id": queueTestID, "keep": []int{}, "expected_queue": []string{"chosen"}}, nil)
	if rpcCode(err) != "queue_changed" {
		t.Errorf("while no list gets through, the edit answered %v, want queue_changed", err)
	}
	letGo()
	select {
	case list := <-lists:
		if len(list) != 1 || !slices.Equal(list[0].Queued, []string{"another"}) {
			t.Errorf("the list after the refusal is %+v, want the queue there is now", list)
		}
	case <-ctx.Done():
		t.Error("no list came after the refusal")
	}
}

// The same where the queue is the runtime's own (Cursor), end to end: sent as a manager sends it, taken out as an app does.
func TestRuntimeQueueNamesARelayTakenOut(t *testing.T) {
	testRelaysTakenOut(t, func(t *testing.T) queueEdits {
		n, workDir := setupCursorACPQueueTest(t, "22222222-3333-4444-8555-666666666666")
		call := func(method string, params map[string]any, into any) {
			t.Helper()
			raw, err := nodeCall(t, n, method, params)
			if err == nil && into != nil {
				err = json.Unmarshal(raw, into)
			}
			if err != nil {
				t.Fatalf("%s: %v", method, err)
			}
		}
		var started struct {
			Session proto.Session `json:"session"`
		}
		call("session.start", map[string]any{"cwd": workDir, "launcher": "cursor", "prompt": "HOLD_UNTIL_CANCEL initial", "permission_mode": "bypassPermissions"}, &started)
		sid := started.Session.SessionID
		waits := 0
		listed := func() {
			t.Helper()
			waitCursorACPCondition(t, 5*time.Second, func() bool {
				row := findCursorACPSessionRow(t, n, sid)
				return row != nil && row.Status == proto.StatusWorking && len(row.Queued) == waits
			})
		}
		listed()
		n.state.updateOrCreate(sid, sessionState{}, func(st *sessionState) bool {
			st.Launcher, st.RuntimeAssistant, st.OriginKnown = "cursor", true, true
			return true
		})
		return queueEdits{n, sid, func(text string) {
			msg := map[string]any{"session_id": sid, "text": text, "origin_known": true, "resume_only": true}
			if id := prompts.RelayMessageID(text); id != "" {
				msg["once_id"], msg["client_msg_id"] = id, proto.SegmentOnceIDPrefix+id
			}
			var sent struct {
				Queued bool `json:"queued"`
			}
			if call("assistant.send", msg, &sent); !sent.Queued {
				t.Fatalf("%q does not wait", text)
			}
			waits++
			listed()
		}, func() {
			call("session.interrupt", map[string]any{"session_id": sid}, nil)
			waits--
			listed()
		}, func() {
			waits = len(findCursorACPSessionRow(t, n, sid).Queued)
		}, false}
	})
}

// The manager words "【来自 X】" in the user's language for a queue read off a terminal. In one that the edit is compared with, the words
// are the user's own and stay: worded anew, the message could never be taken out.
func TestQueuedMessageIsTakenOutInEveryLanguage(t *testing.T) {
	for _, lang := range []i18n.Lang{i18n.ZhHans, i18n.En, i18n.Ja} {
		t.Run(string(lang), func(t *testing.T) {
			n, _, _ := queueTestProc(t, "【来自 Ann】call her back")
			row := listed(t, n)[queueTestID]
			row.Assistant = true // as the manager marks it
			fleetview.LocalizeSession(lang, &row)
			q := queueEdits{n: n, id: queueTestID, settle: func() {}}
			if code := q.edit(t, row.Queued); code != "" {
				t.Errorf("taking out %q was refused: %s", row.Queued, code)
			}
			if left := listed(t, n)[queueTestID].Queued; len(left) > 0 {
				t.Errorf("%q still waits", left)
			}
		})
	}
}
