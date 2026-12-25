package cardanswer

import (
	"errors"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// ErrInvalidQuestionCancel means an unsupported or mixed cancellation.
var ErrInvalidQuestionCancel = errors.New("cancellation requires a supported question and no answer or other action")

// EndedBy is who or what ended a card, as far as its history's status and the answer kept on it tell: someone who
// answered for the user (AnsweredBy), a kept "Always allow", its time running out, its asker going away, or a newer
// card. "" when they do not tell (an answer whose route does not say it came from a device).
func EndedBy(status string, r *proto.Resolution) string {
	if r != nil {
		switch {
		case r.AnsweredBy != "":
			return r.AnsweredBy
		case r.Remembered:
			return db.EndedByRemembered
		case r.Dismiss && (r.Reason == proto.DismissedCleared || r.Reason == "replaced"):
			return db.EndedByCleared
		case r.Dismiss && r.Reason == proto.DismissedWithdrawn:
			return db.EndedByWithdrawn
		case r.Dismiss && r.Reason == proto.DismissedExpired:
			return db.EndedByExpired
		}
	}
	return endedByStatus(status)
}

// ByOwner reports whether answer r to a permission card is what the owner themselves pressed on it: not a rule they keep, not
// what somebody or something answered for them (endedBy, EndedBy), and not a card that ended otherwise.
func ByOwner(r proto.Resolution, endedBy string) bool {
	return (r.UserAllowed() || r.UserDenied()) && !r.Remembered && endedBy != db.EndedByExtension
}

// endedByStatus is who or what ended a card nobody answered, by its history's status: its time ran out (expired), or
// its asker went away (cancelled). "" for any other status.
func endedByStatus(status string) string {
	switch status {
	case "expired":
		return db.EndedByExpired
	case "cancelled":
		return db.EndedByWithdrawn
	}
	return ""
}

// EndStatus is how an answer ends its card in the history.
func EndStatus(r proto.Resolution) string {
	switch {
	case r.Cancel, r.Dismiss && r.Reason == proto.DismissedWithdrawn: // its asker took it back: nobody dismissed it
		return "cancelled"
	case r.Dismiss:
		return "dismissed"
	}
	return "resolved"
}

var ErrMissingAllow = errors.New("permission resolution requires allow")
var ErrMissingApprove = errors.New("plan resolution requires approve")

// ValidateDecision requires the fields declared by the card and accepts only an isolated supported cancellation.
func ValidateDecision(ix proto.Interaction, r proto.Resolution) error {
	if r.Cancel && (!ix.CanCancel || ix.Kind != proto.IxQuestion || !r.IsQuestionCancel()) {
		return ErrInvalidQuestionCancel
	}
	if r.Dismiss {
		return nil
	}
	switch {
	case ix.Kind == proto.IxPermission && r.Allow == nil:
		return ErrMissingAllow
	case ix.Kind == proto.IxPlan && r.Approve == nil:
		return ErrMissingApprove
	}
	return nil
}
