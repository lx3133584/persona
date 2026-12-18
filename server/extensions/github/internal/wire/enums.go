package wire

// ThreadState is shared by archived chats, their checkpoints and Inbox rows.
// CI notifications have no issue or pull request state.
type ThreadState string

const (
	ThreadOpen   ThreadState = "open"
	ThreadClosed ThreadState = "closed"
	ThreadMerged ThreadState = "merged"
)

func (s ThreadState) Valid() bool {
	return s == ThreadOpen || s == ThreadClosed || s == ThreadMerged
}

// ReviewState is the state returned by the pull request reviews endpoint.
type ReviewState string

const (
	ReviewApproved         ReviewState = "APPROVED"
	ReviewChangesRequested ReviewState = "CHANGES_REQUESTED"
	ReviewCommented        ReviewState = "COMMENTED"
	ReviewDismissed        ReviewState = "DISMISSED"
	ReviewPending          ReviewState = "PENDING"
)

func (s ReviewState) Valid() bool {
	switch s {
	case ReviewApproved, ReviewChangesRequested, ReviewCommented, ReviewDismissed, ReviewPending:
		return true
	}
	return false
}
