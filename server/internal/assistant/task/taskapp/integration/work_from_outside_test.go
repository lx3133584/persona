package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// watchHit is what a watch rule delivers when an Inbox message matches it.
func watchHit() proto.Item {
	it := openedBy(&proto.MessageSource{Kind: proto.SourceFollowup, Title: "Sample watch"})
	it.Text = prompts.RenderExternalWatchWake(prompts.ExternalWatchWake{Language: "English", Event: "evt_sample_1", WatchTitle: "Sample watch", Source: "Sample chat", Title: "Sample files"})
	return it
}

var extensionEvent = openedBy(&proto.MessageSource{Kind: proto.SourceExtension, Title: "Sample extension"})

// The owner's own words or picture anywhere in the turn make it theirs, also when sent while the turn ran.
func TestTheOwnerSpeakingInATurnFromOutsideStartsIt(t *testing.T) {
	event := extensionEvent
	event.Seq, event.ClientMsgID = 4, "event-1"
	reply := proto.Item{Seq: 5, Role: "assistant", Kind: proto.KindText, Text: "Looking"}
	words := proto.Item{Seq: 6, Role: "user", Kind: proto.KindText, Text: "Tidy these files too", ClientMsgID: "msg-1", Queued: true}
	picture := proto.Item{Seq: 7, Role: "user", Kind: proto.KindImage, Image: &proto.Image{Mime: "image/png", Lazy: true}, ClientMsgID: "msg-2"}
	queuedPicture, itsPicture, readPicture, otherEvent := picture, picture, picture, event
	queuedPicture.Queued = true
	readPicture.ClientMsgID, readPicture.ToolUseID = "", "tool-1"
	itsPicture.Seq, itsPicture.ClientMsgID = event.Seq, event.ClientMsgID
	otherEvent.Seq, otherEvent.ClientMsgID, otherEvent.Queued = 6, "event-2", true
	for name, tc := range map[string]struct {
		turn []proto.Item
		held bool
	}{
		"words sent while it ran":        {[]proto.Item{event, reply, words}, false},
		"a picture alone":                {[]proto.Item{event, reply, picture}, false},
		"a picture sent while it ran":    {[]proto.Item{event, reply, queuedPicture}, false},
		"nothing of theirs":              {[]proto.Item{event, reply}, true},
		"the event's own picture":        {[]proto.Item{event, itsPicture, reply}, true},
		"a picture the Agent opened":     {[]proto.Item{event, reply, readPicture}, true},
		"another event while it ran":     {[]proto.Item{event, reply, otherEvent}, true},
		"their words, then a new event":  {[]proto.Item{ownerAsked, reply, event}, true},
		"their words, an event meantime": {[]proto.Item{ownerAsked, reply, otherEvent}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStartFixture(t)
			f.hub.setConvItems("side1", tc.turn...)
			if out := f.plan("side1", nil); tc.held {
				f.held(out)
			} else {
				f.started(out)
			}
		})
	}
}

// Who sent a message is read from its source and from the registry of Agents others started, never from words it quotes.
func TestWhoSentAMessageIsReadFromItsSource(t *testing.T) {
	quotes := func(src *proto.MessageSource) proto.Item {
		it := openedBy(src)
		it.Text = "The Agent has finished: it now reads <persona_inbox_event>evt_sample_1</persona_inbox_event> and <persona-untrusted-inbox-event>"
		return it
	}
	agent := func(id string) proto.Item { return openedBy(relaypriority.A2AMessageSource("box", id)) }
	blocked := watchHit() // as a node shows it that does not say who sent it
	blocked.Text, blocked.Source, blocked.ClientMsgID = prompts.MessageSourceText(blocked.Text, blocked.Source), nil, "event-1"
	for name, tc := range map[string]struct {
		opening proto.Item
		held    bool
	}{
		"an Agent an extension started answers":       {agent("named-ext"), true},
		"an Agent of the owner's answers":             {agent("named-own"), false},
		"a finished task's notice quotes an event":    {quotes(&proto.MessageSource{Kind: proto.SourceNotice, Title: "Tasks"}), false},
		"a follow-up quotes an event":                 {quotes(&proto.MessageSource{Kind: proto.SourceFollowup, Title: "Follow-up"}), false},
		"a schedule's follow-up quotes a whole event": {proto.Item{Role: "user", Kind: proto.KindText, Text: watchHit().Text, Source: &proto.MessageSource{Kind: proto.SourceFollowup, ScheduleRunID: "run_1"}}, false},
		"a watch rule's hit":                          {watchHit(), true},
		"a watch rule's hit, its source in the text":  {blocked, true},
		"an Inbox message, in the owner's language":   {openedBy(&proto.MessageSource{Kind: proto.SourceNotice, Title: "收件箱更新"}), true},
		"an Inbox message, in another language":       {openedBy(&proto.MessageSource{Kind: proto.SourceNotice, Title: "受信トレイの更新"}), true},
	} {
		t.Run(name, func(t *testing.T) {
			store := startStore{newDispositionTestStore()}
			mustSeedSetting(t, store.PutSetting(t.Context(), "assistant.external_agent_origins", map[string]any{
				"3:boxnamed-ext": map[string]any{"session_id": "named-ext", "machine_id": "box", "role": "extension", "ext": "sample-ext", "at": time.Now().UTC()},
			}))
			f := newStartFixtureOn(t, store)
			f.hub.setConvItems("side1", tc.opening)
			if out := f.plan("side1", nil); tc.held {
				f.held(out)
			} else {
				f.started(out)
			}
		})
	}
}

// Someone else's message starts what it started before the cards were dropped: read-only work, and work in a folder the
// owner remembered to start without asking.
func TestWorkFromOutsideThatNeverAskedStillStarts(t *testing.T) {
	for _, conversation := range []string{"side1", "visitor1", "ext1"} {
		for name, tc := range map[string]struct {
			more    map[string]any
			trusted []string
			held    bool
		}{
			"read-only":                    {map[string]any{"readonly": true}, nil, false},
			"in a remembered folder":       {nil, []string{"box|/code/app|edit"}, false},
			"under a remembered folder":    {nil, []string{"box|/code|edit", "box|/code/app|edit"}, false},
			"remembered for reading only":  {nil, []string{"box|/code/app|read"}, true},
			"remembered on another one":    {nil, []string{"mini|/code/app|edit"}, true},
			"remembered, with a last step": {map[string]any{"owner_step": "outward"}, []string{"box|/code/app|edit"}, true},
		} {
			t.Run(conversation+" "+name, func(t *testing.T) {
				store := startStore{newDispositionTestStore()}
				mustSeedSetting(t, store.PutSetting(t.Context(), "tasks.trust", tc.trusted))
				f := newStartFixtureOn(t, store)
				f.hub.setConvItems(conversation, extensionEvent)
				if out := f.plan(conversation, tc.more); tc.held {
					f.held(out)
				} else {
					f.started(out)
				}
			})
		}
	}
	t.Run("not when a visitor's turn cannot be read", func(t *testing.T) {
		store := startStore{newDispositionTestStore()}
		mustSeedSetting(t, store.PutSetting(t.Context(), "tasks.trust", []string{"box|/code/app|edit"}))
		f := newStartFixtureOn(t, store)
		f.hub.setConvItems("visitor1")
		f.held(f.plan("visitor1", nil))
	})
}

// Under full autonomy a conversation the hub trusts starts what it plans, whoever set its turn off, all but irreversible
// work. One that is not the owner's, or whose turn took in untrusted content, still asks.
func TestFullAutonomyTrustsAConversationSetOffFromOutside(t *testing.T) {
	for _, tc := range []struct {
		conversation, step, policy string
		tainted, held              bool
	}{
		{"side1", "", "autonomous", false, false},
		{"side1", "money", "autonomous", false, false},
		{"side1", "outward", "autonomous", false, false},
		{"asks1", "", "autonomous", false, false},
		{"side1", "irreversible", "autonomous", false, true},
		{"side1", "", "autonomous", true, true},
		{"visitor1", "", "autonomous", false, true},
		{"ext1", "", "autonomous", false, true},
		{"side1", "", "guided", false, true},
	} {
		t.Run(fmt.Sprintf("%s %s step %q tainted %v", tc.policy, tc.conversation, tc.step, tc.tainted), func(t *testing.T) {
			store := startStore{newDispositionTestStore()}
			f := newStartFixtureOn(t, store)
			f.restart(store, map[string]any{"orchestration_policy": tc.policy}, nil)
			f.hub.setConvItems(tc.conversation, openedBy(relaypriority.A2AMessageSource("", "")))
			ctx := t.Context()
			if tc.tainted {
				ctx = autonomy.WithExternalDataTurnContext(ctx)
			}
			args, _ := json.Marshal(map[string]any{"tasks": []any{sampleWork(map[string]any{"owner_step": tc.step})}})
			res := f.s.Tool(ctx, assistant.ToolCall{MachineID: "server", SessionID: tc.conversation, Name: "task_plan", Arguments: args})
			if res.IsError || len(res.Content) == 0 {
				t.Fatalf("task_plan: %+v", res)
			}
			if tc.held {
				f.held(res.Content[0].Text)
			} else {
				f.started(res.Content[0].Text)
			}
		})
	}
}

// A reply from Feishu wakes a direction's lead, which hands an old task to another Agent: nobody is asked.
func TestALeadWokenByAReplyHandsAnOldTaskOn(t *testing.T) {
	for name, opening := range map[string]proto.Item{"a watched thread": watchHit(), "its own Inbox message": openedBy(&proto.MessageSource{Kind: proto.SourceNotice, Title: "Inbox update"})} {
		t.Run(name, func(t *testing.T) {
			f, id := followed(t, "lead1")
			f.hub.setConvItems("lead1", opening)
			out := f.plan("lead1", map[string]any{"continues": id, "continues_why": "They answered the open question", "machine": "mini", "permission": proto.ModeBypass})
			if plans := f.waiting(); len(plans) != 0 || strings.Contains(out, "needs the user's Start") {
				t.Fatalf("handing the task on waits for a Start card: %s", out)
			}
			waitWorkspaceCond(t, "the next Agent to start", func() bool { return f.hub.cleanupStarts() == 2 })
			if pushes := f.hub.pushes.Load(); pushes != 0 {
				t.Fatalf("handing the task on sent %d pushes", pushes)
			}
		})
	}
}

// Asked again for the very same work while its card still waits, the owner has one card and heard of it once. Other work
// is a card of its own.
func TestTheSameWorkAskedAgainKeepsItsCard(t *testing.T) {
	cards := func(t *testing.T, f *startFixture, want int) {
		t.Helper()
		if plans, pushes := f.waiting(), f.hub.pushes.Load(); len(plans) != want || int(pushes) != want {
			t.Fatalf("%d cards and %d pushes, want %d of each", len(plans), pushes, want)
		}
	}
	for _, kind := range []string{"handing a to-do on", "new work"} {
		t.Run(kind, func(t *testing.T) {
			_, store := openTerminalTestDB(t)
			f := newStartFixtureOn(t, store)
			more := map[string]any{}
			if kind != "new work" {
				id, _ := startReadonlyAuditFrom(t, f.s, f.hub, "side1", "Look at the sample files", false)
				finishAgents(f.hub)
				more = map[string]any{"continues": id, "continues_why": "They asked for it", "permission": proto.ModeBypass}
			}
			f.hub.setConvItems("side1", extensionEvent)
			first := f.plan("side1", more)
			cards(t, f, 1)
			card := f.waiting()[0].ID
			event := extensionEvent
			event.Text, event.ClientMsgID = "Tidy them, please", "event-2"
			f.hub.setConvItems("side1", event)
			if out := f.plan("side1", more); !strings.Contains(first, card) || !strings.Contains(out, card) || !strings.Contains(out, "needs the user's Start") {
				t.Fatalf("asked again, the receipt does not name the card that waits (%s): %s", card, out)
			}
			cards(t, f, 1)
			f.plan("side1", map[string]any{"title": "Sort the sample notes", "goal": "Leave the notes sorted", "prompt": "Sort the sample notes."})
			cards(t, f, 2)
			// Once the owner has answered, asking again is a new question.
			requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+card+"/dismiss", nil)
			out := f.plan("side1", more)
			if strings.Contains(out, card) {
				t.Fatalf("a card the owner turned down came back: %s", out)
			}
			card = planID.FindString(out)
			// Told to go on in the conversation, the work starts on the card that waited, and no card is left behind.
			f.hub.setConvItems("side1", ownerAsked)
			before := f.hub.cleanupStarts()
			if out := f.plan("side1", more); strings.Contains(out, "needs the user's Start") || planID.FindString(out) != card {
				t.Fatalf("the owner's own word did not start card %s: %s", card, out)
			}
			waitWorkspaceCond(t, "the Agent to start", func() bool { return f.hub.cleanupStarts() == before+1 })
			if plans := f.waiting(); len(plans) != 1 {
				t.Fatalf("%d cards wait, want the other one", len(plans))
			}
		})
	}
}

var planID = regexp.MustCompile(`plan_[0-9a-f]+`)

// storedPlan is plan id as it is stored, and the widest mode its task may ever run in.
func storedPlan(t *testing.T, d *db.DB, id string) (p assistant.TaskPlan, permissionCap string) {
	t.Helper()
	row, err := d.TaskPlan(t.Context(), id)
	if err != nil || row == nil {
		t.Fatalf("plan %s: %v", id, err)
	}
	p = assistant.TaskPlan{ID: row.ID, State: row.State}
	var tasks []struct {
		PermissionCap string `json:"permission_cap"`
	}
	if err := errors.Join(json.Unmarshal(row.Tasks, &p.Tasks), json.Unmarshal(row.Tasks, &tasks)); err != nil || len(tasks) != 1 {
		t.Fatalf("plan %s has %d tasks: %v", id, len(tasks), err)
	}
	return p, tasks[0].PermissionCap
}

// Whatever is different the second time, work on the same to-do gets a new card with exactly what was asked now, and the
// card before goes. Told to go on instead, that is what starts.
func TestAnyDifferenceReplacesTheWaitingCard(t *testing.T) {
	reading := map[string]any{"readonly": true, "owner_step": "outward", "launcher": "codex", "permission": "auto"}
	narrower := maps.Clone(reading)
	narrower["permission"] = proto.ModeDefault
	for name, tc := range map[string]struct{ before, after map[string]any }{
		"other words":                  {nil, map[string]any{"prompt": "Rename the sample files and sort them."}},
		"another reason":               {nil, map[string]any{"why": "They asked twice"}},
		"another launcher":             {nil, map[string]any{"launcher": "codex"}},
		"another result to check":      {nil, map[string]any{"done_when": []string{"The sample files are sorted"}}},
		"a narrower permission":        {nil, map[string]any{"permission": proto.ModeDefault}},
		"a narrower one to read with":  {reading, narrower},
		"another work mode":            {map[string]any{"work_mode": "execute"}, map[string]any{"work_mode": "research"}},
		"a higher standard":            {map[string]any{"completion_mode": "landed"}, map[string]any{"completion_mode": "verified"}},
		"a standard where none stood":  {nil, map[string]any{"completion_mode": "verified"}},
		"a last step it did not name":  {nil, map[string]any{"owner_step": "money"}},
		"another time to have it done": {nil, map[string]any{"expect_minutes": 90}},
	} {
		before, after := map[string]any{"todo_id": "todo_a"}, map[string]any{"todo_id": "todo_a"}
		maps.Copy(before, tc.before)
		maps.Copy(after, tc.after)
		tc.before, tc.after = before, after
		fixture := func(t *testing.T) (*db.DB, *startFixture) {
			d, store := openTerminalTestDB(t)
			now := time.Now().UTC()
			mustSeedSetting(t, d.CreateTodo(t.Context(), db.TodoRow{ID: "todo_a", Title: "Tidy the sample files", Origin: "edits1", ItemType: db.ItemTypeTask, CreatedAt: now, UpdatedAt: now}))
			f := newStartFixtureOn(t, store)
			f.hub.setConvItems("edits1", extensionEvent)
			return d, f
		}
		// Without a card before it, this is what is stored.
		alone := func(t *testing.T) (assistant.TaskPlan, string) {
			d, f := fixture(t)
			return storedPlan(t, d, planID.FindString(f.plan("edits1", tc.after)))
		}
		for _, told := range []string{"", ", as the owner says"} {
			t.Run(name+told, func(t *testing.T) {
				want, wantCap := alone(t)
				d, f := fixture(t)
				first := planID.FindString(f.plan("edits1", tc.before))
				starts := func() {
					t.Helper()
					waitWorkspaceCond(t, "the Agent to start", func() bool { return f.hub.cleanupStarts() == 1 })
				}
				if told != "" {
					f.hub.setConvItems("edits1", ownerAsked)
				}
				out := f.plan("edits1", tc.after)
				second := planID.FindString(out)
				if before, _ := storedPlan(t, d, first); before.State != "dismissed" || second == first || !strings.Contains(out, first) {
					t.Fatalf("the card before (%s) is %s, and the receipt says: %s", first, before.State, out)
				}
				if code, _ := resumeHTTPJSON(t, f.s, http.MethodPost, taskPlansPath+first+"/start", nil); code != http.StatusConflict {
					t.Fatalf("the card taken back still starts: %d", code)
				}
				if told == "" {
					if cards := f.waiting(); len(cards) != 1 || cards[0].ID != second || f.hub.pushes.Load() != 2 {
						t.Fatalf("%d cards wait and %d pushes went out, want card %s alone and its push: %s", len(cards), f.hub.pushes.Load(), second, out)
					}
					requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+second+"/start", nil)
				}
				starts()
				got, gotCap := storedPlan(t, d, second)
				a, b := want.Tasks[0], got.Tasks[0]
				if got.State != "started" || len(f.waiting()) != 0 || gotCap != wantCap || a.Prompt != b.Prompt || a.Permission != b.Permission ||
					a.Cwd != b.Cwd || a.Launcher != b.Launcher || a.OwnerStep != b.OwnerStep || !slices.Equal(a.DoneWhen, b.DoneWhen) ||
					a.Brief.WorkModeNow != b.Brief.WorkModeNow || a.Brief.CompletionModeNow != b.Brief.CompletionModeNow {
					t.Fatalf("started %+v (%s, at most %q), want %+v (at most %q)", b, got.State, gotCap, a, wantCap)
				}
			})
		}
	}
}

// Work that has no to-do yet and is different in anything but its reason is other work, however alike the two are: both
// cards stay, and each still starts what it says.
func TestWorkOnlyLikeOtherWorkGetsItsOwnCard(t *testing.T) {
	for name, more := range map[string]map[string]any{
		"title":                {"title": "Tidy the sample files again"},
		"goal":                 {"goal": "Leave no sample file untidy"},
		"words":                {"prompt": "Rename the sample files and sort them."},
		"result to check":      {"done_when": []string{"The sample files are sorted"}},
		"what it must not do":  {"out_of_bounds": []string{"Other folders"}},
		"launcher":             {"launcher": "codex"},
		"permission":           {"permission": proto.ModeDefault},
		"work mode":            {"work_mode": "research"},
		"last step":            {"owner_step": "money"},
		"time to have it done": {"expect_minutes": 90},
		"time, left out":       {"expect_minutes": 0},
	} {
		t.Run("another "+name, func(t *testing.T) {
			_, store := openTerminalTestDB(t)
			f := newStartFixtureOn(t, store)
			f.hub.setConvItems("side1", extensionEvent)
			first := planID.FindString(f.plan("side1", map[string]any{"expect_minutes": 40}))
			task := map[string]any{"expect_minutes": 40}
			maps.Copy(task, more)
			second := planID.FindString(f.plan("side1", task))
			if cards, pushes := f.waiting(), f.hub.pushes.Load(); first == second || len(cards) != 2 || pushes != 2 {
				t.Fatalf("%d cards wait and %d pushes went out, want %s and %s and a push for each", len(cards), pushes, first, second)
			}
			requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+first+"/start", nil)
			waitWorkspaceCond(t, "the first card's Agent to start", func() bool { return f.hub.cleanupStarts() == 1 })
		})
	}
}

// A plan of several tasks takes the place of the card whose work it covers, in whatever order, and of no card that also
// asks for something it leaves out.
func TestAPlanOfSeveralTasksReplacesTheCardItCovers(t *testing.T) {
	_, store := openTerminalTestDB(t)
	f := newStartFixtureOn(t, store)
	f.hub.setConvItems("side1", extensionEvent)
	files := sampleWork(nil)
	notes := sampleWork(map[string]any{"title": "Sort the sample notes", "goal": "Leave the notes sorted", "prompt": "Sort the sample notes."})
	photos := sampleWork(map[string]any{"title": "Name the sample photos", "goal": "Leave the photos named", "prompt": "Name the sample photos."})
	var before []string
	for _, step := range []struct {
		name          string
		tasks         []any
		again         bool
		cards, pushes int
	}{
		{"two tasks", []any{files, notes}, false, 1, 1},
		{"the very same", []any{files, notes}, true, 1, 1},
		{"in another order", []any{notes, files}, false, 1, 2},
		{"with one more", []any{notes, photos, files}, false, 1, 3},
		{"one of them alone", []any{files}, false, 2, 4},
		{"all of them again", []any{notes, photos, files}, true, 1, 4},
	} {
		out, err := runToolJSON(t, f.s, "side1", "task_plan", map[string]any{"tasks": step.tasks})
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		card := planID.FindString(out)
		if slices.Contains(before, card) != step.again {
			t.Fatalf("%s: card %s after %v", step.name, card, before)
		}
		before = append(before, card)
		cards := f.waiting()
		if len(cards) != step.cards || int(f.hub.pushes.Load()) != step.pushes || !slices.ContainsFunc(cards, func(p assistant.TaskPlan) bool { return p.ID == card }) {
			t.Fatalf("%s: %d cards wait and %d pushes went out, want %d and %d, one of them %s", step.name, len(cards), f.hub.pushes.Load(), step.cards, step.pushes, card)
		}
	}
}

// A card goes only when each piece of work on it is asked for again. The same work in another folder is other work, unless
// it is about the same to-do, and one piece never stands for two: the card that stays can still be started.
func TestNoCardGoesForWorkNotAskedAgain(t *testing.T) {
	in := func(folder string, more map[string]any) any {
		task := map[string]any{"cwd": "/code/app/" + folder, "prompt": "Tidy the " + folder + " sample folder."}
		maps.Copy(task, more)
		return sampleWork(task)
	}
	again := map[string]any{"why": "They asked twice"}
	first, second := in("first", nil), in("second", nil)
	for name, tc := range map[string]struct {
		todos    []string
		before   [][]any // one plan each
		now      []any
		replaced int // how many of the cards before go
	}{
		"one of two folders":                    {nil, [][]any{{first, second}}, []any{in("first", again)}, 0},
		"both folders":                          {nil, [][]any{{first, second}}, []any{in("first", again), second}, 1},
		"one folder after the other":            {nil, [][]any{{first}}, []any{second}, 0},
		"one after the other, the first again":  {nil, [][]any{{first}, {second}}, []any{in("first", again)}, 1},
		"one of two alike in one folder":        {nil, [][]any{{first, in("first", map[string]any{"prompt": "Sort it."})}}, []any{in("first", again)}, 0},
		"one of two to-dos":                     {[]string{"todo_a", "todo_b"}, [][]any{{in("first", map[string]any{"todo_id": "todo_a"}), in("first", map[string]any{"todo_id": "todo_b"})}}, []any{in("first", map[string]any{"todo_id": "todo_a", "why": "They asked twice"})}, 0},
		"the same to-do, now in another folder": {[]string{"todo_a"}, [][]any{{in("first", map[string]any{"todo_id": "todo_a"})}}, []any{in("second", map[string]any{"todo_id": "todo_a"})}, 1},
		"a to-do and work that has none yet":    {[]string{"todo_a"}, [][]any{{first}}, []any{in("first", map[string]any{"todo_id": "todo_a"})}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			d, store := openTerminalTestDB(t)
			for _, id := range tc.todos {
				now := time.Now().UTC()
				if err := d.CreateTodo(t.Context(), db.TodoRow{ID: id, Title: "Tidy the sample files", Origin: "side1", ItemType: db.ItemTypeTask, CreatedAt: now, UpdatedAt: now}); err != nil {
					t.Fatal(err)
				}
			}
			f := newStartFixtureOn(t, store)
			f.hub.setConvItems("side1", extensionEvent)
			plan := func(tasks []any) string {
				out, err := runToolJSON(t, f.s, "side1", "task_plan", map[string]any{"tasks": tasks})
				if err != nil || !strings.Contains(out, "needs the user's Start") {
					t.Fatalf("no card waits: %s (%v)", out, err)
				}
				return planID.FindString(out)
			}
			var before []string
			for _, tasks := range tc.before {
				before = append(before, plan(tasks))
			}
			next := plan(tc.now)
			cards := f.waiting()
			if want := len(before) - tc.replaced + 1; len(cards) != want || !slices.ContainsFunc(cards, func(p assistant.TaskPlan) bool { return p.ID == next }) {
				t.Fatalf("%d cards wait, want %d, one of them %s", len(cards), want, next)
			}
			for i, card := range before {
				want := http.StatusOK
				if i < tc.replaced {
					want = http.StatusConflict
				}
				if code, body := resumeHTTPJSON(t, f.s, http.MethodPost, taskPlansPath+card+"/start", nil); code != want {
					t.Fatalf("Start on card %d before answers %d, want %d: %v", i+1, code, want, body)
				}
			}
		})
	}
}

// When two cards wait for the same matter, none is picked for the owner that is not the very same as what they asked for,
// nor one of several that are. What the started work covers closes by itself.
func TestOfTwoWaitingCardsNoneIsGuessed(t *testing.T) {
	covered := func(t *testing.T, d *db.DB, cards ...string) {
		t.Helper()
		for _, card := range cards {
			waitWorkspaceCond(t, card+" to close as covered", func() bool {
				p, _ := storedPlan(t, d, card)
				return p.State == "dismissed" && p.Tasks[0].CoveredBy != nil
			})
		}
	}
	research := map[string]any{"work_mode": "research"}
	for name, second := range map[string]map[string]any{"one is the same": research, "both are the same": nil} {
		t.Run(name, func(t *testing.T) {
			d, store := openTerminalTestDB(t)
			f := newStartFixtureOn(t, store)
			f.hub.setConvItems("side1", extensionEvent)
			first, other := planID.FindString(f.plan("side1", nil)), "plan_00000000000e"
			row, err := d.TaskPlan(t.Context(), first)
			if err != nil {
				t.Fatal(err)
			}
			if second != nil {
				other = planID.FindString(f.plan("side1", second))
			} else { // as two proposals at the same moment, or a hub before this one, leave them
				copied := *row
				copied.ID = other
				if err := d.CreateTaskPlan(t.Context(), copied); err != nil {
					t.Fatal(err)
				}
				if out := f.plan("side1", nil); !strings.Contains(out, first) || !strings.Contains(out, other) || f.hub.pushes.Load() != 1 {
					t.Fatalf("asked again, the receipt does not name both cards that wait: %s", out)
				}
			}
			if cards := f.waiting(); len(cards) != 2 {
				t.Fatalf("%d cards wait, want two", len(cards))
			}
			f.hub.setConvItems("side1", ownerAsked)
			out := f.plan("side1", second)
			waitWorkspaceCond(t, "the Agent to start", func() bool { return f.hub.cleanupStarts() == 1 })
			got := planID.FindString(out)
			if second != nil {
				if got != other {
					t.Fatalf("started %s, want the card that is the same (%s): %s", got, other, out)
				}
				covered(t, d, first)
				return
			}
			if got == first || got == other {
				t.Fatalf("a card was picked for the owner (%s): %s", got, out)
			}
			covered(t, d, first, other)
		})
	}
}

// unreadPlans is a store whose waiting plans cannot be read while fail is set, or that sees them edited right after.
type unreadPlans struct {
	*repositorystore.Store
	fail, edit atomic.Bool
}

func (s *unreadPlans) TaskPlansForAutomaticRelease(ctx context.Context, conversation string) ([]db.TaskPlanRow, error) {
	if s.fail.Load() {
		return nil, errors.New("the sample database is away")
	}
	rows, err := s.Store.TaskPlansForAutomaticRelease(ctx, conversation)
	if s.edit.Load() {
		for _, row := range rows {
			if _, editErr := s.UpdateTaskPlan(ctx, row.ID, row.State, row.State, row.Tasks, time.Now()); editErr != nil {
				return nil, editErr
			}
		}
	}
	return rows, err
}

// A card is replaced or it stays: when any of it fails the owner still has the one card, which still starts, and heard of
// nothing new.
func TestAReplacementThatFailsLeavesTheCard(t *testing.T) {
	refuse := func(when string) string {
		return `CREATE FUNCTION sample_refusal() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'the sample database is away'; END $$;
			CREATE TRIGGER sample_refusal BEFORE ` + when + ` EXECUTE FUNCTION sample_refusal()`
	}
	for name, sql := range map[string]string{
		"the cards cannot be read":      "",
		"the card cannot be taken back": refuse("UPDATE ON task_plans FOR EACH ROW WHEN (NEW.state = 'dismissed')"),
		"the new one cannot be stored":  refuse("INSERT ON task_plans FOR EACH ROW"),
		"the card is edited meanwhile":  "",
	} {
		for who, opening := range map[string]proto.Item{"someone else asks": extensionEvent, "the owner asks": ownerAsked} {
			t.Run(name+", "+who, func(t *testing.T) {
				d, base := openTerminalTestDB(t)
				store := &unreadPlans{Store: base}
				f := newStartFixtureOn(t, store)
				conn, err := pgx.Connect(t.Context(), os.Getenv(dbtest.Env))
				if err != nil {
					t.Fatal(err)
				}
				works := func() {
					if _, err := conn.Exec(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS sample_refusal ON task_plans; DROP FUNCTION IF EXISTS sample_refusal()`); err != nil {
						t.Error(err)
					}
					store.fail.Store(false)
					store.edit.Store(false)
				}
				t.Cleanup(func() { works(); _ = conn.Close(context.Background()) })
				f.hub.setConvItems("side1", extensionEvent)
				first := planID.FindString(f.plan("side1", nil))
				switch {
				case sql != "":
					if _, err := conn.Exec(t.Context(), sql); err != nil {
						t.Fatal(err)
					}
				case strings.Contains(name, "read"):
					store.fail.Store(true)
				default:
					store.edit.Store(true)
				}
				f.hub.setConvItems("side1", opening)
				out, err := runToolJSON(t, f.s, "side1", "task_plan", map[string]any{"tasks": []any{sampleWork(map[string]any{"why": "They asked twice"})}})
				works()
				if err == nil || !strings.Contains(err.Error(), "call again") {
					t.Errorf("the failure is not told: %s (%v)", out, err)
				}
				rows, readErr := d.TaskPlans(t.Context(), "side1")
				if cards := f.waiting(); readErr != nil || len(rows) != 1 || len(cards) != 1 || cards[0].ID != first {
					t.Fatalf("%d plans and %d cards, want the one before alone: %v", len(rows), len(cards), readErr)
				}
				if pushes, starts := f.hub.pushes.Load(), f.hub.cleanupStarts(); pushes != 1 || starts != 0 {
					t.Fatalf("%d pushes and %d starts, want the push of the card before alone", pushes, starts)
				}
				requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+first+"/start", nil)
				waitWorkspaceCond(t, "the card that stayed to start", func() bool { return f.hub.cleanupStarts() == 1 })
			})
		}
	}
}

// Another Agent takes over in the permission it really gets: a wider one the call names is lowered first, and only what
// is left counts against the first Agent's.
func TestTakingOverIsJudgedByWhatIsLeftOfThePermission(t *testing.T) {
	for _, tc := range []struct {
		conversation, asked, want string
	}{
		{"asks1", "auto", proto.ModeDefault}, {"asks1", "acceptEdits", proto.ModeDefault}, {"asks1", proto.ModeBypass, proto.ModeDefault},
		{"asks1", proto.ModeDefault, proto.ModeDefault},
		{"side1", "auto", ""}, {"edits1", "auto", ""}, // still beyond the first Agent's
	} {
		for _, where := range []string{"box guided", "mini guided", "box autonomous"} {
			t.Run(tc.conversation+" asks for "+tc.asked+" on "+where, func(t *testing.T) {
				machine, policy, _ := strings.Cut(where, " ")
				_, store := openTerminalTestDB(t)
				f := newStartFixtureOn(t, store)
				f.restart(store, map[string]any{"orchestration_policy": policy}, nil)
				f.hub.resumeFakeHub.mu.Lock()
				f.hub.devices = append(f.hub.devices, assistant.Device{ID: "mini", Name: "Mini", Home: "/example/home", Online: true, Reachable: true, ClaudeVersion: "2.1.0"})
				f.hub.resumeFakeHub.mu.Unlock()
				f.plan(tc.conversation, map[string]any{"permission": proto.ModeDefault})
				var id string
				waitWorkspaceCond(t, "the first Agent to be linked", func() bool { id = onlyTodoWithAgent(t, f.s); return id != "" })
				finishAgents(f.hub)
				f.hub.resumeFakeHub.mu.Lock()
				for i := range f.hub.resumeFakeHub.sessions["box"] {
					f.hub.resumeFakeHub.sessions["box"][i].PermissionMode = proto.ModeDefault
				}
				f.hub.resumeFakeHub.mu.Unlock()
				raw := sampleWork(map[string]any{"continues": id, "continues_why": "Finish the same work", "machine": machine, "permission": tc.asked, "launcher": "codex"})
				out, err := runToolJSON(t, f.s, tc.conversation, "task_plan", map[string]any{"tasks": []any{raw}})
				if tc.want == "" {
					if err == nil || !strings.Contains(err.Error()+out, "permission_escalation") || f.hub.cleanupStarts() != 1 {
						t.Fatalf("more than the first Agent had was not refused: %s (%v)", out, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("taking over in the conversation's own permission was refused: %v", err)
				}
				waitWorkspaceCond(t, "the next Agent to start", func() bool { return f.hub.cleanupStarts() == 2 })
				f.hub.wsMu.Lock()
				node, _ := f.hub.backendStarts[1]["permission_mode"].(string)
				f.hub.wsMu.Unlock()
				if said := receiptMode.FindStringSubmatch(out); node != tc.want || said == nil || said[1] != node {
					t.Fatalf("the Agent started in %q and the receipt says %q, want %q: %s", node, said, tc.want, out)
				}
				if lowered := strings.Contains(out, "this conversation's own permission ("+node+")"); lowered != (tc.asked != tc.want) {
					t.Fatalf("the receipt says the permission was lowered = %v: %s", lowered, out)
				}
			})
		}
	}
}

// A read-only task's receipt names the mode the node is given, as a writable one's does.
func TestAReadOnlyTasksReceiptNamesItsMode(t *testing.T) {
	for _, launcher := range []string{"claude", "codex"} {
		for _, step := range []string{"", "money"} {
			for _, asked := range []string{"", "auto", proto.ModeBypass} {
				t.Run(launcher+" "+step+" "+asked, func(t *testing.T) {
					f := newStartFixture(t)
					out := f.plan("side1", map[string]any{"readonly": true, "owner_step": step, "permission": asked, "launcher": launcher})
					node, _ := f.started(out)["permission_mode"].(string)
					if said := receiptMode.FindStringSubmatch(out); node == "" || said == nil || said[1] != node {
						t.Fatalf("the Agent started in %q and the receipt says %q: %s", node, said, out)
					}
				})
			}
		}
	}
}

// An ordinary conversation someone outside set off asks before it takes up a to-do that was closed; otherwise it does not.
func TestResumingAClosedTodoFromOutsideAsksTheOwner(t *testing.T) {
	queued := proto.Item{Role: "user", Kind: proto.KindText, Text: "Go on", Queued: true}
	for name, tc := range map[string]struct {
		conversation string
		turn         []proto.Item
		asks         bool
	}{
		"an extension's event":                 {"side0001", []proto.Item{extensionEvent}, true},
		"a watch rule's hit":                   {"side0001", []proto.Item{watchHit()}, true},
		"the owner":                            {"side0001", []proto.Item{ownerAsked}, false},
		"an extension's event, then the owner": {"side0001", []proto.Item{extensionEvent, queued}, false},
		"an extension's event to the lead":     {"lead0001", []proto.Item{extensionEvent}, false},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupClosedTodoOf(t, tc.conversation, proto.StopUnknown, false)
			env.hub.mu.Lock()
			env.hub.turns = map[string][]proto.Item{tc.conversation: tc.turn}
			env.hub.mu.Unlock()
			card := make(chan proto.Interaction, 1)
			if tc.asks {
				go env.hub.answerNextCard(t, env.svc, false, nil, card)
			}
			out, err := runToolJSON(t, env.svc, tc.conversation, "agent_send", map[string]any{"machine": "box", "session_id": "wrk00001",
				"text": "Look at the new files too", "resume": true, "resume_why": "It knows the files", "todo_id": env.todoID})
			if tc.asks {
				if ix := <-card; ix.ToolName != "todo_reopen" || env.hub.startCount() != 0 {
					t.Fatalf("the card is for %q and %d Agents started: %s (%v)", ix.ToolName, env.hub.startCount(), out, err)
				}
				return
			}
			if err != nil || len(env.hub.ixCh) != 0 || env.hub.startCount() != 1 {
				t.Fatalf("resuming put up %d cards and started %d Agents: %s (%v)", len(env.hub.ixCh), env.hub.startCount(), out, err)
			}
		})
	}
}
