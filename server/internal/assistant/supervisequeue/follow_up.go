package supervisequeue

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// A follow-up reminds a supervisor of an Agent that stopped and waits for it. Its key names the Agent's assignment and, when
// the Agent asks something, the question.

// FollowUpAfter is how long an Agent has stopped when its supervisor is reminded of it.
const FollowUpAfter = 15 * time.Minute

// followUpQuestion parts the assignment and the question, in a key and in its fingerprint.
const followUpQuestion = "?"

// FollowUpKey is the key of a follow-up of session, at work since assigned. asks: its last words are a question.
func FollowUpKey(session string, assigned time.Time, words string, asks bool) string {
	key := "supervisor-follow-up:" + session + "@" + assigned.UTC().Format(time.RFC3339Nano)
	if asks {
		sum := sha256.Sum256([]byte(strings.Join(strings.Fields(words), " ")))
		key += followUpQuestion + hex.EncodeToString(sum[:8])
	}
	return key
}

// FollowUpHash is the fingerprint of follow-up key. Each worker's assignment is new custody, even when its question has exactly
// the same wording, and each question of an assignment is news.
func FollowUpHash(key string) string {
	assignment, question, asks := strings.Cut(key, followUpQuestion)
	sum := sha256.Sum256([]byte(assignment))
	hash := hex.EncodeToString(sum[:])
	if asks {
		hash += followUpQuestion + question
	}
	return hash
}

// FollowUpTold reports whether follow-up key, due at due, is no news after the last one of its worker, which had fingerprint seen
// and was told at seenAt. An assignment has one that is no question, a fingerprint of an older version names no question, and a
// later question can have been told with the stop itself (stopTold; zero: it was not).
func FollowUpTold(key string, due time.Time, seen string, seenAt, stopTold time.Time) bool {
	assignment, _, asks := strings.Cut(FollowUpHash(key), followUpQuestion)
	switch {
	case !strings.HasPrefix(seen, assignment):
		return false
	case !asks, seen == assignment && !seenAt.Before(due):
		return true
	}
	return !stopTold.IsZero() && !stopTold.Before(due.Add(-FollowUpAfter))
}
