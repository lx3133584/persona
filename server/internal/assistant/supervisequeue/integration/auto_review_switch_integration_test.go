package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/codereview"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/ports"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

// The owner's main switch of automatic code review (assistant.auto_review_enabled), driven from outside: a finished
// task, the node's calls, the settings API and a review started by hand.

const (
	switchedOffReason = "总开关已关闭" // i18n-ignore: supervisor prompt
	switchUnread      = "读不到"    // i18n-ignore: supervisor prompt
	handReviewModel   = "claude-sonnet-4-6"
)

// unreadProfileStore cannot read the Assistant settings; every other row reads as before.
type unreadProfileStore struct{ *autoReviewStore }

func (s unreadProfileStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	if key == "assistant" {
		return false, errors.New("the settings row cannot be read")
	}
	return s.autoReviewStore.Setting(ctx, key, out)
}

// switchEnv has a finished task, and review.code names the reviewer of both kinds of review.
func switchEnv(t *testing.T) (*assistant.Service, *autoReviewStore, *autoReviewHub) {
	t.Helper()
	svc, st, hub := newAutoReviewEnv(t, proto.Session{
		SessionID: arWorkerSess, MachineID: "box", Cwd: arWorktree, WorkspaceCwd: arWorktree,
		RepoRoot: arRepoRoot, Worktree: arWorktree, Launcher: "claude", Agent: "claude",
		Model: "claude-opus-5-5", Status: proto.StatusDone, LastText: "Done, tests pass.", UpdatedAt: time.Now().UTC(),
	}, nil, nil)
	st.seedSetting(models.ModelRecordKey(models.PurposeReviewCode), models.ModelRecord{
		Binding: assistantwire.ModelBinding{Provider: "launcher.claude", Model: handReviewModel},
	})
	return svc, st, hub
}

// restarted is a manager that starts on store with nothing in memory.
func restarted(hub *autoReviewHub, store assistant.Store) *assistant.Service {
	return assistant.New(assistant.Options{Hub: hub, Devices: autoReviewDevices{hub: hub},
		Store: func() assistant.Store { return store }, Modules: []modapi.Module{}, Logf: hub.logf})
}

func putSwitch(t *testing.T, svc *assistant.Service, on bool) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPut, "/api/v1/assistant", strings.NewReader(fmt.Sprintf(`{"auto_review_enabled":%v}`, on)))
	r.Header.Set(assistantwire.RoleHeader, "full")
	r.Header.Set(assistantwire.ManagerHeader, "assistant")
	w := httptest.NewRecorder()
	svc.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT auto_review_enabled=%v = %d %s", on, w.Code, w.Body)
	}
}

// holdNode keeps the node's next call of method waiting until release.
func holdNode(t *testing.T, hub *autoReviewHub, method string) (held <-chan struct{}, release func()) {
	t.Helper()
	entered, open := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(open) })
	t.Cleanup(release)
	hold := sync.OnceFunc(func() { close(entered); <-open })
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.onCall = func(m string) {
		if m == method {
			hold()
		}
	}
	return entered, release
}

func awaitHeld(t *testing.T, hub *autoReviewHub, held <-chan struct{}) {
	t.Helper()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatalf("the node was not asked\nlogs:\n%s", hub.dumpLogs())
	}
}

func (h *autoReviewHub) called(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.methods {
		if m == method {
			n++
		}
	}
	return n
}

// task is the finished task's supervision as stored.
func (s *autoReviewStore) task() db.TodoSupervisionRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.supervision[0]
}

// autoRun is the automatic review on the task's ledger.
type autoRun struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	SessionID   string `json:"session_id"`
	Error       string `json:"error"`
	Findings    string `json:"findings"`
	Model       string `json:"model"`
	ReworkRound int    `json:"rework_round"`
}

func autoRunOf(st *autoReviewStore) autoRun {
	var out autoRun
	if saved, ok := st.persistedAutoReview(arTodoID); ok {
		raw, _ := json.Marshal(saved)
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// awaitAutoRun waits until the automatic review has a reviewer or has ended.
func awaitAutoRun(t *testing.T, st *autoReviewStore, hub *autoReviewHub) autoRun {
	t.Helper()
	waitAutoReview(t, hub, "the automatic review to have a reviewer or end", func() bool {
		a := autoRunOf(st)
		return a.ID != "" && (a.State != "running" || a.SessionID != "")
	})
	return autoRunOf(st)
}

// reviewByHand is what the owner's Review on the worker's conversation answers.
func reviewByHand(svc *assistant.Service) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		svc.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/sessions/box/"+arWorkerSess+"/review", strings.NewReader(`{}`)))
		done <- w
	}()
	return done
}

// readsByHand requires the review started by hand to have its own reviewer on the configured model, and finishes it.
func readsByHand(t *testing.T, svc *assistant.Service, st *autoReviewStore, hub *autoReviewHub, answer <-chan *httptest.ResponseRecorder) {
	t.Helper()
	var started assistantwire.SessionReviewStartResponse
	select {
	case w := <-answer:
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &started) != nil || !started.Running || started.ReviewerSessionID == "" {
			t.Fatalf("the review by hand = %d %s", w.Code, w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the review by hand did not answer\nlogs:\n%s", hub.dumpLogs())
	}
	starts := hub.snapshotStarts()
	if len(starts) != 1 || starts[0]["launcher"] != "claude" || starts[0]["model"] != handReviewModel || starts[0]["permission_mode"] != proto.ModePlan {
		t.Fatalf("reviewers started: %v, want the one of the review by hand", starts)
	}
	reviewer := string(started.ReviewerSessionID)
	hub.mu.Lock()
	if hub.closedSessions[reviewer] {
		t.Error("the reviewer was closed while it read")
	}
	hub.transcript[reviewer] = []proto.Item{{Kind: proto.KindText, Role: "assistant", Text: "P1 auth.go:1 Missing retry\n<review-findings count=\"1\" blocking=\"1\"/>"}}
	hub.mu.Unlock()
	svc.TurnEnded(t.Context(), assistant.SessionRef{MachineID: "box", SessionID: reviewer})
	waitAutoReview(t, hub, "the findings of the review by hand", func() bool {
		return slices.ContainsFunc(handReviews(st), func(r handReview) bool { return r.State == "pending" && strings.Contains(r.Findings, "Missing retry") })
	})
}

type handReview struct {
	State    string `json:"state"`
	Error    string `json:"error"`
	Findings string `json:"findings"`
}

func handReviews(st *autoReviewStore) []handReview {
	var doc struct {
		Reviews []handReview `json:"reviews"`
	}
	_ = json.Unmarshal(st.rawSetting("assistant.session_reviews"), &doc)
	return doc.Reviews
}

// Off, a finished task goes to its supervisor at once with the reason, whichever reviewer is configured and whatever its
// direction asks for, and so it does while nobody can tell whether it is off. On, the same configuration reviews.
func TestAutoReviewMainSwitchIsAboveEveryReviewer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		saved    any // auto_review_enabled as stored
		unread   bool
		policy   assistantwire.AutoReviewPolicy
		reviewed bool
		told     string // the supervisor's reason
	}{
		{name: "off", saved: false, told: switchedOffReason},
		{name: "off, a direction that asks for review", saved: false, policy: assistantwire.AutoReviewPolicyBeforeLeader, told: switchedOffReason},
		{name: "off, but the settings cannot be read", saved: false, unread: true, told: switchUnread},
		{name: "never saved", reviewed: true},
		{name: "on", saved: true, reviewed: true},
		{name: "on, a direction that is off", saved: true, policy: assistantwire.AutoReviewPolicyOff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, st, hub := switchEnv(t)
			hub.mu.Lock()
			hub.hello.Agents.Review = assistantwire.ReviewConfig{Launcher: "codex", Model: "gpt-5"} // the other place that names one
			hub.mu.Unlock()
			saved := map[string]any{"machine_id": "server", "main": arMainConv, "main_machine_id": "server", "auto_supervision_mode": "all"}
			if tc.saved != nil {
				saved["auto_review_enabled"] = tc.saved
			}
			st.seedSetting("assistant", saved)
			if tc.policy != "" {
				st.seedSetting("assistant.directions", map[string]any{arMainConv: map[string]any{"by": "user", "at": time.Now().UTC(), "auto_review_policy": tc.policy}})
			}
			var store assistant.Store = st
			if tc.unread {
				store = unreadProfileStore{st}
			}
			triggerDoneCheck(t, restarted(hub, store), arTodoID)
			if tc.reviewed {
				if a := awaitAutoRun(t, st, hub); a.SessionID == "" || a.Model != handReviewModel {
					t.Fatalf("reviewed by %+v, want the configured reviewer", a)
				}
				return
			}
			waitAutoReview(t, hub, "the task to leave its Agent", func() bool { return st.task().State == "pending_review" || autoRunOf(st).ID != "" })
			if a := autoRunOf(st); a.ID != "" || st.task().State != "pending_review" {
				t.Fatalf("an automatic review began: state=%q review=%+v", st.task().State, a)
			}
			if n := hub.called("git.review") + hub.called("worktree.snapshot") + hub.called("session.start"); n != 0 {
				t.Fatalf("the node was asked for a review %d times", n)
			}
			digest := flushQueuedReviewDigest(t, st, hub, arTodoID, false)
			if tc.told != "" && !strings.Contains(digest, tc.told) || tc.told == "" && strings.Contains(digest, switchedOffReason) {
				t.Fatalf("the supervisor's message, want the reason %q:\n%s", tc.told, digest)
			}
		})
	}
}

// Off holds from the moment it is saved, also while the node is still asked whether the task can be reviewed.
func TestAutoReviewSwitchedOffBeforeItBegins(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("saved %v", on), func(t *testing.T) {
			svc, st, hub := switchEnv(t)
			held, release := holdNode(t, hub, "worktree.status")
			var check sync.WaitGroup
			check.Go(func() { triggerDoneCheck(t, svc, arTodoID) }) // it waits for the node itself
			awaitHeld(t, hub, held)
			putSwitch(t, svc, on)
			release()
			check.Wait()
			waitAutoReview(t, hub, "the task to leave its Agent", func() bool { return st.task().State == "pending_review" || autoRunOf(st).ID != "" })
			if a := autoRunOf(st); (a.ID != "") != on {
				t.Fatalf("switch %v: state=%q review=%+v", on, st.task().State, a)
			}
		})
	}
}

func (h *autoReviewHub) sentToWorker() (n int) {
	for _, s := range h.snapshotSends() {
		if s.SessionID == arWorkerSess && strings.Contains(s.Text, "Missing retry") {
			n++
		}
	}
	return n
}

// blocked reports a blocking finding as the running review's reviewer.
func blocked(t *testing.T, svc *assistant.Service, st *autoReviewStore, hub *autoReviewHub) {
	t.Helper()
	run := autoRunOf(st)
	hub.mu.Lock()
	hub.transcript[run.SessionID] = []proto.Item{{Kind: proto.KindText, Role: "assistant", Text: "P1 auth.go:1 Missing retry\n<review-findings count=\"1\" blocking=\"1\"/>"}}
	hub.mu.Unlock()
	svc.TurnEnded(t.Context(), assistant.SessionRef{MachineID: "box", SessionID: run.SessionID})
}

// wantRework requires the task to be back with its Agent for its first round, as the review's.
func wantRework(t *testing.T, st *autoReviewStore) {
	t.Helper()
	task, a := st.task(), autoRunOf(st)
	if task.State != "rework" || task.Round != 1 || !strings.Contains(string(task.Reviews), "Missing retry") || a.State != "blocking" || a.Error != "" || a.ReworkRound != 1 {
		t.Fatalf("the task: state=%q round=%d reviews=%s, review %+v", task.State, task.Round, task.Reviews, a)
	}
}

// A review that began before the switch went off is not called back: its reviewer starts and reads to the end. What it
// found goes to the supervisor alone, and no round of rework is counted.
func TestAutoReviewSwitchedOffWhileItRuns(t *testing.T) {
	const (
		changeRead = "while the change is read"
		reading    = "while the reviewer reads"
		sendBack   = "while the Agent's worktree is checked before the findings go back"
	)
	for _, at := range []string{changeRead, reading, sendBack} {
		for _, on := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, saved %v", at, on), func(t *testing.T) {
				svc, st, hub := switchEnv(t)
				held, release := (<-chan struct{})(nil), func() {}
				if at == changeRead {
					held, release = holdNode(t, hub, "git.review")
				}
				triggerDoneCheck(t, svc, arTodoID)
				if at == changeRead {
					awaitHeld(t, hub, held)
					putSwitch(t, svc, on)
					release()
				}
				if a := awaitAutoRun(t, st, hub); a.SessionID == "" || len(hub.snapshotStarts()) != 1 {
					t.Fatalf("the review that had begun has no reviewer: %+v, starts %v", a, hub.snapshotStarts())
				}
				if at == reading {
					putSwitch(t, svc, on)
				}
				if at == sendBack {
					held, release = holdNode(t, hub, "worktree.status")
				}
				blocked(t, svc, st, hub)
				if at == sendBack {
					awaitHeld(t, hub, held)
					putSwitch(t, svc, on)
					release()
				}
				if on {
					waitAutoReview(t, hub, "the findings to reach the Agent", func() bool { return hub.sentToWorker() == 1 })
					wantRework(t, st)
					return
				}
				waitAutoReview(t, hub, "the review to end", func() bool { return autoRunOf(st).State != "running" })
				task, a := st.task(), autoRunOf(st)
				if task.State != "pending_review" || task.Round != 0 || strings.Contains(string(task.Reviews), "rework") ||
					a.State != "blocking" || a.ReworkRound != 0 || !strings.Contains(a.Findings, "Missing retry") || !strings.Contains(a.Error, switchedOffReason) {
					t.Fatalf("the task: state=%q round=%d reviews=%s, review %+v", task.State, task.Round, task.Reviews, a)
				}
				if digest := flushQueuedReviewDigest(t, st, hub, arTodoID, false); !strings.Contains(digest, "Missing retry") || !strings.Contains(digest, switchedOffReason) {
					t.Fatalf("the supervisor's message has no findings, or no reason:\n%s", digest)
				}
				if n := hub.sentToWorker(); n != 0 {
					t.Fatalf("the findings went back to the Agent %d times", n)
				}
			})
		}
	}
}

// queueStore keeps the worker's conversation as one whose next message is queued: it is moving to another engine, has a
// message queued already, or has a handoff that goes with the next one.
type queueStore struct {
	*autoReviewStore
	ports.LogicalSwitchStore
	moving, pending, handoff bool
	queued                   chan string
}

func (s queueStore) LogicalConversation(_ context.Context, machine, session string) (*db.LogicalConversation, error) {
	if session != arWorkerSess {
		return nil, nil
	}
	c := &db.LogicalConversation{MachineID: machine, SessionID: session, Epoch: 2, Segments: []logwire.Segment{{
		ID: "seg-2", Ordinal: 2, MachineID: machine, SessionID: session, Engine: "claude", Launcher: "claude", State: "active"}}}
	if s.moving {
		c.Switch = &db.ConversationSwitch{OperationID: "op-1", ExpectedEpoch: 2, SourceSegment: "seg-2", Phase: "preparing", CreatedAt: time.Now()}
	}
	return c, nil
}
func (s queueStore) LogicalConversations(ctx context.Context) ([]db.LogicalConversation, error) {
	c, _ := s.LogicalConversation(ctx, "box", arWorkerSess)
	return []db.LogicalConversation{*c}, nil
}
func (s queueStore) AcquireConversationLease(ctx context.Context, r db.ConversationLeaseRequest) (*db.ConversationLease, *db.LogicalConversation, error) {
	c, err := s.LogicalConversation(ctx, r.Machine, r.Session)
	return &db.ConversationLease{Epoch: r.Epoch}, c, err
}
func (queueStore) ReleaseConversationLease(context.Context, *db.ConversationLease) error { return nil }
func (s queueStore) ConversationInputPending(context.Context, string, string) (bool, error) {
	return s.pending, nil
}
func (s queueStore) ConversationPendingHandoff(context.Context, string, string, string) (json.RawMessage, error) {
	if s.handoff {
		return json.RawMessage(`{"text":"where it stood"}`), nil
	}
	return nil, nil
}
func (queueStore) ConversationInputReceipt(context.Context, string, string, string, json.RawMessage) (string, error) {
	return "", nil
}
func (s queueStore) EnqueueConversationInput(_ context.Context, _, _, _ string, _ int64, input json.RawMessage) error {
	s.queued <- string(input)
	return nil
}

// With the switch on, findings for a conversation that cannot take them yet wait in its queue, as any message does: the
// task is in rework and the round counts. Turning the switch off then does not call them back.
func TestAutoReviewFindingsWaitInTheConversationsQueue(t *testing.T) {
	for name, store := range map[string]queueStore{
		"it moves to another engine":      {moving: true},
		"a message is queued already":     {pending: true},
		"a handoff goes with the message": {handoff: true},
	} {
		t.Run(name, func(t *testing.T) {
			_, st, hub := switchEnv(t)
			store.autoReviewStore, store.queued = st, make(chan string, 8)
			svc := restarted(hub, store)
			triggerDoneCheck(t, svc, arTodoID)
			awaitAutoRun(t, st, hub)
			blocked(t, svc, st, hub)
			waitAutoReview(t, hub, "the findings to be queued", func() bool {
				return len(store.queued) != 0 || strings.Contains(string(st.rawSetting(relaySettingKey)), codereview.WhyReworkUnsent)
			})
			if len(store.queued) != 1 || hub.sentToWorker() != 0 {
				t.Fatalf("queued %d times, sent %d times\nlogs:\n%s", len(store.queued), hub.sentToWorker(), hub.dumpLogs())
			}
			if input := <-store.queued; !strings.Contains(input, "Missing retry") {
				t.Fatalf("queued %s", input)
			}
			wantRework(t, st)
			putSwitch(t, svc, false)
			wantRework(t, st)
		})
	}
}

// A review started by hand that shares an automatic one's reviewer goes on when the switch goes off: that reviewer reads
// to the end and both get its findings, the automatic one's for the supervisor alone.
func TestAutoReviewSwitchedOffLeavesASharedReviewByHandRunning(t *testing.T) {
	svc, st, hub := switchEnv(t)
	held, release := holdNode(t, hub, "worktree.snapshot")
	triggerDoneCheck(t, svc, arTodoID)
	awaitHeld(t, hub, held)
	answer := reviewByHand(svc)
	putSwitch(t, svc, false)
	release()
	readsByHand(t, svc, st, hub, answer)
	waitAutoReview(t, hub, "the automatic review to end", func() bool { return autoRunOf(st).State != "running" })
	if a := autoRunOf(st); st.task().State != "pending_review" || !strings.Contains(a.Findings, "Missing retry") || hub.sentToWorker() != 0 {
		t.Fatalf("the automatic review: task %q, %d sent, %+v", st.task().State, hub.sentToWorker(), a)
	}
}

// Turning automatic review off leaves the saved reviewer as it is: a review by hand reads with it, and the same one
// reviews automatically once the switch is on again.
func TestAutoReviewSwitchKeepsTheReviewer(t *testing.T) {
	record := models.ModelRecordKey(models.PurposeReviewCode)
	switchedOff := func(t *testing.T) (*assistant.Service, *autoReviewStore, *autoReviewHub) {
		t.Helper()
		svc, st, hub := switchEnv(t)
		before := string(st.rawSetting(record))
		putSwitch(t, svc, false)
		triggerDoneCheck(t, svc, arTodoID)
		waitAutoReview(t, hub, "the task to wait for its supervisor", func() bool { return st.task().State == "pending_review" || autoRunOf(st).ID != "" })
		if a := autoRunOf(st); a.ID != "" || len(hub.snapshotStarts()) != 0 {
			t.Fatalf("an automatic review began with the switch off: %+v", a)
		}
		if after := string(st.rawSetting(record)); after != before {
			t.Fatalf("the saved reviewer changed from %s to %s", before, after)
		}
		return svc, st, hub
	}
	t.Run("a review by hand", func(t *testing.T) {
		svc, st, hub := switchedOff(t)
		readsByHand(t, svc, st, hub, reviewByHand(svc))
	})
	t.Run("on again", func(t *testing.T) {
		svc, st, hub := switchedOff(t)
		putSwitch(t, svc, true)
		st.mu.Lock()
		st.supervision[0].State = "" // the Agent finished again
		st.mu.Unlock()
		triggerDoneCheck(t, restarted(hub, st), arTodoID)
		if a := awaitAutoRun(t, st, hub); a.SessionID == "" || a.Model != handReviewModel {
			t.Fatalf("automatic review did not come back with its reviewer: %+v", a)
		}
	})
}
