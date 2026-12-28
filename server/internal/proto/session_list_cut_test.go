package proto

import (
	"strings"
	"testing"
)

func TestLegacyListCutDoesNotMutateSharedPointers(t *testing.T) {
	long200 := strings.Repeat("a", 200)
	long260 := strings.Repeat("t", 260)
	long150 := strings.Repeat("r", 150)

	origCloseout := &Closeout{
		Status:  "waiting",
		Waiting: long200,
		Missing: long200,
	}
	origWork := &WorkState{
		Phase:    "running",
		Line:     long200,
		Wait:     long200,
		Then:     long200,
		Closeout: origCloseout,
	}
	origTodo := &TodoRef{ID: "todo-1", Title: long260}
	origGoal := &GoalInfo{Objective: long200, Reason: long200}
	origLoop := &LoopInfo{Prompt: "keep this loop prompt", Reason: long150}

	orig := Session{
		MachineID: "m1",
		SessionID: "s1",
		Status:    StatusWorking,
		State:     StateWorking,
		Work:      origWork,
		Todo:      origTodo,
		Goal:      origGoal,
		Loop:      origLoop,
	}

	// Run concurrently under -race to verify retained pointers are never mutated in place.
	const workers = 4
	errs := make(chan string, workers)
	for range workers {
		go func() {
			cut := orig
			cut.CutLegacyList()
			switch {
			case cut.Work == nil || len(cut.Work.Line) != 180 || len(cut.Work.Wait) != 180 || len(cut.Work.Then) != 180:
				errs <- "Work fields were not bounded"
			case cut.Work.Closeout == nil || len(cut.Work.Closeout.Waiting) != 180 || len(cut.Work.Closeout.Missing) != 180:
				errs <- "Work.Closeout fields were not bounded"
			case cut.Todo == nil || len(cut.Todo.Title) != 256:
				errs <- "Todo.Title was not bounded"
			case cut.Goal == nil || len(cut.Goal.Objective) != 180 || len(cut.Goal.Reason) != 180:
				errs <- "Goal fields were not bounded"
			case cut.Loop == nil || cut.Loop.Prompt != "" || len(cut.Loop.Reason) != 120:
				errs <- "Loop fields were not bounded"
			default:
				errs <- ""
			}
		}()
	}
	for range workers {
		if msg := <-errs; msg != "" {
			t.Fatal(msg)
		}
	}

	if origWork.Line != long200 || origWork.Wait != long200 || origWork.Then != long200 {
		t.Fatalf("legacyListCut mutated original WorkState: %+v", origWork)
	}
	if origCloseout.Waiting != long200 || origCloseout.Missing != long200 {
		t.Fatalf("legacyListCut mutated original Closeout: %+v", origCloseout)
	}
	if origTodo.Title != long260 {
		t.Fatalf("legacyListCut mutated original TodoRef: %+v", origTodo)
	}
	if origGoal.Objective != long200 || origGoal.Reason != long200 {
		t.Fatalf("legacyListCut mutated original GoalInfo: %+v", origGoal)
	}
	if origLoop.Prompt != "keep this loop prompt" || origLoop.Reason != long150 {
		t.Fatalf("legacyListCut mutated original LoopInfo: %+v", origLoop)
	}
}

func TestLegacyListCutDoesNotMutateShortLoopPrompt(t *testing.T) {
	origLoop := &LoopInfo{Prompt: "short prompt", Reason: "short reason"}
	orig := Session{MachineID: "m1", SessionID: "s1", Loop: origLoop}

	cut := orig
	cut.CutLegacyList()
	if cut.Loop == nil || cut.Loop.Prompt != "" || cut.Loop.Reason != "short reason" {
		t.Fatalf("cut.Loop = %+v, want empty Prompt and preserved Reason", cut.Loop)
	}
	if origLoop.Prompt != "short prompt" {
		t.Fatalf("legacyListCut cleared original LoopInfo.Prompt: %q", origLoop.Prompt)
	}
}

func TestLegacyListCutCloseoutOnlyChangeDoesNotMutateWork(t *testing.T) {
	long200 := strings.Repeat("c", 200)
	origCloseout := &Closeout{Status: "waiting", Waiting: long200, Missing: "ok"}
	origWork := &WorkState{Phase: "running", Line: "short", Closeout: origCloseout}
	origHierarchy := &SessionHierarchy{QueuedUnconfirmed: []int{0}, OutputTokens: 42}
	orig := Session{
		MachineID:     "m1",
		SessionID:     "s1",
		Work:          origWork,
		Queued:        []string{"queued", "relayed"},
		QueuedRelayed: 1,
		Hierarchy:     origHierarchy,
	}

	cut := orig
	cut.CutLegacyList()
	if cut.Work == origWork {
		t.Fatalf("legacyListCut reused origWork pointer when Closeout changed")
	}
	if cut.Work.Closeout == origCloseout || len(cut.Work.Closeout.Waiting) != 180 {
		t.Fatalf("cut.Work.Closeout = %+v", cut.Work.Closeout)
	}
	if origWork.Closeout != origCloseout || origCloseout.Waiting != long200 {
		t.Fatalf("legacyListCut mutated origWork/origCloseout")
	}
	if len(cut.Queued) != 0 || cut.QueuedRelayed != 0 {
		t.Fatalf("cut kept queued fields: queued=%v relayed=%d", cut.Queued, cut.QueuedRelayed)
	}
	if cut.Hierarchy == origHierarchy || cut.Hierarchy == nil || len(cut.Hierarchy.QueuedUnconfirmed) != 0 || cut.Hierarchy.OutputTokens != 42 {
		t.Fatalf("cut.Hierarchy = %+v, want COW copy with empty QueuedUnconfirmed and OutputTokens=42", cut.Hierarchy)
	}
	if len(origHierarchy.QueuedUnconfirmed) != 1 || origHierarchy.QueuedUnconfirmed[0] != 0 || orig.QueuedRelayed != 1 || len(orig.Queued) != 2 {
		t.Fatalf("legacyListCut mutated original queued or Hierarchy fields")
	}

	// Fast path: when all fields are already within bounds (and Loop.Prompt is empty), pointers are reused without allocating.
	boundedCloseout := &Closeout{Status: "done", Waiting: "ok", Missing: ""}
	boundedWork := &WorkState{Phase: "idle", Line: strings.Repeat("界", 180), Closeout: boundedCloseout}
	boundedTodo := &TodoRef{ID: "t1", Title: "ok"}
	boundedGoal := &GoalInfo{Objective: "ok", Reason: "ok"}
	boundedLoop := &LoopInfo{Prompt: "", Reason: "ok"}
	boundedHierarchy := &SessionHierarchy{OutputTokens: 7}
	bounded := Session{MachineID: "m1", SessionID: "s2", Work: boundedWork, Todo: boundedTodo, Goal: boundedGoal, Loop: boundedLoop, Hierarchy: boundedHierarchy}
	cutBounded := bounded
	cutBounded.CutLegacyList()
	if cutBounded.Work != boundedWork || cutBounded.Work.Closeout != boundedCloseout ||
		cutBounded.Todo != boundedTodo || cutBounded.Goal != boundedGoal || cutBounded.Loop != boundedLoop || cutBounded.Hierarchy != boundedHierarchy {
		t.Fatalf("legacyListCut unexpectedly allocated on already-bounded session")
	}
}
