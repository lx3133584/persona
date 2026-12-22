package assistantwire

import (
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

func init() {
	Routes = append(Routes, "PUT /api/v1/assistant/directions/{id}/auto-review-policy")
}

// AutoReviewPolicy controls how automatic independent code review runs for tasks in a direction.
// Empty ("") inherits the global opt-in configuration (review.code / agents.review).
type AutoReviewPolicy string

const (
	AutoReviewPolicyInherit      AutoReviewPolicy = ""
	AutoReviewPolicyOff          AutoReviewPolicy = "off"
	AutoReviewPolicyOnDemand     AutoReviewPolicy = "on_demand"
	AutoReviewPolicyBeforeLeader AutoReviewPolicy = "before_leader"
)

// Valid reports whether p is a recognized direction auto-review policy value.
func (p AutoReviewPolicy) Valid() bool {
	switch p {
	case AutoReviewPolicyInherit, AutoReviewPolicyOff, AutoReviewPolicyOnDemand, AutoReviewPolicyBeforeLeader:
		return true
	default:
		return false
	}
}

// AutoReviewEnabledKey is the owner's one main switch of automatic code review. It is above every direction's
// auto_review_policy and apart from the reviewer's model (model_config.review.code, agents.review).
const AutoReviewEnabledKey = "assistant.auto_review_enabled"

// AutoReviewEffective is what the main switch of automatic code review comes to for a direction that inherits it.
type AutoReviewEffective string

const (
	AutoReviewEffectiveOn         AutoReviewEffective = "on"
	AutoReviewEffectiveOff        AutoReviewEffective = "off"         // the main switch is off
	AutoReviewEffectiveNoReviewer AutoReviewEffective = "no_reviewer" // the switch is on, no reviewer is configured
)

// AutoReviewSwitchStatus is what persona_settings answers for assistant.auto_review_enabled.
type AutoReviewSwitchStatus struct {
	Enabled   bool                      `json:"enabled"`
	Saved     bool                      `json:"saved"` // false: never set, so the default (on)
	Effective AutoReviewEffective       `json:"effective"`
	Reviewer  *AutoReviewSwitchReviewer `json:"reviewer,omitempty"` // the configured reviewer, kept while the switch is off
	Note      string                    `json:"note"`
}

// AutoReviewSwitchReviewer names the configured reviewer and the setting it comes from.
type AutoReviewSwitchReviewer struct {
	Launcher string `json:"launcher"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Source   string `json:"source"` // model_config.review.code or agents.review
}

// AutoReviewOutcome records the explicit final disposition of an automatic review run (including fail-open paths).
type AutoReviewOutcome string

const (
	AutoReviewOutcomeClean             AutoReviewOutcome = "clean"
	AutoReviewOutcomeBlocking          AutoReviewOutcome = "blocking"
	AutoReviewOutcomeReworkCapReached  AutoReviewOutcome = "rework_cap_reached"
	AutoReviewOutcomeTimedOut          AutoReviewOutcome = "timed_out"
	AutoReviewOutcomeBudgetExceeded    AutoReviewOutcome = "budget_exceeded"
	AutoReviewOutcomePermissionBlocked AutoReviewOutcome = "permission_blocked"
	AutoReviewOutcomeUnavailable       AutoReviewOutcome = "unavailable"
	AutoReviewOutcomeSkipped           AutoReviewOutcome = "skipped"
	AutoReviewOutcomeFailed            AutoReviewOutcome = "failed"
	AutoReviewOutcomeCancelled         AutoReviewOutcome = "cancelled"
)

// AutoReviewRunState mirrors the persisted AutoReview.State lifecycle values.
type AutoReviewRunState string

const (
	AutoReviewRunStateRunning   AutoReviewRunState = "running"
	AutoReviewRunStateClean     AutoReviewRunState = "clean"
	AutoReviewRunStateBlocking  AutoReviewRunState = "blocking"
	AutoReviewRunStateSkipped   AutoReviewRunState = "skipped"
	AutoReviewRunStateFailed    AutoReviewRunState = "failed"
	AutoReviewRunStateCancelled AutoReviewRunState = "cancelled"
)

// CodeReviewCloseAction records which node RPC tears down a shared reviewer session.
type CodeReviewCloseAction string

const (
	CodeReviewCloseSessionClose CodeReviewCloseAction = "session.close"
	CodeReviewCloseSessionStop  CodeReviewCloseAction = "session.stop"
)

// CodeReviewBudgetBreach classifies which hard execution budget a reviewer exceeded.
type CodeReviewBudgetBreach string

const (
	BudgetBreachNone      CodeReviewBudgetBreach = ""
	BudgetBreachDuration  CodeReviewBudgetBreach = "duration"
	BudgetBreachTurns     CodeReviewBudgetBreach = "turns"
	BudgetBreachToolCalls CodeReviewBudgetBreach = "tool_calls"
)

// AutoReviewTarget is the resolved automated reviewer configuration and permission mode.
type AutoReviewTarget struct {
	Launcher         string
	Model            string
	Effort           string
	Permission       string
	Configured       bool
	FromReviewCode   bool
	LegacyPermission bool
}

// CodeReviewKey uniquely identifies one in-flight review across #2173 auto-review and #1808 session review.
type CodeReviewKey struct {
	MachineID  wireids.MachineID
	RepoRoot   string
	BaseSHA    string
	HeadSHA    string
	DiffDigest string
	Launcher   string
	Model      string
	Effort     string
	Permission string
	InPlace    bool
}

// ReviewRepoCandidate is a directory that may hold a repository a task changed: one bound to the task, or a child directory of
// its non-Git working directory.
type ReviewRepoCandidate struct {
	Path, RealPath                 string
	Bound, AliasMatch, UnderParent bool
}

// ProbedReviewRepo is a candidate that is a Git repository of the task's, with its change.
type ProbedReviewRepo struct {
	Root              string
	Rev               *proto.GitReview
	Scope             string
	Bound, AliasMatch bool
}

// ReviewProbeBatch is what probing the candidates found: the repositories with a change, how many repositories there were at all, and
// whether a candidate was left out as a main checkout, as one that could not be verified, or for an error (the first).
type ReviewProbeBatch struct {
	Changed                  []ProbedReviewRepo
	GitCount                 int
	MainCheckout, Unverified bool
	FirstErr                 error
}

// CodeReviewStartInfo holds the physical resources created by a Singleflight leader (or its start failure).
type CodeReviewStartInfo struct {
	MachineID         wireids.MachineID
	ReviewerSessionID wireids.SessionID
	Worktree          string
	Launcher          string
	Model             string
	Effort            string
	CloseAction       CodeReviewCloseAction
	FailureText       string
	Outcome           AutoReviewOutcome
}

// CodeReviewResult carries the shared terminal result of a deduplicated code review flight.
type CodeReviewResult struct {
	Reply       string
	FailureText string
	Cancelled   string
	Skipped     bool
	Outcome     AutoReviewOutcome
	Turns       int
	ToolCalls   int
	Model       string `json:"model,omitempty"`
}

// CodeReviewBudgetLimits bounds one independent reviewer execution.
type CodeReviewBudgetLimits struct {
	MaxDuration  time.Duration
	MaxTurns     int
	MaxToolCalls int
}

// CodeReviewBudgetUsage tracks cumulative transcript turn and tool-call counts for a reviewer session.
type CodeReviewBudgetUsage struct {
	Turns     int
	ToolCalls int
	LastSeq   int
}

// DirectionAutoReviewPolicyRequest is PUT /api/v1/assistant/directions/{id}/auto-review-policy's request body.
type DirectionAutoReviewPolicyRequest struct {
	AutoReviewPolicy AutoReviewPolicy `json:"auto_review_policy"`
}

// DirectionAutoReviewPolicyResponse is PUT /api/v1/assistant/directions/{id}/auto-review-policy's response body.
type DirectionAutoReviewPolicyResponse struct {
	AutoReviewPolicy AutoReviewPolicy `json:"auto_review_policy"`
}

// AutoReviewViewInput carries read-only observability facts into codereview text formatters.
type AutoReviewViewInput struct {
	TodoID           wireids.TodoID
	RunState         AutoReviewRunState
	Outcome          AutoReviewOutcome
	Launcher         string
	Model            string
	WorkerLauncher   string
	WorkerModel      string
	SameModelWarning bool
	StartedAt        time.Time
	DeadlineAt       time.Time
	Now              time.Time
	Count            int
	Blocking         int
	ReworkRound      int
	Turns            int
	ToolCalls        int
	FailureText      string
	DedupJoined      bool
}

// SessionReviewRequest is POST /api/v1/sessions/{mid}/{sid}/review's optional request body.
// Both provider ("launcher.<name>") and launcher ("<name>") are accepted; when both are sent they must name the same
// launcher. An empty body keeps the default resolution order (review.code model-config, then the source session's launcher).
type SessionReviewRequest struct {
	Provider string `json:"provider,omitempty"`
	Launcher string `json:"launcher,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
}

// SessionReviewOption is one read-only-capable reviewer launcher offered for a session's explicit review menu.
type SessionReviewOption struct {
	Launcher string `json:"launcher"`
	Label    string `json:"label"`
	Agent    string `json:"agent,omitempty"`
}

// SessionReviewStartResponse is POST /api/v1/sessions/{mid}/{sid}/review's response.
type SessionReviewStartResponse struct {
	Running           bool              `json:"running"`
	ReviewerSessionID wireids.SessionID `json:"reviewer_session_id"`
	StartedAt         string            `json:"started_at"`
}

// SessionReviewStateResponse is GET /api/v1/sessions/{mid}/{sid}/review's response.
type SessionReviewStateResponse struct {
	Running         bool                  `json:"running"`
	HasChanges      bool                  `json:"has_changes"`
	NotGitRepo      bool                  `json:"not_git_repo,omitempty"`
	StartedAt       string                `json:"started_at"`
	DefaultLauncher string                `json:"default_launcher,omitempty"`
	DefaultModel    string                `json:"default_model,omitempty"`
	DefaultEffort   string                `json:"default_effort,omitempty"`
	Reviewers       []SessionReviewOption `json:"reviewers,omitempty"`
}

// SessionReviewTarget is the resolved launcher, model, and effort for one explicit session review.
type SessionReviewTarget struct {
	Launcher string
	Model    string
	Effort   string
}

// SessionReviewCardInput carries one finished explicit review's display facts into codereview.BuildInteraction.
type SessionReviewCardInput struct {
	ID                wireids.InteractionID
	MachineID         wireids.MachineID
	SessionID         wireids.SessionID
	ReviewerSessionID wireids.SessionID
	SessionTitle      string
	Cwd               string
	Launcher          string
	Model             string
	Language          string
	Findings          string
	FindingsCount     *int
	BlockingCount     *int
	CreatedAt         time.Time
}
