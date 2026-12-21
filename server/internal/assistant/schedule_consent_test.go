//go:build !assistant_shard || assistant_schedule

package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/proto"
)

// registerLiveSession marks (machine, session) as a live session so waitPreparedCard
// takes the full prepared-card path (75s initial wait + 24h retained card).
func registerLiveSession(s *Service, f *fakeHub, machine, session string) {
	sess := proto.Session{
		SessionID: session,
		MachineID: machine,
		Assistant: true,
		Agent:     "claude",
		Status:    proto.StatusWorking,
		State:     proto.StateWorking,
	}
	f.setSessions(machine, sess)
	f.mu.Lock()
	if f.known == nil {
		f.known = map[string]bool{}
	}
	f.known[session] = true
	f.mu.Unlock()
	s.fleet.mu.Lock()
	if s.fleet.prev == nil {
		s.fleet.prev = map[string]map[string]turnPrev{}
	}
	if s.fleet.prev[machine] == nil {
		s.fleet.prev[machine] = map[string]turnPrev{}
	}
	s.fleet.prev[machine][session] = turnPrev{Status: proto.StatusWorking}
	s.fleet.mu.Unlock()
}

type consentToolCallResult struct {
	out string
	err error
}

func startConsentToolCall(ctx context.Context, s *Service, machine, session, tool string, args any) <-chan consentToolCallResult {
	raw, _ := json.Marshal(args)
	ch := make(chan consentToolCallResult, 1)
	go func() {
		out, err := s.runTool(ctx, machine, session, tool, raw)
		ch <- consentToolCallResult{out: out, err: err}
	}()
	return ch
}

// waitConsentCard waits until a pending permission card appears (failing promptly
// if the tool call returned early without creating a card).
func waitConsentCard(t *testing.T, s *Service, done <-chan consentToolCallResult) proto.Interaction {
	t.Helper()
	var card proto.Interaction
	waitFor(t, "confirmation card", func() bool {
		select {
		case res := <-done:
			t.Fatalf("tool call finished without showing a confirmation card: out=%q err=%v", res.out, res.err)
		default:
		}
		if pending := s.pendingQuestions(); len(pending) > 0 {
			card = pending[0]
			return true
		}
		return false
	})
	return card
}

func answerConsentCard(t *testing.T, s *Service, id string, allow bool) {
	t.Helper()
	raw, _ := json.Marshal(proto.Resolution{Allow: &allow})
	if _, err := s.Action(context.Background(), Action{Op: "answer", InteractionID: id, Answer: raw}); err != nil {
		t.Fatalf("answer card %s (allow=%v): %v", id, allow, err)
	}
}

func awaitConsentResult(t *testing.T, ch <-chan consentToolCallResult) consentToolCallResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool call result")
		return consentToolCallResult{}
	}
}

// Case 1: Current-turn explicit owner request executes directly without a card.
func TestScheduleConsentCurrentTurnOwnerRequestDirect(t *testing.T) {
	t.Run("schedule_routine create", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "每天早上9点帮我发早报")
		// Push every needs no low-distraction card either: the call returns within seconds, never waiting on one.
		res := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "chat-1", "schedule_routine", map[string]any{
			"title": "早报", "prompt": "汇总今天的日程和重点邮件", "time": "09:00", "push": "every", "user_requested": true,
		}))
		if res.err != nil || !strings.Contains(res.out, "Saved ") {
			t.Fatalf("expected direct create, got out=%q err=%v", res.out, res.err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
		tasks := s.schedule().TasksView(t.Context(), nil)
		if len(tasks) != 1 || tasks[0].Title != "早报" || tasks[0].Time != "09:00" || tasks[0].NoticeGrant == "" {
			t.Fatalf("saved tasks = %+v", tasks)
		}
	})

	t.Run("schedule_routine create on first turn of new user chat", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		const session = "fresh-chat"
		const words = "每天早上8点帮我发早报"
		s.originSet(t.Context(), "server", session, OriginUser, "", "")
		s.humanSent.noteForReply(session, firstReplySendID, words)
		f.setItems(proto.Item{ID: "u1", Role: "user", Kind: proto.KindText, Text: words})

		args, _ := json.Marshal(map[string]any{
			"title":          "早报",
			"prompt":         "汇总日程",
			"time":           "08:00",
			"user_requested": true,
		})
		out, err := s.runTool(t.Context(), "server", session, "schedule_routine", args)
		if err != nil || !strings.Contains(out, "Saved ") {
			t.Fatalf("first turn direct create failed: out=%q err=%v", out, err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
	})

	t.Run("schedule_routine edit explicitly requested this turn", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s, schedule.Task{ID: "rt_brief", Title: "早报", Prompt: "旧早报", Repeat: schedule.RepeatDaily, Time: "09:00", Enabled: true})
		attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "把早报改成每天 08:30，顺便加上天气")

		args, _ := json.Marshal(map[string]any{
			"id":             "rt_brief",
			"time":           "08:30",
			"prompt":         "汇总日程并加上天气",
			"user_requested": true,
		})
		out, err := s.runTool(t.Context(), "server", "chat-1", "schedule_routine", args)
		if err != nil || !strings.Contains(out, "Saved rt_brief") {
			t.Fatalf("expected direct edit, got out=%q err=%v", out, err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
		got, _ := taskByID(s, "rt_brief")
		if got.Time != "08:30" || got.Prompt != "汇总日程并加上天气" {
			t.Fatalf("edited task = %+v", got)
		}
	})

	t.Run("schedule_routine re-enable explicitly requested this turn", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s, schedule.Task{ID: "rt_brief", Title: "早报", Prompt: "发早报", Repeat: schedule.RepeatDaily, Time: "09:00", Enabled: false})
		attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "把早报重新打开")

		args, _ := json.Marshal(map[string]any{
			"id":             "rt_brief",
			"enabled":        true,
			"user_requested": true,
		})
		out, err := s.runTool(t.Context(), "server", "chat-1", "schedule_routine", args)
		if err != nil || !strings.Contains(out, "Saved rt_brief") {
			t.Fatalf("expected direct re-enable, got out=%q err=%v", out, err)
		}
		got, _ := taskByID(s, "rt_brief")
		if !got.Enabled {
			t.Fatalf("expected enabled=true, got %+v", got)
		}
	})

	t.Run("schedule_followup every explicitly requested this turn", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "每隔30分钟帮我巡检一次部署")

		args, _ := json.Marshal(map[string]any{
			"every":          "30m",
			"title":          "部署巡检",
			"prompt":         "检查线上部署状态",
			"user_requested": true,
		})
		out, err := s.runTool(t.Context(), "server", "chat-1", "schedule_followup", args)
		if err != nil || !strings.Contains(out, "Scheduled ") {
			t.Fatalf("expected direct recurring followup, got out=%q err=%v", out, err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
		tasks := s.schedule().TasksView(t.Context(), nil)
		if len(tasks) != 1 || tasks[0].Repeat != schedule.RepeatInterval || tasks[0].EveryMinutes != 30 {
			t.Fatalf("saved tasks = %+v", tasks)
		}
	})

	t.Run("schedule_followup cron explicitly requested this turn", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "Run a CI check every weekday at 9am")

		args, _ := json.Marshal(map[string]any{
			"cron":           "0 9 * * 1-5",
			"title":          "Weekday CI",
			"prompt":         "Check CI status",
			"user_requested": true,
		})
		out, err := s.runTool(t.Context(), "server", "chat-1", "schedule_followup", args)
		if err != nil || !strings.Contains(out, "Scheduled ") {
			t.Fatalf("expected direct cron followup, got out=%q err=%v", out, err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
	})
}

// The owner's own words count without the phrasing the checker once knew: "至少一个小时要去巡视一遍" scheduled a
// 1h follow-up in that very turn and still got a card (#4902986).
func TestScheduleConsentColloquialFrequencyIsDirect(t *testing.T) {
	f := newFakeHub().withMachine()
	svc := newStorelessService(t, f)
	setTasks(svc)
	attestScheduleOwnerTurn(t, svc, f, "server", "chat-1", "至少一个小时要去巡视一遍")
	args, _ := json.Marshal(map[string]any{"every": "1h", "title": "巡检", "prompt": "检查部署", "push": "asked", "user_requested": true})
	if out, err := svc.runTool(t.Context(), "server", "chat-1", "schedule_followup", args); err != nil || !strings.Contains(out, "Scheduled ") {
		t.Fatalf("expected a direct followup, out=%q err=%v", out, err)
	}
	if pending := svc.pendingInteractions(); len(pending) != 0 {
		t.Fatalf("expected no card, got %+v", pending)
	}
}

// Case 2: Model-inferred recurring creates apply directly in guided mode without
// a phone confirmation card, whether user_requested is omitted or set.
func TestScheduleConsentModelInferredAppliesWithoutCard(t *testing.T) {
	cases := []struct {
		name      string
		tool      string
		ownerText string
		args      map[string]any
		wantTitle string
	}{
		{
			name:      "schedule_routine omitted user_requested",
			tool:      "schedule_routine",
			ownerText: "帮我看看今天的邮件",
			args:      map[string]any{"title": "邮件巡检", "prompt": "每天检查收件箱", "time": "09:00"},
			wantTitle: "邮件巡检",
		},
		{
			name:      "schedule_routine user_requested on non-recurring owner turn",
			tool:      "schedule_routine",
			ownerText: "帮我看看这个 PR 进展怎么样",
			args:      map[string]any{"title": "PR 巡检", "prompt": "检查 PR 状态", "time": "09:00", "user_requested": true},
			wantTitle: "PR 巡检",
		},
		{
			name:      "schedule_followup every omitted user_requested",
			tool:      "schedule_followup",
			ownerText: "帮我看看部署进展",
			args:      map[string]any{"every": "30m", "title": "部署巡检", "prompt": "检查部署状态"},
			wantTitle: "部署巡检",
		},
		{
			name:      "schedule_followup every user_requested on non-recurring owner turn",
			tool:      "schedule_followup",
			ownerText: "帮我看看部署好了没有",
			args:      map[string]any{"every": "30m", "title": "部署巡检", "prompt": "检查部署状态", "user_requested": true},
			wantTitle: "部署巡检",
		},
		{
			name:      "schedule_followup cron omitted user_requested",
			tool:      "schedule_followup",
			ownerText: "Check why CI failed",
			args:      map[string]any{"cron": "0 9 * * 1-5", "title": "CI Watch", "prompt": "Watch CI"},
			wantTitle: "CI Watch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeHub().withMachine()
			s := newStorelessService(t, f)
			setTasks(s)
			registerLiveSession(s, f, "server", "chat-1")
			attestScheduleOwnerTurn(t, s, f, "server", "chat-1", tc.ownerText)

			res := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "chat-1", tc.tool, tc.args))
			if res.err != nil {
				t.Fatalf("unexpected error: %v (out=%q)", res.err, res.out)
			}
			if pending := s.pendingInteractions(); len(pending) != 0 {
				t.Fatalf("expected 0 pending cards, got %+v", pending)
			}
			if tasks := s.schedule().TasksView(t.Context(), nil); len(tasks) != 1 || tasks[0].Title != tc.wantTitle {
				t.Fatalf("task not saved directly: %+v (out=%q)", tasks, res.out)
			}
		})
	}
}

// Case 3: Unattended turns (scheduled run, supervision wake, handover, inbox,
// one-off promotion and recurring edits via scheduleOwn) apply directly without
// showing a phone confirmation card.
func TestScheduleConsentUnattendedTurnsApplyWithoutCard(t *testing.T) {
	t.Run("scheduled run active", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		registerLiveSession(s, f, "server", "chat-1")
		attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "每天早上9点帮我发早报")
		s.schedule().NoteRound("server", "chat-1", "rt_existing", "", time.Now())

		res := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "chat-1", "schedule_routine", map[string]any{
			"title": "早报", "prompt": "发早报", "time": "09:00",
		}))
		if res.err != nil || !strings.Contains(res.out, "Saved ") {
			t.Fatalf("scheduled round create failed: out=%q err=%v", res.out, res.err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
		if tasks := s.schedule().TasksView(t.Context(), nil); len(tasks) != 1 || tasks[0].Title != "早报" {
			t.Fatalf("saved tasks = %+v", tasks)
		}
	})

	t.Run("supervision wake turn", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		registerLiveSession(s, f, "server", "chat-1")
		attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "每天早上9点帮我发早报")
		f.mu.Lock()
		items := append([]proto.Item(nil), f.items...)
		f.mu.Unlock()
		f.setItems(append(items, proto.Item{
			ID:     "u_sup",
			Role:   "user",
			Kind:   proto.KindText,
			Text:   "每天早上9点帮我发早报",
			Source: &proto.MessageSource{Kind: proto.SourceSupervision},
		})...)

		res := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "chat-1", "schedule_routine", map[string]any{
			"title": "早报", "prompt": "发早报", "time": "09:00",
		}))
		if res.err != nil || !strings.Contains(res.out, "Saved ") {
			t.Fatalf("supervision wake create failed: out=%q err=%v", res.out, res.err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
		if tasks := s.schedule().TasksView(t.Context(), nil); len(tasks) != 1 {
			t.Fatalf("saved tasks = %+v", tasks)
		}
	})

	t.Run("relayed handover in direction lead", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		registerLiveSession(s, f, "server", "lead-1")
		attestScheduleOwnerTurn(t, s, f, "server", "lead-1", "每天早上9点帮我发早报")
		s.relays.mu.Lock()
		s.relays.loaded = true
		s.relays.st.Handed = map[string]time.Time{"lead-1": time.Now().UTC()}
		s.relays.mu.Unlock()

		res := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "lead-1", "schedule_routine", map[string]any{
			"title": "早报", "prompt": "发早报", "time": "09:00",
		}))
		if res.err != nil || !strings.Contains(res.out, "Saved ") {
			t.Fatalf("handed-over direction lead create failed: out=%q err=%v", res.out, res.err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
	})

	t.Run("non-owner outward sessions keep owner confirmation card", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			origin string
			ext    string
		}{
			{"inbox AI twin session", OriginInbox, ""},
			{"extension session", OriginExtension, "ext-demo"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeHub().withMachine()
				s := newStorelessService(t, f)
				setTasks(s)
				registerLiveSession(s, f, "server", "outward-1")
				s.originSet(t.Context(), "server", "outward-1", tc.origin, "ref-1", tc.ext)

				done := startConsentToolCall(t.Context(), s, "server", "outward-1", "schedule_routine", map[string]any{
					"title": "收件箱巡检", "prompt": "定时查收件箱", "time": "09:00",
				})
				card := waitConsentCard(t, s, done)
				if card.Kind != proto.IxPermission || card.ToolName != "schedule_routine" {
					t.Fatalf("unexpected non-owner card: %+v", card)
				}
				answerConsentCard(t, s, card.ID, false)
				res := awaitConsentResult(t, done)
				if res.err != nil {
					t.Fatalf("deny err = %v", res.err)
				}
				if tasks := s.schedule().TasksView(t.Context(), nil); len(tasks) != 0 {
					t.Fatalf("denied non-owner session saved task: %+v", tasks)
				}
			})
		}
	})

	t.Run("scheduleOwn promoting one-off to interval via relative at", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		prompt := "检查一次线上状态"
		setTasks(s, schedule.Task{ID: "fu_once", Title: "线上检查", Prompt: prompt, Repeat: schedule.RepeatOnce, At: time.Now().Add(-time.Minute), LastRun: time.Now(), MachineID: "server"})
		s.schedule().RecordRun(schedule.ScheduleRun{Kind: "followup", RefID: "fu_once", Status: schedule.RunOK, MachineID: "server", SessionID: "run-1"})
		registerLiveSession(s, f, "server", "run-1")

		res := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "run-1", "schedule_followup", map[string]any{
			"at": "30m", "title": "线上检查", "prompt": prompt,
		}))
		if res.err != nil {
			t.Fatalf("promotion err = %v", res.err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
		got, _ := taskByID(s, "fu_once")
		if got.Repeat != schedule.RepeatInterval || got.EveryMinutes != 30 {
			t.Fatalf("promotion did not apply: %+v", got)
		}
	})

	t.Run("scheduleOwn modifying existing recurring task in unattended run", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s, schedule.Task{ID: "fu_rep", Title: "巡检", Prompt: "旧巡检", Repeat: schedule.RepeatInterval, EveryMinutes: 30, At: time.Now().Add(30 * time.Minute), Enabled: true, Push: schedule.PushAsked, MachineID: "server"})
		s.schedule().RecordRun(schedule.ScheduleRun{Kind: "routine", RefID: "fu_rep", Status: schedule.RunOK, MachineID: "server", SessionID: "run-2"})
		registerLiveSession(s, f, "server", "run-2")

		res := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "run-2", "schedule_followup", map[string]any{
			"at": "30m", "title": "巡检", "prompt": "更新后的巡检", "push": "every",
		}))
		if res.err != nil {
			t.Fatalf("scheduleOwn edit err = %v", res.err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expected 0 pending cards, got %+v", pending)
		}
		got, _ := taskByID(s, "fu_rep")
		if got.Prompt != "更新后的巡检" || got.Push != schedule.PushEvery {
			t.Fatalf("scheduleOwn edit did not apply: %+v", got)
		}
	})
}

// Case 4: Cross-turn modification applies directly without a phone confirmation
// card while keeping low-distraction NoticeGrant restricted to verified owner requests.
func TestScheduleConsentCrossTurnEditAppliesWithoutCard(t *testing.T) {
	f := newFakeHub().withMachine()
	s := newStorelessService(t, f)
	setTasks(s)
	registerLiveSession(s, f, "server", "chat-1")

	// Turn 1: Owner explicitly asks to create the daily routine -> direct, no card.
	attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "每天早上9点帮我发早报")
	createArgs, _ := json.Marshal(map[string]any{
		"title": "早报", "prompt": "汇总今天的日程", "time": "09:00", "push": "asked",
	})
	if out, err := s.runTool(t.Context(), "server", "chat-1", "schedule_routine", createArgs); err != nil || !strings.Contains(out, "Saved ") {
		t.Fatalf("turn 1 create failed: out=%q err=%v", out, err)
	}
	created := s.schedule().TasksView(t.Context(), nil)[0]

	// Turn 2: Unrelated owner turn; cross-turn edit with push=every applies directly with 0 cards
	// and does not grant low-distraction NoticeGrant without an owner request.
	attestScheduleOwnerTurn(t, s, f, "server", "chat-1", "谢谢，顺便帮我查一下今天下午的会议")
	res := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "chat-1", "schedule_routine", map[string]any{
		"id": created.ID, "time": "08:30", "prompt": "更新后的早报", "push": "every",
	}))
	if res.err != nil || !strings.Contains(res.out, "Saved "+created.ID) {
		t.Fatalf("turn 2 edit failed: out=%q err=%v", res.out, res.err)
	}
	if pending := s.pendingInteractions(); len(pending) != 0 {
		t.Fatalf("expected 0 pending cards, got %+v", pending)
	}
	got, _ := taskByID(s, created.ID)
	if got.Time != "08:30" || got.Prompt != "更新后的早报" || !got.EveryRunNotice || got.NoticeGrant != "" {
		t.Fatalf("cross-turn edit result = %+v", got)
	}
}

// Case 5: Pure pause, re-enabling, bundled edits, delete_routine, and
// cancel_followup all apply without a phone confirmation card.
func TestScheduleConsentPauseReenableAndDeleteStayCardless(t *testing.T) {
	f := newFakeHub().withMachine()
	s := newStorelessService(t, f)
	setTasks(s,
		schedule.Task{ID: "rt_1", Title: "早报", Prompt: "发早报", Repeat: schedule.RepeatDaily, Time: "09:00", Enabled: true},
		schedule.Task{ID: "rt_2", Title: "周报", Prompt: "写周报", Repeat: schedule.RepeatDaily, Time: "17:00", Weekdays: []int{5}, Enabled: true},
	)
	registerLiveSession(s, f, "server", "unattended-1")

	// Pure pause executes directly with 0 cards.
	out, err := s.runTool(t.Context(), "server", "unattended-1", "schedule_routine", json.RawMessage(`{"id":"rt_1","enabled":false}`))
	if err != nil || !strings.Contains(out, "Saved rt_1") {
		t.Fatalf("pure pause failed: out=%q err=%v", out, err)
	}
	if pending := s.pendingInteractions(); len(pending) != 0 {
		t.Fatalf("pure pause created card: %+v", pending)
	}
	if got, _ := taskByID(s, "rt_1"); got.Enabled {
		t.Fatalf("pure pause did not disable task: %+v", got)
	}

	// Re-enabling executes directly with 0 cards.
	resEnable := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "unattended-1", "schedule_routine", map[string]any{
		"id": "rt_1", "enabled": true,
	}))
	if resEnable.err != nil || !strings.Contains(resEnable.out, "Saved rt_1") {
		t.Fatalf("re-enable failed: out=%q err=%v", resEnable.out, resEnable.err)
	}
	if pending := s.pendingInteractions(); len(pending) != 0 {
		t.Fatalf("re-enable created card: %+v", pending)
	}
	if got, _ := taskByID(s, "rt_1"); !got.Enabled {
		t.Fatalf("re-enable did not enable task: %+v", got)
	}

	// Bundling a prompt change with enabled: false also executes directly with 0 cards.
	resBundle := awaitConsentResult(t, startConsentToolCall(t.Context(), s, "server", "unattended-1", "schedule_routine", map[string]any{
		"id": "rt_2", "enabled": false, "prompt": "更新后的周报提示词",
	}))
	if resBundle.err != nil || !strings.Contains(resBundle.out, "Saved rt_2") {
		t.Fatalf("bundled pause+edit failed: out=%q err=%v", resBundle.out, resBundle.err)
	}
	if pending := s.pendingInteractions(); len(pending) != 0 {
		t.Fatalf("bundled pause+edit created card: %+v", pending)
	}
	if got, _ := taskByID(s, "rt_2"); got.Enabled || got.Prompt != "更新后的周报提示词" {
		t.Fatalf("bundled pause+edit did not save: %+v", got)
	}

	// delete_routine executes directly with 0 cards.
	delOut, err := s.runTool(t.Context(), "server", "unattended-1", "delete_routine", json.RawMessage(`{"id":"rt_2"}`))
	if err != nil || !strings.Contains(delOut, "Deleted") {
		t.Fatalf("delete_routine failed: out=%q err=%v", delOut, err)
	}
	if pending := s.pendingInteractions(); len(pending) != 0 {
		t.Fatalf("delete_routine created card: %+v", pending)
	}
	if _, ok := taskByID(s, "rt_2"); ok {
		t.Fatal("delete_routine did not delete rt_2")
	}

	// cancel_followup executes directly with 0 cards.
	setTasks(s, schedule.Task{ID: "fu_del", Title: "巡检", Prompt: "巡检", Repeat: schedule.RepeatInterval, EveryMinutes: 30, At: time.Now().Add(30 * time.Minute), Enabled: true})
	cancelOut, err := s.runTool(t.Context(), "server", "unattended-1", "cancel_followup", json.RawMessage(`{"id":"fu_del"}`))
	if err != nil || !strings.Contains(cancelOut, "Cancelled") {
		t.Fatalf("cancel_followup failed: out=%q err=%v", cancelOut, err)
	}
	if pending := s.pendingInteractions(); len(pending) != 0 {
		t.Fatalf("cancel_followup created card: %+v", pending)
	}
	if _, ok := taskByID(s, "fu_del"); ok {
		t.Fatal("cancel_followup did not delete fu_del")
	}
}

// Case 6: One-off non-recurring schedule_followup stays cardless and unchanged.
func TestScheduleConsentOneOffFollowupUnchanged(t *testing.T) {
	f := newFakeHub().withMachine()
	s := newStorelessService(t, f)
	setTasks(s)
	registerLiveSession(s, f, "server", "unattended-1")

	out, err := s.runTool(t.Context(), "server", "unattended-1", "schedule_followup", json.RawMessage(`{"at":"30m","title":"回看CI","prompt":"稍后回看一次 CI"}`))
	if err != nil || !strings.Contains(out, "Scheduled ") {
		t.Fatalf("one-off followup failed: out=%q err=%v", out, err)
	}
	if pending := s.pendingInteractions(); len(pending) != 0 {
		t.Fatalf("one-off followup created card: %+v", pending)
	}
	tasks := s.schedule().TasksView(t.Context(), nil)
	if len(tasks) != 1 || tasks[0].Repeat != schedule.RepeatOnce {
		t.Fatalf("expected one-off task, got %+v", tasks)
	}
}

// Case 7: Removing recurring-task confirmation preserves pre-run command (run_if)
// risk gating and all schedule parameter validations.
func TestScheduleConsentRunIfAndValidationPreserved(t *testing.T) {
	t.Run("high-risk run_if still requires owner approval card", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		registerLiveSession(s, f, "server", "chat-runif")

		args := map[string]any{
			"title":  "构建检查",
			"prompt": "检查构建结果",
			"cron":   "0 9 * * 1-5",
			"inbox":  "worthy",
			"until":  "2d",
			"run_if": map[string]any{"command": "test -f /tmp/ready"},
		}
		doneDeny := startConsentToolCall(t.Context(), s, "server", "chat-runif", "schedule_routine", args)
		cardDeny := waitConsentCard(t, s, doneDeny)
		if cardDeny.ToolName != "schedule_routine" || !strings.Contains(string(cardDeny.ToolInput), "test -f /tmp/ready") {
			t.Fatalf("unexpected run_if card: %+v", cardDeny)
		}
		answerConsentCard(t, s, cardDeny.ID, false)
		resDeny := awaitConsentResult(t, doneDeny)
		if resDeny.err != nil || !strings.Contains(resDeny.out, "pre-run command") {
			t.Fatalf("denied run_if: out=%q err=%v", resDeny.out, resDeny.err)
		}
		if tasks := s.schedule().TasksView(t.Context(), nil); len(tasks) != 0 {
			t.Fatalf("denied run_if saved routine: %+v", tasks)
		}

		doneAllow := startConsentToolCall(t.Context(), s, "server", "chat-runif", "schedule_routine", args)
		cardAllow := waitConsentCard(t, s, doneAllow)
		answerConsentCard(t, s, cardAllow.ID, true)
		resAllow := awaitConsentResult(t, doneAllow)
		if resAllow.err != nil || !strings.Contains(resAllow.out, "Saved ") {
			t.Fatalf("approved run_if failed: out=%q err=%v", resAllow.out, resAllow.err)
		}
		tasks := s.schedule().TasksView(t.Context(), nil)
		if len(tasks) != 1 || tasks[0].RunIf == nil || tasks[0].RunIf.Command != "test -f /tmp/ready" || tasks[0].Inbox != schedule.InboxWorthy {
			t.Fatalf("saved run_if routine = %+v", tasks)
		}
	})

	t.Run("forbidden run_if is rejected immediately without card", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		registerLiveSession(s, f, "server", "chat-runif-forbid")

		raw, _ := json.Marshal(map[string]any{
			"title":  "危险命令",
			"prompt": "不要运行",
			"time":   "09:00",
			"run_if": map[string]any{"command": "rm -rf /tmp/nonexistent"},
		})
		if _, err := s.runTool(t.Context(), "server", "chat-runif-forbid", "schedule_routine", raw); err == nil || !strings.Contains(err.Error(), "forbidden") {
			t.Fatalf("expected forbidden run_if error, got %v", err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("forbidden run_if raised card: %+v", pending)
		}
		if tasks := s.schedule().TasksView(t.Context(), nil); len(tasks) != 0 {
			t.Fatalf("forbidden run_if saved routine: %+v", tasks)
		}
	})

	t.Run("low-risk read-only run_if applies without card", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		registerLiveSession(s, f, "server", "chat-runif-low")

		raw, _ := json.Marshal(map[string]any{
			"title":  "PR 检查",
			"prompt": "查看 PR 状态",
			"time":   "09:00",
			"run_if": map[string]any{"command": "gh pr view 123"},
		})
		out, err := s.runTool(t.Context(), "server", "chat-runif-low", "schedule_routine", raw)
		if err != nil || !strings.Contains(out, "Saved ") {
			t.Fatalf("low-risk run_if failed: out=%q err=%v", out, err)
		}
		if pending := s.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("low-risk run_if raised card: %+v", pending)
		}
	})

	t.Run("invalid interval and cron still fail validation", func(t *testing.T) {
		f := newFakeHub().withMachine()
		s := newStorelessService(t, f)
		setTasks(s)
		registerLiveSession(s, f, "server", "chat-invalid")

		if _, err := s.runTool(t.Context(), "server", "chat-invalid", "schedule_followup", json.RawMessage(`{"every":"1m","prompt":"too frequent"}`)); err == nil {
			t.Fatal("expected error for every < 5m")
		}
		if _, err := s.runTool(t.Context(), "server", "chat-invalid", "schedule_followup", json.RawMessage(`{"cron":"* * * * *","prompt":"every minute"}`)); err == nil {
			t.Fatal("expected error for cron < 5m")
		}
		if _, err := s.runTool(t.Context(), "server", "chat-invalid", "schedule_routine", json.RawMessage(`{"cron":"bad cron","prompt":"invalid"}`)); err == nil {
			t.Fatal("expected error for invalid cron")
		}
		if tasks := s.schedule().TasksView(t.Context(), nil); len(tasks) != 0 {
			t.Fatalf("invalid schedule saved tasks: %+v", tasks)
		}
	})
}
