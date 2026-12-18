package wire

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestSyncEnumStrings(t *testing.T) {
	checkEnum(t, []ReviewState{ReviewApproved, ReviewChangesRequested, ReviewCommented, ReviewDismissed, ReviewPending}, `["APPROVED","CHANGES_REQUESTED","COMMENTED","DISMISSED","PENDING"]`)
	checkEnum(t, []CheckStatus{CheckQueued, CheckRunning, CheckCompleted, CheckWaiting, CheckRequested, CheckPending},
		`["queued","in_progress","completed","waiting","requested","pending"]`)
	checkEnum(t, []CommitState{CommitPending, CommitSuccess, CommitFailure, CommitError}, `["pending","success","failure","error"]`)
	checkEnum(t, []ThreadState{ThreadOpen, ThreadClosed, ThreadMerged}, `["open","closed","merged"]`)
}

func checkEnum[T interface {
	~string
	Valid() bool
}](t *testing.T, values []T, want string) {
	t.Helper()
	for _, v := range values {
		if !v.Valid() {
			t.Fatalf("%T rejected %q", v, v)
		}
	}
	if T("").Valid() || T("unknown").Valid() {
		t.Fatalf("%T accepts an unknown value", values[0])
	}
	if b, err := json.Marshal(values); err != nil || string(b) != want {
		t.Fatalf("encoded %s, want %s, error %v", b, want, err)
	}
	var got []T
	if err := json.Unmarshal([]byte(want), &got); err != nil || !slices.Equal(got, values) {
		t.Fatalf("decoded %v, want %v, error %v", got, values, err)
	}
}
