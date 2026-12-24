package schedule

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/proto"
)

// A conversation that is not the owner's and changes a task of the owner's takes it over: the task is noted not the
// owner's and lets go of the owner's conversations its runs went on in (the one that scheduled it, its own), so no
// later run goes on in them, not after an edit that reads the latest runtime state, nor after a run that started
// before the change adopts its conversation. The owner's changes, and a noted task's own, keep them.
func TestTaskTakenOverLetsGoOfTheOwnersConversations(t *testing.T) {
	notOwner := requestrole.WithNotOwner(context.Background(), true)
	at := time.Now().UTC().Add(time.Hour)
	owners := Task{ID: "fu_owner", Title: "Check the build", Prompt: "Check the build.", Repeat: RepeatOnce, At: at, Enabled: true,
		MachineID: "server", SessionID: "owner-chat", RunMachineID: "server", RunSessionID: "owner-run", RunLauncher: "claude",
		RunExecution: &TaskExecution{MachineID: "server", Launcher: "claude"}}

	kept := owners
	kept.markNotOwner(context.Background())
	if kept.Visitor || kept.SessionID != "owner-chat" || kept.RunSessionID != "owner-run" || kept.RunExecution == nil {
		t.Fatalf("the owner's change let go of its conversations: %+v", kept)
	}
	taken := owners
	taken.markNotOwner(notOwner)
	if !taken.Visitor || taken.SessionID != "" || taken.RunMachineID != "" || taken.RunSessionID != "" || taken.RunLauncher != "" ||
		taken.RunExecution != nil || taken.MachineID != "server" {
		t.Fatalf("a task taken over keeps the owner's conversations: %+v", taken)
	}
	if sameTaskDefinition(owners, taken) {
		t.Fatal("a task taken over reads as unchanged")
	}
	visitors := owners
	visitors.Visitor = true
	again := visitors
	again.markNotOwner(notOwner)
	if again.SessionID != "owner-chat" || again.RunSessionID != "owner-run" {
		t.Fatalf("a noted task's own change let go of its conversations: %+v", again)
	}

	// A run recorded while the edit was checked: the owner's edit takes its conversation, the take-over does not.
	current := owners
	current.RunSessionID, current.LastRun = "owner-run-2", time.Now().UTC()
	edited := owners
	edited.Title = "Check the build again"
	if err := MergeTaskEditRuntime(&edited, owners, current); err != nil || edited.RunSessionID != "owner-run-2" {
		t.Fatalf("the owner's edit lost the latest conversation: %+v %v", edited, err)
	}
	edited = taken
	if err := MergeTaskEditRuntime(&edited, owners, current); err != nil || edited.RunSessionID != "" || edited.RunExecution != nil ||
		!edited.LastRun.Equal(current.LastRun) {
		t.Fatalf("an edit taking the task over took back the owner's conversation: %+v %v", edited, err)
	}

	// A run of the owner's task that started before the take-over adopts no conversation into it; a run of the noted
	// task does.
	s, _, _ := skipFixture(t, taken)
	s.AdoptConversation(taken.ID, false, "server", "owner-new", "claude")
	if got, _ := taskByID(s, taken.ID); got.RunSessionID != "" {
		t.Fatalf("a run started for the owner was adopted into a task taken over: %+v", got)
	}
	s.AdoptConversation(taken.ID, true, "server", "visitor-new", "claude")
	if got, _ := taskByID(s, taken.ID); got.RunSessionID != "visitor-new" {
		t.Fatalf("a noted task's run was not adopted: %+v", got)
	}
}

// A task taken over runs no wider than the owner had its runs go: the mode they picked in the conversation it lets go of
// stays with it.
func TestTaskTakenOverKeepsTheOwnersPick(t *testing.T) {
	_, h := newFallbackHarness(t, true, context.Background())
	c := NewWithFeatures(pickedFallbackHost{h, pickedStore{h.Store(), "owner-run", proto.ModePlan}}, nil, nil, h.PushRoutine)
	c.FollowPicksOn(ownPhone{})
	for _, notOwner := range []bool{false, true} {
		task := Task{ID: "rt_owner", RunMachineID: "mac", RunSessionID: "owner-run"}
		if err := c.letGo(requestrole.WithNotOwner(context.Background(), notOwner), &task); err != nil {
			t.Fatal(err)
		}
		if let := task.RunSessionID == ""; let != notOwner {
			t.Fatalf("not the owner's: %t, let go: %t", notOwner, let)
		}
		if picked, err := c.pickedMode(context.Background(), task); err != nil || picked != proto.ModePlan {
			t.Fatalf("not the owner's: %t: the next run follows %q (%v), want the owner's pick", notOwner, picked, err)
		}
	}
}
