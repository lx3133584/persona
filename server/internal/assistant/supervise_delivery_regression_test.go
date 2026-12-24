//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/admissionline"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestWorkerReportBookkeepsWhenAutomaticSupervisionIsOff(t *testing.T) {
	s, _, task := newSupervisedServiceOn(t, newContainerWorkspaceMemStore())
	setSettings(t, s, func(v *Settings) { v.AutoSupervisionMode = supervisionModeOff })
	now := time.Now()
	ctx := context.WithValue(t.Context(), queuedReportDeliveryKey{}, true)
	a := task.Agents[0]
	s.taskSpaces.mu.Lock()
	locksBefore := len(s.taskSpaces.locks)
	s.taskSpaces.mu.Unlock()
	args, _ := json.Marshal(map[string]any{"kind": upReportBlocked, "text": "blocked", "report_id": "11111111-1111-4111-8111-111111111111", "reported_at": now})
	if _, err := s.reportToSupervisor(ctx, a.MachineID, a.SessionID, args, now); err != nil {
		t.Fatalf("worker report rejected with supervision off: %v", err)
	}
	s.taskSpaces.mu.Lock()
	locksAfter := len(s.taskSpaces.locks)
	s.taskSpaces.mu.Unlock()
	if locksAfter != locksBefore {
		t.Fatalf("report UUID retained a task-space lock: before=%d after=%d", locksBefore, locksAfter)
	}
	if pending := storedSupervisePending(t, s); len(pending) != 0 {
		t.Fatalf("supervision-off report was spooled as a wake: %+v", pending)
	}
	current, _ := s.todoNow(task.ID)
	if progress := current.Supervision.Progress; progress == nil || progress.Kind != upReportBlocked {
		t.Fatalf("missing report progress: %+v", progress)
	}
	items, err := s.feedItems(ctx, task.Supervision.Supervisor, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Kind == feedReport && item.Ref == task.ID && strings.Contains(string(item.Body), "blocked") {
			return
		}
	}
	t.Fatal("report is missing from the supervisor's feed")
}

func TestRejectedWorkerReportDoesNotRepeatBlockedNotice(t *testing.T) {
	store := newContainerWorkspaceMemStore()
	s, _, todo := newSupervisedServiceOn(t, store)
	ctx := t.Context()
	now := time.Now().UTC()
	a := todo.Agents[0]
	args := map[string]any{
		"kind": "progress", "text": "Waiting for publication", "delivery_pr": "https://github.com/example/project/issues/42",
		"phase": "waiting", "reported_at": now, "report_id": "00000000-0000-4000-8000-000000000001",
		"wait_state": map[string]any{"waiting_on": "external", "wait_target": map[string]string{"ref": "Publisher"}, "reason": "Publisher is processing"},
	}
	for i := range 3 {
		if i == 2 {
			args["report_id"] = "00000000-0000-4000-8000-000000000002"
			args["reported_at"] = now.Add(time.Second)
		}
		raw, _ := json.Marshal(args)
		if _, err := s.reportToSupervisor(ctx, a.MachineID, a.SessionID, raw, now); err == nil || !strings.Contains(err.Error(), "delivery_pr must be a full pull request URL") {
			t.Fatalf("attempt %d rejection: %v", i, err)
		}
		items, err := s.feedItems(ctx, todo.Supervision.Supervisor, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, item := range items {
			if item.Kind == feedReport && item.Ref == todo.ID && strings.Contains(string(item.Body), "delivery_pr must be a full pull request URL") {
				n++
			}
		}
		if want := 1 + i/2; n != want {
			t.Fatalf("attempt %d: got %d blocked notices, want %d", i, n, want)
		}
	}
}

func TestAlreadyQueuedSupervisionSignalIsNotReservedAgain(t *testing.T) {
	s, _ := newQuietServiceOn(t, newContainerWorkspaceMemStore())
	ctx := t.Context()
	now := time.Now().UTC()
	g := superviseSignal{Todo: "todo", Kind: sigReport, Report: upReportBlocked, Key: "report-key", To: "conv1"}
	entry := prompts.SuperviseEntry{ID: g.Todo, Kind: g.Kind, Report: g.Report}
	_, kept, _, err := s.reserveSupervision(ctx, []prompts.SuperviseEntry{entry}, []superviseSignal{g}, now)
	if err != nil || len(kept) != 1 {
		t.Fatalf("initial reservation: %v, %v", kept, err)
	}
	if n, err := s.queueRelayDurable(g.To, digestRelayMsg(kept, now)); err != nil || n != 1 {
		t.Fatalf("queue admission: %d, %v", n, err)
	}
	s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[g.id()] = g })
	g.At = now.Add(time.Minute)
	_, kept, _, err = s.reserveSupervision(ctx, []prompts.SuperviseEntry{entry}, []superviseSignal{g}, g.At)
	if err != nil || len(kept) != 0 {
		t.Fatalf("already queued key reserved again: %v, %v", kept, err)
	}
	g.Key = "new-report-key"
	entry.Last = "Different report"
	_, kept, _, err = s.reserveSupervision(ctx, []prompts.SuperviseEntry{entry}, []superviseSignal{g}, g.At)
	if err != nil || len(kept) != 1 {
		t.Fatalf("new key with a different report was dropped: %v, %v", kept, err)
	}
}

func TestRuntimeRejectionKeepsActualErrorAfterPRBinding(t *testing.T) {
	for _, reason := range []string{"permission", "CI"} {
		t.Run(reason, func(t *testing.T) {
			s, f := newQuietServiceOn(t, repositorystore.New(todoTestDB(t)))
			todo := artifactTask(t, s, f)
			s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
			a := todo.Agents[0]
			nodeError := "permission denied by repository provider"
			if reason == "CI" {
				nodeError = "CI status service unavailable"
			}
			f.answerNode("git.pr", func(string, json.RawMessage) (any, error) { return nil, errors.New(nodeError) })
			args := map[string]any{"kind": "progress", "text": "Waiting for checks", "delivery_pr": artifactPR}
			want := nodeError
			raw, _ := json.Marshal(args)
			if _, err := s.reportToSupervisor(t.Context(), a.MachineID, a.SessionID, raw, time.Now()); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("actual rejection: %v", err)
			}
			pending := storedSupervisePending(t, s)
			var report superviseSignal
			for _, g := range pending {
				if g.Kind == sigReport {
					report = g
				}
			}
			if !strings.Contains(report.Detail, want) || strings.Contains(report.Detail, "todo_repository_links_add") || report.DeliveryAssociationPR != "" {
				t.Fatalf("misclassified rejection: %+v", report)
			}
			s.todos.mu.Lock()
			s.todos.todos[todo.ID].PRURL = artifactPR
			s.todos.mu.Unlock()
			s.superviseTimes = superviseTimings{gather: time.Nanosecond, every: time.Nanosecond, urgent: time.Nanosecond}
			s.sendDigest(t.Context())
			if notice := strings.Join(f.noticesTo("conv1"), "\n"); !strings.Contains(notice, want) {
				t.Fatalf("binding swallowed %s error: %s", reason, notice)
			}
		})
	}
}

func TestRuntimeAssociationRecheckedBeforeDelivery(t *testing.T) {
	for _, binding := range []string{"same", "different", "none"} {
		t.Run(binding, func(t *testing.T) {
			s, f := newQuietServiceOn(t, repositorystore.New(todoTestDB(t)))
			todo := artifactTask(t, s, f)
			s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
			a := todo.Agents[0]
			f.answerNode("git.pr", func(string, json.RawMessage) (any, error) { return map[string]any{}, nil })
			raw, _ := json.Marshal(map[string]any{"kind": "progress", "text": "Ready for review", "delivery_pr": artifactPR})
			if _, err := s.reportToSupervisor(t.Context(), a.MachineID, a.SessionID, raw, time.Now()); !errors.Is(err, errRuntimeDeliveryAssociation) || !strings.Contains(err.Error(), "todo_repository_links_add") || !strings.Contains(err.Error(), "acceptance or research") {
				t.Fatalf("expected association rejection with Agent repair hint: %v", err)
			}
			var report superviseSignal
			for _, g := range storedSupervisePending(t, s) {
				if g.Kind == sigReport {
					report = g
				}
			}
			if report.DeliveryAssociationPR != artifactPR || !strings.Contains(report.Detail, "todo_repository_links_add") {
				t.Fatalf("no durable exact-PR condition: %+v", report)
			}
			s.todos.mu.Lock()
			if binding == "same" {
				s.todos.todos[todo.ID].PRURL = artifactPR
			}
			if binding == "different" {
				s.todos.todos[todo.ID].PRURL = "https://github.com/example/app/pull/999"
			}
			s.todos.mu.Unlock()
			decoded, ok := decodeDigestSignals(encodeDigestSignals([]superviseSignal{report}))
			if !ok || len(decoded) != 1 || decoded[0].DeliveryAssociationPR != artifactPR {
				t.Fatal("queue lost exact association condition")
			}
			report = decoded[0]
			if binding == "same" {
				_, stale, keep := s.recheckQueuedDigestAt(t.Context(), "conv1", relayMsg{Tool: superviseTool, Text: report.Detail, Signals: encodeDigestSignals([]superviseSignal{report})}, false, nil)
				if !stale || keep {
					t.Fatalf("resolved queued report: stale=%v keep=%v", stale, keep)
				}
			}
			// Queue retry and fresh digest rendering must agree, including after a previous send attempt.
			for _, tried := range []bool{false, true} {
				if _, ok, _ := s.digestEntryRecheck(t.Context(), report, "", tried); ok != (binding != "same") {
					t.Fatalf("binding=%s tried=%v rendered=%v", binding, tried, ok)
				}
			}
			s.superviseTimes = superviseTimings{gather: time.Nanosecond, every: time.Nanosecond, urgent: time.Nanosecond}
			s.sendDigest(t.Context())
			notice := strings.Join(f.noticesTo("conv1"), "\n")
			if strings.Contains(notice, "todo_repository_links_add") != (binding != "same") {
				t.Fatalf("final delivery binding=%s: %s", binding, notice)
			}
		})
	}
}

func TestMissingDeliverySourceAcknowledgmentAcrossRestart(t *testing.T) {
	for _, acknowledged := range []bool{false, true} {
		t.Run(map[bool]string{false: "unconfirmed retries", true: "confirmed stops"}[acknowledged], func(t *testing.T) {
			st := &memStore{}
			s, _ := newQuietServiceOn(t, st)
			ctx, now := context.Background(), time.Now()
			e := prompts.SuperviseEntry{ID: "todo_legacy", Kind: sigReport, Last: "No delivery PR"}
			g := superviseSignal{Todo: e.ID, Kind: sigReport, Report: upReportBlocked, Key: "missing-delivery-pr:review", At: now}
			stopSupervisionTimers(s)
			s.signal(g)
			out, _, _, err := s.reserveSupervision(ctx, []prompts.SuperviseEntry{e}, []superviseSignal{g}, now)
			if err != nil || len(out) != 1 {
				t.Fatalf("reserve: %v %v", out, err)
			}
			if acknowledged {
				s.ackSupervisePending([]superviseSignal{g})
				s.supervise.dedupMu.Lock()
				key, _ := digestFingerprint(e, g)
				s.ackSupervisionDedupLocked(ctx, []superviseSignal{g}, map[[2]string]string{{g.id(), g.Key}: key})
				s.supervise.dedupMu.Unlock()
				var history map[string]superviseFingerprint
				if _, err := st.Setting(ctx, superviseDedupKey, &history); err != nil || history[key].Key != "" {
					t.Fatalf("ACK did not clear legacy reservation: %+v %v", history, err)
				}
			}
			if acknowledged {
				other := superviseSignal{Todo: e.ID, Kind: sigReport, Report: upReportBlocked, Key: "ci-error", At: now, Detail: "CI still failing"}
				s.signal(other)
				otherEntry := prompts.SuperviseEntry{ID: e.ID, Kind: sigReport, Last: other.Detail}
				if out, _, _, err := s.reserveSupervision(ctx, []prompts.SuperviseEntry{otherEntry}, []superviseSignal{other}, now.Add(time.Minute)); err != nil || len(out) != 1 {
					t.Fatalf("unrelated error: %v %v", out, err)
				}
				s.ackSupervisePending([]superviseSignal{other})
				e.Last = "An unrelated later Agent update"
			}
			simulateSupervisionRestart(t, s)
			// Another watch recreates the same source; without ACK it remains a real retry.
			s.signal(g)
			out, _, _, err = s.reserveSupervision(ctx, []prompts.SuperviseEntry{e}, []superviseSignal{g}, now.Add(time.Hour))
			want := 1
			if acknowledged {
				want = 0
			}
			if err != nil || len(out) != want {
				t.Fatalf("after restart: got %d want %d err %v", len(out), want, err)
			}
		})
	}
}

func TestDeliveryAssociationResolutionUsesExactDeliveryRole(t *testing.T) {
	for _, role := range []string{repository.LinkRoleDelivery, repository.LinkRoleReference} {
		t.Run(role, func(t *testing.T) {
			st := newContainerWorkspaceMemStore()
			s, _ := newQuietServiceOn(t, st)
			_, link, err := repository.ParseTaskLink(artifactPR)
			if err != nil {
				t.Fatal(err)
			}
			link.Role = role
			st.memRepoStore.mu.Lock()
			st.memRepoStore.sets["todo_example"] = repository.TaskSet{TodoID: "todo_example", Repositories: []repository.TaskRepository{{RepoID: "repo_example", Links: []repository.TaskLink{link}}}}
			st.memRepoStore.mu.Unlock()
			task := Todo{ID: "todo_example"}
			if resolved := s.deliveryAssociationResolved(t.Context(), task, artifactPR); resolved != (role == repository.LinkRoleDelivery) {
				t.Fatalf("role=%s resolved=%v", role, resolved)
			}
			if s.deliveryAssociationResolved(t.Context(), task, "https://github.com/example/project/pull/8") {
				t.Fatal("another PR resolved the rejection")
			}
		})
	}
}

func TestReportingAssociationNoticeRecheckedBeforeDrain(t *testing.T) {
	for _, attempt := range []string{"unsent", "tried", "doubted", "tried and doubted"} {
		for _, bound := range []bool{false, true} {
			t.Run(attempt+"/"+map[bool]string{false: "unresolved delivers", true: "resolved withdraws"}[bound], func(t *testing.T) {
				s, f := reportingWithTask(t)
				agentTasksOn(t, s)
				task := onlyTodo(s)
				task.Supervision = &Supervision{Supervisor: task.Origin}
				g := superviseSignal{Todo: task.ID, Kind: sigReport, Report: upReportBlocked, Key: "association-rejected", At: time.Now(), DeliveryAssociationPR: artifactPR, Detail: "Association repair required"}
				if !s.deliverReportingReport(t.Context(), task, g) {
					t.Fatal("reporting route not used")
				}
				s.relays.mu.Lock()
				queue := append([]relayMsg(nil), s.relays.st.Queue[task.Origin]...)
				s.relays.mu.Unlock()
				if len(queue) != 1 || queue[0].Signals == "" {
					t.Fatal("reporting queue lost association condition")
				}
				// A restored queue entry retains its uncertain attempt identity. Once transcript reconciliation is
				// exhausted, an unresolved condition must still retry under that identity; a resolved one must leave.
				s.relays.mu.Lock()
				msg := s.relays.st.Queue[task.Origin][0]
				msg.OnceID = relayMsgID(task.Origin, msg)
				if attempt == "tried" || attempt == "tried and doubted" {
					msg.TriedAt = time.Now().Add(-time.Minute)
				}
				if attempt == "doubted" || attempt == "tried and doubted" {
					msg.DoubtedAt = time.Now().Add(-time.Minute)
				}
				msg.Looks = relayLookLimit
				s.relays.st.Queue[task.Origin][0] = msg
				s.relays.mu.Unlock()
				if bound {
					s.todos.mu.Lock()
					s.todos.todos[task.ID].PRURL = artifactPR
					s.todos.mu.Unlock()
				}
				idle := proto.Session{SessionID: task.Origin, MachineID: "server", Assistant: true, Status: proto.StatusIdle}
				f.setSessions("server", idle)
				drainRelayTest(t, s, idle)
				stopRelayTimer(s, task.Origin)
				notices := strings.Join(f.noticesTo(task.Origin), "\n")
				if strings.Contains(notices, g.Detail) == bound {
					t.Fatalf("bound=%v notices=%s", bound, notices)
				}
				if n := s.queuedFor(task.Origin); n != 0 {
					t.Fatalf("association notice left queued: %d", n)
				}
			})
		}

	}
}

func TestResolvedDeliveryConditionsDoNotConsumeOtherReports(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "association first", true: "other errors first"}[reverse], func(t *testing.T) {
			s, f, task := newSupervisedService(t)
			s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
			now := time.Now()
			association := superviseSignal{Todo: task.ID, Kind: sigReport, Report: upReportBlocked, Key: "rejected-association", At: now, DeliveryAssociationPR: artifactPR, Detail: "Obsolete association repair"}
			missing := superviseSignal{Todo: task.ID, Kind: sigReport, Report: upReportBlocked, Key: "missing-delivery-pr:review", At: now.Add(time.Millisecond), Detail: "Obsolete missing PR"}
			other := superviseSignal{Todo: task.ID, Kind: sigReport, Report: upReportBlocked, Key: "other-errors", At: now.Add(2 * time.Millisecond), Detail: "CI failed; permission denied; explicit recheck time required"}
			signals := []superviseSignal{association, missing, other}
			if reverse {
				signals = []superviseSignal{other, missing, association}
			}
			for _, g := range signals {
				s.signal(g)
			}
			s.supervise.mu.Lock()
			pending := 0
			for _, g := range s.supervise.pending {
				if g.Todo == task.ID && g.Kind == sigReport {
					pending++
				}
			}
			s.supervise.mu.Unlock()
			if pending != 3 {
				t.Fatalf("conditional and unrelated facts joined into %d slots", pending)
			}
			s.todos.mu.Lock()
			s.todos.todos[task.ID].PRURL = artifactPR
			s.todos.mu.Unlock()
			s.superviseTimes = superviseTimings{gather: time.Nanosecond, every: time.Nanosecond, urgent: time.Nanosecond}
			s.sendDigest(t.Context())
			notice := strings.Join(f.noticesTo("conv1"), "\n")
			if !strings.Contains(notice, other.Detail) || strings.Contains(notice, "Obsolete") {
				t.Fatalf("mixed report withdrawal: %s", notice)
			}
		})
	}
}

func TestLegacyMissingDeliveryPendingRestoresSourceSlot(t *testing.T) {
	st := &memStore{}
	s, _ := newQuietServiceOn(t, st)
	g := superviseSignal{Todo: "todo_legacy", Kind: sigReport, Report: upReportBlocked, Key: "missing-delivery-pr:review", At: time.Now(), Detail: "No delivery PR"}
	oldID := g.Todo + "|" + g.Kind + ":" + g.Report
	if oldID == g.id() {
		t.Fatal("source still shares the generic report slot")
	}
	if err := st.PutSetting(t.Context(), relayKey, relayState{SupervisePending: map[string]superviseSignal{oldID: g}}); err != nil {
		t.Fatal(err)
	}
	s.relays.mu.Lock()
	s.relays.loaded = false
	s.relays.mu.Unlock()
	s.supervise.mu.Lock()
	s.supervise.pendingLoaded = false
	s.supervise.pending = nil
	s.supervise.mu.Unlock()
	s.restoreSupervisePending(t.Context())
	s.supervise.mu.Lock()
	restored := s.supervise.pending[g.id()]
	_, legacy := s.supervise.pending[oldID]
	s.supervise.mu.Unlock()
	if restored.Key != g.Key || legacy {
		t.Fatalf("legacy source not restored: %+v legacy=%v", restored, legacy)
	}
	s.ackSupervisePending([]superviseSignal{g})
	if pending := storedSupervisePending(t, s); len(pending) != 0 {
		t.Fatalf("legacy outbox not acknowledged: %+v", pending)
	}
}

func TestMissingDeliverySourceHonorsLegacyAcknowledgment(t *testing.T) {
	for _, acknowledged := range []bool{false, true} {
		t.Run(map[bool]string{false: "reserved retries", true: "acknowledged suppresses"}[acknowledged], func(t *testing.T) {
			st := &memStore{}
			s, _ := newQuietServiceOn(t, st)
			stopSupervisionTimers(s)
			now := time.Now()
			e := prompts.SuperviseEntry{ID: "todo_legacy", Kind: sigReport, Last: "No delivery PR"}
			g := superviseSignal{Todo: e.ID, Kind: sigReport, Report: upReportBlocked, Key: "missing-delivery-pr:review", At: now}
			legacy := g
			legacy.Key = ""
			key, hash := digestFingerprint(e, legacy)
			seen := superviseFingerprint{Hash: hash, At: now, Todo: g.Todo, Key: g.Key}
			if acknowledged {
				seen.Key = ""
			}
			if err := st.PutSetting(t.Context(), superviseDedupKey, map[string]superviseFingerprint{key: seen}); err != nil {
				t.Fatal(err)
			}
			s.signal(g)
			out, _, _, err := s.reserveSupervision(t.Context(), []prompts.SuperviseEntry{e}, []superviseSignal{g}, now.Add(time.Hour))
			want := 1
			if acknowledged {
				want = 0
			}
			if err != nil || len(out) != want {
				t.Fatalf("legacy ACK=%v: got %d want %d err %v", acknowledged, len(out), want, err)
			}
		})
	}
}

// TestDeliveryPRRepairRootWiringMem is the Postgres-independent root wiring test for m5 and S1. It
// drives the real reportToSupervisor on the in-memory repository store with a fresh service per case so
// queued signals cannot merge across reports.
func TestReportToSupervisorDeliveryPRRepairMem(t *testing.T) {
	setup := func(t *testing.T, seedReference bool) (*Service, *fakeHub, Todo, TodoAgent) {
		t.Helper()
		mem := newMemRepoStore()
		s, f := newQuietServiceOn(t, mem)
		todo := artifactTask(t, s, f)
		s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
		a := todo.Agents[0]
		f.answerNode("git.pr", func(string, json.RawMessage) (any, error) { return map[string]any{}, nil })
		if seedReference {
			mem.sets[todo.ID] = repository.TaskSet{SchemaVersion: 1, TodoID: todo.ID, Revision: 1,
				Repositories: []repository.TaskRepository{{RepoID: "repo-mem-1", Links: []repository.TaskLink{{
					Kind: "pull_request", CanonicalURL: artifactPR, Role: repository.LinkRoleReference,
				}}}}}
		}
		return s, f, todo, a
	}
	raw, _ := json.Marshal(map[string]any{"kind": "progress", "text": "Ready for review", "delivery_pr": artifactPR})

	t.Run("unbound carries decodable command to agent and detail", func(t *testing.T) {
		s, _, todo, a := setup(t, false)
		_, err := s.reportToSupervisor(t.Context(), a.MachineID, a.SessionID, raw, time.Now())
		if !errors.Is(err, errRuntimeDeliveryAssociation) {
			t.Fatalf("want association error: %v", err)
		}
		msg := err.Error()
		i := strings.Index(msg, "todo_repository_links_add ")
		if i < 0 {
			t.Fatalf("Agent error lacks repair command: %v", err)
		}
		var args json.RawMessage
		if decErr := json.NewDecoder(strings.NewReader(msg[i+len("todo_repository_links_add "):])).Decode(&args); decErr != nil {
			t.Fatalf("repair JSON not parseable: %v", decErr)
		}
		var in struct {
			ID   string   `json:"id"`
			Role string   `json:"role"`
			URLs []string `json:"urls"`
		}
		if decErr := decodeTaskRepositoryInput(args, &in); decErr != nil || in.ID != todo.ID || in.Role != "delivery" || len(in.URLs) != 1 || in.URLs[0] != artifactPR {
			t.Fatalf("repair JSON rejected or wrong target: %+v %v", in, decErr)
		}
		var detail string
		for _, g := range storedSupervisePending(t, s) {
			if g.Kind == sigReport {
				detail += g.Detail + "\n"
			}
		}
		if !strings.Contains(detail, "todo_repository_links_add") {
			t.Fatalf("unbound supervisor detail should carry the repair command: %q", detail)
		}
	})

	t.Run("reference omits command from agent and detail", func(t *testing.T) {
		s, _, _, a := setup(t, true)
		_, err := s.reportToSupervisor(t.Context(), a.MachineID, a.SessionID, raw, time.Now())
		if !errors.Is(err, errRuntimeDeliveryAssociation) {
			t.Fatalf("want reference association error: %v", err)
		}
		if strings.Contains(err.Error(), "todo_repository_links_add") || !strings.Contains(err.Error(), "acceptance or research") {
			t.Fatalf("reference Agent error must omit the add command but keep role guidance: %v", err)
		}
		var detail string
		for _, g := range storedSupervisePending(t, s) {
			if g.Kind == sigReport {
				detail += g.Detail + "\n"
			}
		}
		if !strings.Contains(detail, "recorded as a reference") {
			t.Fatalf("reference detail should record the reference role: %q", detail)
		}
		if strings.Contains(detail, "todo_repository_links_add") {
			t.Fatalf("reference supervisor detail must not append a delivery add command: %q", detail)
		}
	})
}

func TestRound4SharedAlertSurvivesExpansion(t *testing.T) {
	for _, action := range []string{"read", "answer"} {
		for _, state := range []string{"unsettled", "settled"} {
			t.Run(action+"/"+state, func(t *testing.T) {
				s, _ := newQuietService(t)
				s.stopSuperviseTimers()
				const to, machine = "conv1", "box"
				at := time.Now().Add(-time.Minute)
				a, b, c := agentSendWakeSession("a", "First"), agentSendWakeSession("b", "Failed sibling"), agentSendWakeSession("c", "New sibling")
				s.trackAgentSendReplyWait(t.Context(), to, machine, a, at)
				s.trackAgentSendReplyWait(t.Context(), to, machine, b, at)
				a.Status, a.State, a.Rev = proto.StatusBlocked, proto.StateNeedsYou, a.Rev+1
				b.Status, b.Rev = proto.StatusInterrupted, b.Rev+1
				s.reconcileAgentSendReplyWaits(machine, []proto.Session{a, b}, at.Add(time.Second))
				old := expectAgentSendWake(t, s, to, "", "First", "Failed sibling")
				s.trackAgentSendReplyWait(t.Context(), to, machine, c, at.Add(2*time.Second))
				if state == "settled" {
					s.noteAgentSendReplyObserved(machine, c, at.Add(3*time.Second))
				}
				if action == "read" {
					s.noteAgentSendReplyRead(to, machine, a, nil, at.Add(4*time.Second))
				} else {
					s.noteAgentSendInteractionAnswered(to, machine, a.SessionID, a, at.Add(4*time.Second))
				}
				count := 0
				for _, g := range pendingAgentSendWakes(s) {
					if g.Key == old.Key || strings.Contains(g.Detail, "First") {
						t.Fatalf("handled target remains in an active alert: %+v", g)
					}
					if strings.Contains(g.Detail, "Failed sibling (box/b): interrupted") {
						count++
					}
				}
				if count != 1 {
					t.Fatalf("shared alert must preserve exactly one interrupted sibling, got %d", count)
				}
			})
		}
	}
}

func TestRound4ReplyProofLossSurvivesTTL(t *testing.T) {
	for _, name := range []string{"history_timeout", "outside_recent_turns", "exact_proof", "unchanged_idle"} {
		t.Run(name, func(t *testing.T) {
			s, f := newQuietService(t)
			s.stopSuperviseTimers()
			const to, machine, input = "conv1", "box", "sent-input"
			at := time.Now().Add(-agentSendWaitTTL)
			item, err := s.createTodo(t.Context(), "Worker task", "", to, "")
			mustDo(t, err)
			mustDo(t, s.superviseTodo(t.Context(), item.ID, to, nil, 0))
			worker := agentSendWakeSession("worker", "Worker")
			worker.Status, worker.State, worker.UpdatedAt = proto.StatusIdle, proto.StateIdle, at.Add(-time.Second)
			mustDo(t, s.linkTodoAgent(t.Context(), item.ID, machine, worker.SessionID, worker.Title, worker.Cwd, ""))
			s.trackAgentSendReplyWait(t.Context(), to, machine, worker, at, input)
			if name != "unchanged_idle" {
				worker.Status, worker.State, worker.UpdatedAt = proto.StatusDone, proto.StateUnread, at.Add(time.Minute)
				worker.Rev++
			}
			switch name {
			case "history_timeout":
				f.beforeNodeCall(DeviceSessionItems, func(_ context.Context, p DeviceCall) error {
					if p.Device == machine {
						return context.DeadlineExceeded
					}
					return nil
				})
			case "outside_recent_turns":
				var recent []proto.Item
				for i, id := range []string{"later-1", "later-2", "later-3"} {
					recent = append(recent, completedAgentSendFixture(id, at.Add(time.Duration(i+2)*time.Minute))...)
				}
				f.setItems(recent...)
			case "exact_proof":
				f.setItems(completedAgentSendFixture(input, at)...)
			}
			s.reconcileAgentSendReplyWaits(machine, []proto.Session{worker}, at.Add(5*time.Minute))
			if name == "exact_proof" {
				expectAgentSendWake(t, s, to, item.ID, ": replied")
				return
			}
			if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
				t.Fatalf("unproven completion was attributed to the input before expiry: %+v", wakes)
			}
			s.pruneExpiredAgentSendWaits(at.Add(agentSendWaitTTL))
			if name == "unchanged_idle" {
				if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
					t.Fatalf("idle row from before the send created a wake: %+v", wakes)
				}
				return
			}
			g := expectAgentSendWake(t, s, to, item.ID, "Worker (box/worker): reply unverified")
			if !g.AgentSendIncomplete {
				t.Fatal("unverified completion presented as a confirmed normal reply")
			}
			s.sendDigest(t.Context())
			if sends := sendsToConversation(f, to); len(sends) != 1 || !strings.Contains(sends[0], "reply unverified") {
				t.Fatalf("the owner never received the unverified reply reminder: %v", sends)
			}
		})
	}
}

func TestRound4BusyUrgentDeliveryDoesNotWaitForDraft(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled *bool
	}{{"legacy", nil}, {"digest", ptr(true)}} {
		for _, urgentKind := range []string{sigFailed, sigReport, "managed_failed"} {
			t.Run(mode.name+"/"+urgentKind, func(t *testing.T) {
				var store Store = &failingSettingStore{}
				managed := urgentKind == "managed_failed"
				if managed {
					store = todoTestDB(t)
				}
				s, f := newQuietServiceOn(t, store)
				s.stopSuperviseTimers()
				ctx := t.Context()
				const to = "conv1"
				batch := 120
				setSettings(t, s, func(v *Settings) {
					v.Main, v.MachineID = to, "server"
					v.SupervisionBatchMinutes, v.SupervisionDigestEnabled = &batch, mode.enabled
				})
				recipient := proto.Session{SessionID: to, MachineID: "server", Assistant: true, Status: proto.StatusWorking, State: proto.StateWorking}
				f.setSessions("server", recipient)
				mk := func(title string) Todo {
					t.Helper()
					item, err := s.createTodo(ctx, title, "", to, "")
					mustDo(t, err)
					mustDo(t, s.superviseTodo(ctx, item.ID, to, nil, 0))
					return todoNow(s, item.ID)
				}
				urgent, draft := mk("Urgent task"), mk("Draft task")
				now := time.Now()
				const pr = "https://github.com/example/project/pull/4"
				draft.PRURL = pr
				draft.PRStatus = &TodoPRStatus{URL: pr, State: "open", Draft: true, Own: true, HeadOID: "head", CheckedAt: now}
				putTodo(s, draft)
				s.reports.mu.Lock()
				s.reports.stages[draft.ID] = todoStage{PR: pr}
				s.reports.mu.Unlock()
				g := superviseSignal{Todo: draft.ID, Kind: sigDraftPR, To: to, PRURL: pr, Key: pr + "@head", At: now}
				if _, ok, retry := s.digestEntryChecked(ctx, g, ""); !ok || retry {
					t.Fatalf("draft fixture does not render: ok=%v retry=%v", ok, retry)
				}
				s.signal(g)
				u := superviseSignal{Todo: urgent.ID, Kind: urgentKind, To: to, Key: "urgent", Detail: "Urgent payload", At: now}
				if urgentKind == sigReport {
					u.P0, u.Report = true, upReportDone
				}
				if managed {
					u.Kind = sigFailed
					mustDo(t, s.enqueueTodoWake(ctx, u))
				} else {
					s.signal(u)
				}
				s.sendDigest(ctx)
				q := queuedRelays(s, to)
				if len(q) != 1 || !strings.Contains(q[0].Text, "Urgent task") || strings.Contains(q[0].Text, "Draft task") {
					t.Fatalf("busy recipient must get a durable queue slot for the urgent signal alone: %+v", q)
				}
				if managed && q[0].TodoDeliveryID == "" {
					t.Fatal("managed delivery lost its outbox receipt")
				}
				s.supervise.mu.Lock()
				pending := s.supervise.pending[g.id()]
				s.supervise.mu.Unlock()
				if pending.Key != g.Key || len(sendsToConversation(f, to)) != 0 {
					t.Fatalf("draft was not held for a fresh read, or the busy recipient was sent to")
				}
				recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
				f.setSessions("server", recipient)
				s.drainRelays("server", []proto.Session{recipient})
				waitFor(t, "the urgent relay to be confirmed and retired", func() bool { return s.queuedFor(to) == 0 })
				s.releaseHolds([]proto.Session{recipient})
				s.sendDigest(ctx)
				waitFor(t, "both idle deliveries", func() bool { return len(sendsToConversation(f, to)) >= 2 })
				var urgentSends, draftSends int
				for _, sent := range sendsToConversation(f, to) {
					if strings.Contains(sent, "Urgent task") {
						urgentSends++
					}
					if strings.Contains(sent, "Draft task") {
						draftSends++
					}
				}
				if urgentSends != 1 || draftSends != 1 {
					t.Fatalf("on idle, want one urgent delivery then the revalidated draft, got %v", sendsToConversation(f, to))
				}
			})
		}
	}
}

func TestRound5BusyConflictKeepsRoutinePending(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled *bool
	}{{"legacy", nil}, {"digest", ptr(true)}} {
		for _, state := range []string{"live", "healed", "elapsed_draft"} {
			t.Run(mode.name+"/"+state, func(t *testing.T) {
				s, f, recipient, mk := round5DigestFixture(t, mode.enabled)
				ctx := t.Context()
				now := time.Now()
				kind, title := sigPRConflict, "Conflicting change"
				if state == "elapsed_draft" {
					kind, title = sigDraftPR, "Draft recheck"
				}
				item, signal := round5PRSignal(t, s, mk(title), kind, now)
				if state == "elapsed_draft" {
					signal.digestUrgency = supervisionUrgencyRoutine
					s.signal(signal)
				}
				routine := superviseSignal{Todo: mk("Ordinary task").ID, Kind: sigReport, Report: upReportDone, Key: "routine", Detail: "Ordinary completion", At: now}
				s.signal(routine)
				s.sendDigest(ctx) // establish the routine window before the conflict arrives
				held := round5Pending(s, routine)
				if held.batchTo != recipient.SessionID || held.batchUntil.Before(now.Add(14*time.Minute)) {
					t.Fatalf("routine did not enter the intended batch window: %+v", held)
				}
				if state == "elapsed_draft" {
					s.supervise.mu.Lock()
					past := now.Add(-time.Second)
					for _, id := range []string{signal.id(), routine.id()} {
						g := s.supervise.pending[id]
						g.batchUntil = past
						s.supervise.pending[id] = g
					}
					s.supervise.batch[recipient.SessionID] = past
					s.supervise.mu.Unlock()
				} else {
					s.signal(signal)
				}
				s.sendDigest(ctx)
				if q := queuedRelays(s, recipient.SessionID); len(q) != 0 {
					t.Fatalf("a routine entry escaped a busy live-check digest: %+v", q)
				}
				if g := round5Pending(s, routine); g.Key != routine.Key || g.batchReleased {
					t.Fatalf("routine did not wait without inheriting retry priority: %+v", g)
				}
				if state == "healed" {
					status := *item.PRStatus
					status.Conflicts = false
					item.PRStatus = &status
					putTodo(s, item) // a new platform reading; let the digest revalidate the old signal
				}
				recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
				f.setSessions(recipient.MachineID, recipient)
				s.releaseHolds([]proto.Session{recipient})
				s.sendDigest(ctx)
				got := sendsToConversation(f, recipient.SessionID)
				if state == "healed" {
					if g := round5Pending(s, routine); len(got) != 0 || s.queuedFor(recipient.SessionID) != 0 || !g.batchUntil.Equal(held.batchUntil) || g.batchReleased {
						t.Fatalf("a healed conflict let the routine bypass its original window: sends=%v pending=%+v", got, g)
					}
				} else if len(got) != 1 || !strings.Contains(got[0], title) || !strings.Contains(got[0], "Ordinary completion") {
					t.Fatalf("on idle, want one revalidated digest with both entries, got %v", got)
				}
			})
		}
	}
}

func TestRound5DraftRetryPreservesRoutineDeadlines(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled *bool
		cooling bool
	}{{"legacy/batch", nil, false}, {"digest/batch", ptr(true), false}, {"digest/cooldown", ptr(true), true}} {
		t.Run(mode.name, func(t *testing.T) {
			s, f, recipient, mk := round5DigestFixture(t, mode.enabled)
			ctx := t.Context()
			now := time.Now()
			_, draft := round5PRSignal(t, s, mk("Draft to recheck"), sigDraftPR, now)
			failure := superviseSignal{Todo: mk("Urgent failure").ID, Kind: sigFailed, Key: "failure", At: now}
			s.signal(draft)
			s.signal(failure)
			s.sendDigest(ctx)
			to := recipient.SessionID
			if q := queuedRelays(s, to); len(q) != 1 || !strings.Contains(q[0].Text, "Urgent failure") {
				t.Fatalf("urgent sibling must get the queue slot: %+v", q)
			}
			if g := round5Pending(s, draft); !g.batchReleased || !g.hold.Pending(time.Now()) {
				t.Fatalf("the draft must await retry without entering a fresh batch: %+v", g)
			}
			routine := superviseSignal{Todo: mk("Later routine task").ID, Kind: sigReport, Report: upReportDone, Key: "later", Detail: "Later routine completion", At: time.Now()}
			s.signal(routine)
			s.sendDigest(ctx)
			if mode.cooling {
				// Observe an elapsed merge window but a more recent delivery for this to-do.
				s.supervise.mu.Lock()
				b := &s.supervise
				g := b.pending[routine.id()]
				g.batchUntil = now.Add(-time.Second)
				b.pending[routine.id()] = g
				b.todoTold[supervisionTodoToldKey(to, routine.Todo)] = now
				b.mu.Unlock()
				s.sendDigest(ctx)
			}
			before := round5Pending(s, routine)
			if before.batchTo != to || before.batchUntil.Before(now.Add(time.Minute)) || before.batchCooling != mode.cooling {
				t.Fatalf("routine did not enter the intended hold: %+v", before)
			}
			// Advance only the draft's busy retry clock; keep the recipient busy and the routine window intact.
			s.supervise.mu.Lock()
			g := s.supervise.pending[draft.id()]
			g.hold = g.hold.Defer(now.Add(-3*time.Minute), time.Time{}, to)
			s.supervise.pending[draft.id()] = g
			s.supervise.mu.Unlock()
			s.sendDigest(ctx)
			if g := round5Pending(s, draft); !g.hold.Pending(time.Now()) {
				t.Fatal("the due draft was not rechecked during its busy retry")
			}
			if after := round5Pending(s, routine); after.Key != before.Key || after.batchTo != before.batchTo ||
				!after.batchUntil.Equal(before.batchUntil) || after.batchCooling != before.batchCooling {
				t.Fatalf("draft retry disturbed the routine hold: before=%+v after=%+v", before, after)
			}
			if q := queuedRelays(s, to); len(q) != 1 || strings.Contains(q[0].Text, "Later routine task") {
				t.Fatalf("draft retry admitted a routine ahead of its deadline: %+v", q)
			}
			recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
			f.setSessions(recipient.MachineID, recipient)
			s.drainRelays(recipient.MachineID, []proto.Session{recipient})
			waitFor(t, "the urgent relay to retire", func() bool { return s.queuedFor(to) == 0 })
			s.releaseHolds([]proto.Session{recipient})
			s.sendDigest(ctx)
			if got := sendsToConversation(f, to); len(got) != 2 || !strings.Contains(got[1], "Draft to recheck") || strings.Contains(got[1], "Later routine task") {
				t.Fatalf("on idle, want the rechecked draft without the held routine, got %v", got)
			}
		})
	}
}

func round5DigestFixture(t *testing.T, enabled *bool) (*Service, *fakeHub, proto.Session, func(string) Todo) {
	t.Helper()
	return round5DigestFixtureOn(t, &failingSettingStore{}, enabled)
}

func round5DigestFixtureOn(t *testing.T, store Store, enabled *bool) (*Service, *fakeHub, proto.Session, func(string) Todo) {
	t.Helper()
	s, f := newQuietServiceOn(t, store)
	s.stopSuperviseTimers()
	recipient := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking, State: proto.StateWorking}
	setSettings(t, s, func(v *Settings) {
		v.Main, v.MachineID = recipient.SessionID, recipient.MachineID
		v.SupervisionBatchMinutes, v.SupervisionTodoIntervalMinutes = ptr(120), ptr(45)
		v.SupervisionDigestEnabled = enabled
	})
	f.setSessions(recipient.MachineID, recipient)
	mk := func(title string) Todo {
		t.Helper()
		item, err := s.createTodo(t.Context(), title, "", recipient.SessionID, "")
		mustDo(t, err)
		mustDo(t, s.superviseTodo(t.Context(), item.ID, recipient.SessionID, nil, 0))
		return todoNow(s, item.ID)
	}
	return s, f, recipient, mk
}

func round5PRSignal(t *testing.T, s *Service, item Todo, kind string, at time.Time) (Todo, superviseSignal) {
	t.Helper()
	const pr = "https://github.com/example/project/pull/4"
	item.PRURL = pr
	item.PRStatus = &TodoPRStatus{URL: pr, State: "open", Draft: kind == sigDraftPR, Conflicts: kind == sigPRConflict, Own: true, HeadOID: "head", CheckedAt: at}
	putTodo(s, item)
	s.reports.mu.Lock()
	s.reports.stages[item.ID] = todoStage{PR: pr}
	s.reports.mu.Unlock()
	g := superviseSignal{Todo: item.ID, Kind: kind, Key: pr + "@head", PRURL: pr, At: at}
	if _, ok, retry := s.digestEntryChecked(t.Context(), g, ""); !ok || retry {
		t.Fatalf("PR fixture does not render: ok=%v retry=%v", ok, retry)
	}
	return item, g
}

func round5Pending(s *Service, g superviseSignal) superviseSignal {
	s.supervise.mu.Lock()
	defer s.supervise.mu.Unlock()
	return s.supervise.pending[g.id()]
}

func TestRound4ParkDateDelivery(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled *bool
	}{{"legacy", nil}, {"digest", ptr(true)}} {
		for _, waiting := range []string{parkDate, parkExternalEvent} {
			t.Run(mode.name+"/"+waiting, func(t *testing.T) {
				s, f := newQuietService(t)
				s.stopSuperviseTimers()
				const to = "conv1"
				batch := 120
				setSettings(t, s, func(v *Settings) {
					v.Main, v.MachineID = to, "server"
					v.SupervisionBatchMinutes, v.SupervisionDigestEnabled = &batch, mode.enabled
				})
				ctx := t.Context()
				item, err := s.createTodo(ctx, "Reminder under test", "", to, "")
				if err != nil {
					t.Fatal(err)
				}
				if err := s.superviseTodo(ctx, item.ID, to, nil, 0); err != nil {
					t.Fatal(err)
				}
				due := time.Now().UTC().Add(-time.Second)
				if _, _, err := s.updateSupervision(ctx, item.ID, func(v *Supervision) bool {
					v.State = reviewParked
					v.Reviews = []TaskReview{{At: due.Add(-time.Hour), Verdict: reviewParked, WaitingOn: waiting, Until: due, Reason: "Test wait"}}
					return true
				}); err != nil {
					t.Fatal(err)
				}
				live := todoNow(s, item.ID)
				if _, ok := parkedDueSignal(live, due.Add(-time.Nanosecond)); ok {
					t.Fatal("reminder was raised before its due time")
				}
				g, ok := parkedDueSignal(live, due)
				if !ok {
					t.Fatal("no reminder was raised at its due time")
				}
				s.signal(g)
				s.sendDigest(ctx)
				got := sendsToConversation(f, to)
				if waiting == parkDate {
					if len(got) != 1 || !strings.Contains(got[0], "Reminder under test") {
						t.Fatalf("date reminder must be sent without waiting for batching, got %v", got)
					}
				} else if len(got) != 0 {
					t.Fatalf("ordinary recheck bypassed its batch window: %v", got)
				}
			})
		}
	}
}

func TestSuperviseUrgentRelayBypassesMainBackgroundHold(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	setSettings(t, s, func(v *Settings) { v.MainBackgroundHoldsTurn = new(true) })
	at := time.Now()
	for _, g := range []superviseSignal{
		{Kind: sigReview, reviewUrgent: true}, {Kind: sigReview, P0: true},
		{Kind: sigAgentSendReplies, AgentSendIncomplete: true}, {Kind: sigAgentSendReplies},
	} {
		msg := digestRelayMsg([]superviseSignal{g}, at)
		msg.Text = fmt.Sprintf("urgent %s %v %v", g.Kind, g.P0, g.AgentSendIncomplete)
		kept, err := s.tryDirectRelayWithHold(t.Context(), "server", "conv1", &msg)
		if err != nil || kept {
			t.Fatalf("urgent %s was not physically delivered: held=%v err=%v", g.Kind, kept, err)
		}
	}
	before := len(sendsToConversation(f, "conv1"))
	if before != 4 {
		t.Fatalf("urgent relays = %d, want 4", before)
	}
	for _, g := range []superviseSignal{{Kind: sigReview}, {Kind: sigAgentSendReplies, Todo: "task", AgentSendSupervised: true}} {
		msg := digestRelayMsg([]superviseSignal{g}, at)
		msg.Text = "routine " + g.Kind
		kept, err := s.tryDirectRelayWithHold(t.Context(), "server", "conv1", &msg)
		if err != nil || !kept {
			t.Fatalf("routine %s did not stay beside the main turn: held=%v err=%v", g.Kind, kept, err)
		}
	}
	if got := len(sendsToConversation(f, "conv1")); got != before {
		t.Fatalf("routine relays started a turn: %d sends after %d", got, before)
	}
}

func TestAdmissionWaitRejectsPreviousRefusalOnSameBinding(t *testing.T) {
	s, _ := newQuietServiceOn(t, &failingSettingStore{})
	s.stopSuperviseTimers()
	ctx := t.Context()
	at := time.Now()
	td, err := s.createTodo(ctx, "Resource wait", "", "conv1", "")
	mustDo(t, err)
	mustDo(t, s.superviseTodo(ctx, td.ID, "conv1", nil, 0))
	const pid = "admission-stretch"
	memory := &TaskQueue{Key: "assistant-tasks.admission_memory", QueuedAt: at.Add(-time.Minute), Reason: "memory"}
	disk := admissionQueueEntry(at, "disk", admissionline.FreeDiskKey, false, memory)
	if !disk.QueuedAt.After(memory.QueuedAt) || admissionWaitKey(pid, &disk) == admissionWaitKey(pid, memory) {
		t.Fatalf("memory and disk shared the same refusal occurrence: %v / %v", memory, disk)
	}
	plan := &TaskPlan{ID: pid, Conversation: "conv1", State: planStarted, Tasks: []PlanTask{{TodoID: td.ID, Machine: "box", Queue: &disk}}}
	mustDo(t, s.savePlan(ctx, plan))
	td.PlanID = pid
	putTodo(s, td)
	for _, tc := range []struct {
		q    *TaskQueue
		want bool
	}{{memory, false}, {&disk, true}} {
		g := superviseSignal{Kind: sigAdmissionWait, Todo: td.ID, Machine: "box", Key: admissionWaitKey(pid, tc.q)}
		got, err := s.admissionWaitSignalHolds(ctx, td, g)
		if err != nil || got != tc.want {
			t.Fatalf("%s: current=%v, err=%v", tc.q.Key, got, err)
		}
	}
}

func TestAskScreenSameIDReappearsAfterDeliveredOccurrence(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	ctx := t.Context()
	td, err := s.createTodo(ctx, "Screen work", "", "conv1", "")
	mustDo(t, err)
	mustDo(t, s.superviseTodo(ctx, td.ID, "conv1", nil, 0))
	at := time.Now()
	ix := proto.Interaction{ID: "screen-repeat", Kind: proto.IxScreen, Summary: "Continue?", MachineID: "box", SessionID: "worker", ExpiresAt: at.Add(time.Hour)}
	install := func(occurrence time.Time) {
		ix.CreatedAt = occurrence
		s.fleet.mu.Lock()
		s.ixMapLocked()[ix.ID] = &pending{ix: ix, route: &askRoute{todo: td.ID, ladder: []string{"conv1"}, held: occurrence}}
		s.fleet.mu.Unlock()
	}
	install(at.Add(-time.Minute))
	s.signalAsk(td.ID, "conv1", ix, 0)
	s.sendDigest(ctx)
	if got := len(sendsToConversation(f, "conv1")); got != 1 {
		t.Fatalf("first occurrence sends=%d", got)
	}
	s.askTick(at)
	s.sendDigest(ctx)
	if got := len(sendsToConversation(f, "conv1")); got != 1 {
		t.Fatalf("delivered occurrence woke again: %d", got)
	}
	install(at.Add(-20 * time.Second))
	s.signalAsk(td.ID, "conv1", ix, 0)
	s.sendDigest(ctx)
	if got := len(sendsToConversation(f, "conv1")); got != 2 {
		t.Fatalf("same-ID new occurrence was lost: %d sends", got)
	}
}

func TestCardWakeDeferredReceiptContainsOnlyPhysicallyWrittenSignals(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	ctx := t.Context()
	td, err := s.createTodo(ctx, "Screen work", "", "conv1", "")
	mustDo(t, err)
	mustDo(t, s.superviseTodo(ctx, td.ID, "conv1", nil, 0))
	at := time.Now()
	gone := superviseSignal{Todo: td.ID, To: "conv1", Kind: sigAsk, Key: "screen-gone@0", AskCreatedAt: at, Cards: []prompts.SuperviseAsk{{ID: "screen-gone", Text: "Stale card"}}}
	failure := superviseSignal{Todo: td.ID, To: "conv1", Kind: sigFailed, Key: "failed", Detail: "compile failed", At: at}
	msg := digestRelayMsg([]superviseSignal{gone, failure}, at)
	msg.OnceID, msg.Text = "deferred-receipt", "Stale card and compile failed"
	msg.TriedAt = at
	f.mu.Lock()
	f.failAssistant = &rpc.Error{Code: "busy", Message: "recipient is busy"}
	f.mu.Unlock()
	_, err = s.queueRelayDurable("conv1", msg)
	mustDo(t, err)
	w := routedWake{To: "conv1", HasNonAsk: true, Signals: msg.Signals, AskCards: []routedAskCard{{Todo: td.ID, Card: "screen-gone", CreatedAt: at}}}
	ctx = context.WithValue(ctx, routedWakeKey{}, w)
	var actual routedWakeWrite
	ctx = context.WithValue(ctx, routedWakeWriteKey{}, &actual)
	source := msg.source()
	params, err := json.Marshal(map[string]any{"once_id": msg.OnceID, "text": prompts.RelayMessageText(msg.Text, source, msg.OnceID), "message_source": source})
	mustDo(t, err)
	next, raw, err := s.prepareRoutedWakeRaw(ctx, DeviceAssistantSend, params)
	mustDo(t, err)
	mustDo(t, s.rememberRoutedWakeWrite(next, DeviceAssistantSend, raw, false))
	mustDo(t, s.rememberRoutedWakeWrite(next, DeviceAssistantSend, raw, true))
	var sent struct{ Text string }
	mustDo(t, json.Unmarshal(raw, &sent))
	if strings.Count(sent.Text, `kind="message-source"`) != 1 || prompts.RelayMessageID(sent.Text) != msg.OnceID || !strings.Contains(sent.Text, "compile failed") {
		t.Fatalf("wrong physical text: %q", sent.Text)
	}
	got := queuedRelays(s, "conv1")
	if len(got) != 1 || got[0].OnceID != msg.OnceID || strings.Contains(got[0].Text, "Stale card") {
		t.Fatalf("deferred relay receipt did not follow sent payload: %+v", got)
	}
	signals, _ := decodeDigestSignals(got[0].Signals)
	if !slices.EqualFunc(signals, []superviseSignal{failure}, func(a, b superviseSignal) bool { return a.Key == b.Key }) {
		t.Fatalf("deferred receipt includes the withdrawn occurrence: %+v", signals)
	}
	checked, stale, keep, mismatch := s.recheckQueuedDigestDetailed(ctx, "conv1", got[0])
	if stale || keep || mismatch || checked.OnceID != msg.OnceID {
		t.Fatalf("an unconfirmed write must be retryable: stale=%v keep=%v mismatch=%v", stale, keep, mismatch)
	}
	if prompts.RelayMessageID(checked.Text) != "" || checked.Text != actual.text || !strings.Contains(checked.Text, "compile failed") {
		t.Fatalf("persisted receipt or direct callback contains wire-only text: persisted %q, callback %q", checked.Text, actual.text)
	}

	// Drive the first physical attempt through a real non-delivery from the node fixture.
	busy := DeviceCall{Device: "server", Method: DeviceAssistantSend, Params: raw}
	if _, err := s.callDevice(next, busy); err == nil || relayInDoubt(err) {
		t.Fatalf("expected a known non-delivery, got %v", err)
	}
	f.mu.Lock()
	f.failAssistant = nil
	f.mu.Unlock()
	// The direct path admits the narrowed body as untried. Its retry must add only one envelope.
	untried := msg
	untried.clearAttemptState()
	untried.Signals, untried.Text = actual.signals, actual.text
	_, err = s.queueRelayDurable("conv1", untried)
	mustDo(t, err)
	q := queuedRelays(s, "conv1")
	retry := q[len(q)-1]
	_, _, err = s.sendRelayMut(ctx, "server", "conv1", &retry)
	mustDo(t, err)
	texts := sendsToConversation(f, "conv1")
	if len(texts) != 1 || strings.Count(texts[0], `kind="message-source"`) != 1 || prompts.RelayMessageID(texts[0]) != msg.OnceID || !strings.Contains(texts[0], "compile failed") {
		t.Fatalf("retries must send one envelope and the original surviving failure: %q", texts)
	}

}

func TestSuperviseReportUsesNoticeForRuntimeWithoutPolicy(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	ctx := t.Context()
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(120); v.MainBackgroundHoldsTurn = new(true) })
	s.markReporter(ctx, "server", "conv1")
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, SourceKind: proto.SourceRuntime})
	td, err := s.createTodo(ctx, "Unsupported reporter", "", "conv1", "")
	mustDo(t, err)
	mustDo(t, s.superviseTodo(ctx, td.ID, "conv1", nil, 0))
	mustDo(t, s.linkTodoAgent(ctx, td.ID, "box", "worker", "Worker", "/code/app", "codex"))
	_, err = s.reportToSupervisor(ctx, "box", "worker", json.RawMessage(`{"kind":"blocked","text":"Confirmation needed"}`), time.Now())
	mustDo(t, err)
	got := sendsToConversation(f, "conv1")
	if len(got) != 1 || !strings.Contains(got[0], "Confirmation needed") {
		t.Fatalf("legacy reporter did not receive the blocked report: %v", got)
	}
}
