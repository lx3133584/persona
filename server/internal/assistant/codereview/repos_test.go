package codereview_test

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/assistant/codereview"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestRepoHelpersAndCoordinator(t *testing.T) {
	if got := codereview.NodeParentAndBase(`C:\service-a`); got != "service-a" {
		t.Fatalf("Windows drive root leaked into label: %q", got)
	}
	if got := codereview.NodeParentAndBase(`C:\work\service-a`); got != "work/service-a" {
		t.Fatalf("Windows parent/base = %q, want work/service-a", got)
	}
	longName := strings.Repeat("a", 100)
	labels := codereview.RepoLabels([]string{"/ws/" + longName})
	if utf8.RuneCountInString(labels[0]) > codereview.MaxRepoLabelRunes {
		t.Fatalf("label exceeded cap: %d > %d", utf8.RuneCountInString(labels[0]), codereview.MaxRepoLabelRunes)
	}
	hugeOthers := make([]string, 20)
	for i := range hugeOthers {
		hugeOthers[i] = strings.Repeat("r", 100)
	}
	gotFindings := codereview.AppendOtherReposNote("P1 core/handler.go:42 important finding", hugeOthers)
	if !strings.Contains(gotFindings, "P1 core/handler.go:42 important finding") {
		t.Fatalf("AppendOtherReposNote wiped findings: %q", gotFindings)
	}

	coord := codereview.NewCoordinator()
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	if d := coord.NoteBlocked("rv_1", "s1", t0); d != 0 {
		t.Fatalf("first NoteBlocked = %s, want 0", d)
	}
	if d := coord.NoteBlocked("rv_1", "s1", t0.Add(80*time.Second)); d != 80*time.Second {
		t.Fatalf("second NoteBlocked = %s, want 80s", d)
	}
	if coord.ClearBlockedAndCheckCleaned("rv_1", "k1") {
		t.Fatalf("k1 should not be marked cleaned yet")
	}
	coord.MarkCleaned("k1")
	if !coord.ClearBlockedAndCheckCleaned("rv_1", "k1") {
		t.Fatalf("k1 should be marked cleaned")
	}
	if !codereview.IsAutoDegradedEmptyStall(proto.Session{AutoDegraded: true, Status: proto.StatusIdle}) {
		t.Fatalf("expected auto-degraded idle session to report empty stall")
	}
}

func TestMatchReviewDirOccupancyWithFilter(t *testing.T) {
	key := func(p string) string { return strings.TrimRight(p, "/") }
	worker := proto.Session{SessionID: "w1", Worktree: "/code/app", Cwd: "/code/app", Status: proto.StatusIdle}
	worker.SetCurrentGitPlace("/wt/app/feat", "/wt/app/feat", "fix/feat")
	reviewer := proto.Session{SessionID: "rev1", Worktree: "/wt/app/feat", Cwd: "/wt/app/feat", Status: proto.StatusIdle}
	peerCurrent := proto.Session{SessionID: "p1", Worktree: "/code/app", Cwd: "/code/app", Status: proto.StatusWorking}
	peerCurrent.SetCurrentGitPlace("/wt/app/feat/sub", "/wt/app/feat", "fix/feat")

	// Ignoring the hidden reviewer session must allow the worker's tree to remain unoccupied.
	_, _, occ := codereview.MatchReviewDirOccupancyWithFilter(worker, "/wt/app/feat", "", []proto.Session{worker, reviewer}, key, func(other proto.Session) bool {
		return other.SessionID == "rev1"
	})
	if occ {
		t.Fatalf("expected ignored reviewer session not to trigger occupancy")
	}

	// A peer that started in main checkout but moved into the same linked worktree via CurrentGitPlace MUST trigger occupancy.
	_, _, occ = codereview.MatchReviewDirOccupancyWithFilter(worker, "/wt/app/feat", "", []proto.Session{worker, reviewer, peerCurrent}, key, func(other proto.Session) bool {
		return other.SessionID == "rev1"
	})
	if !occ {
		t.Fatalf("expected peer whose CurrentGitPlace is in /wt/app/feat to trigger occupancy")
	}
}
