package limitwait

import (
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// A session fetched from its node keeps the recovery time the node reported with a transient error, which a failed
// scheduled run is retried at (#34892); session lists (DecorateLimit) still drop it, and a usage limit is decorated
// the same either way.
func TestDecorateFetchedKeepsNodeRecoveryOnOtherKinds(t *testing.T) {
	updated := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	recovery := updated.Add(30 * time.Minute)

	transient := proto.Session{TurnError: "API Error: 503 service unavailable", TurnErrorKind: proto.TurnErrorTransient,
		TurnErrorResetsAt: &recovery, TurnErrorResumes: true, TurnErrorAfterWork: true, UpdatedAt: updated}
	fetched := transient
	DecorateFetched(&fetched)
	if fetched.TurnErrorKind != proto.TurnErrorTransient || fetched.TurnErrorResetsAt == nil ||
		!fetched.TurnErrorResetsAt.Equal(recovery) || !fetched.TurnErrorResumes || !fetched.TurnErrorAfterWork {
		t.Fatalf("fetched transient row lost what the node reported: %+v", fetched)
	}
	listed := transient
	DecorateLimit(&listed)
	if listed.TurnErrorResetsAt != nil || listed.TurnErrorResumes || listed.TurnErrorAfterWork {
		t.Fatalf("listed transient row kept usage-limit metadata: %+v", listed)
	}

	reset := updated.Add(2 * time.Hour)
	for name, row := range map[string]proto.Session{
		"unclassified quota text": {TurnError: "API Error: Request rejected (429) · upstream account quota usage limit has been reached; " +
			"an account becomes available again at " + reset.Format("2006-01-02 15:04") + " UTC (in 2h)", UpdatedAt: updated},
		"node usage limit": {TurnError: "You've hit your limit", TurnErrorKind: proto.TurnErrorUsageLimit,
			TurnErrorResetsAt: &reset, TurnErrorResumes: true, UpdatedAt: updated},
		"usage limit without words": {TurnErrorKind: proto.TurnErrorUsageLimit, TurnErrorResetsAt: &reset, TurnErrorResumes: true,
			UpdatedAt: updated},
	} {
		t.Run(name, func(t *testing.T) {
			got, want := row, row
			DecorateFetched(&got)
			DecorateLimit(&want)
			if got.TurnErrorKind != want.TurnErrorKind || got.TurnErrorResumes != want.TurnErrorResumes ||
				got.TurnErrorAfterWork != want.TurnErrorAfterWork || (got.TurnErrorResetsAt == nil) != (want.TurnErrorResetsAt == nil) ||
				got.TurnErrorResetsAt != nil && !got.TurnErrorResetsAt.Equal(*want.TurnErrorResetsAt) {
				t.Fatalf("DecorateFetched = %+v, DecorateLimit = %+v", got, want)
			}
		})
	}
	quota := proto.Session{TurnError: "API Error: Request rejected (429) · upstream account quota usage limit has been reached; " +
		"an account becomes available again at " + reset.Format("2006-01-02 15:04") + " UTC (in 2h)", UpdatedAt: updated}
	DecorateFetched(&quota)
	if quota.TurnErrorKind != proto.TurnErrorUsageLimit || quota.TurnErrorResetsAt == nil || !quota.TurnErrorResetsAt.Equal(reset) {
		t.Fatalf("unclassified quota text not decorated: kind=%q reset=%v", quota.TurnErrorKind, quota.TurnErrorResetsAt)
	}
}

func TestProviderRecoveryEligibleRejectsUnrecoverableAndUserErrors(t *testing.T) {
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	future := now.Add(30 * time.Minute)
	textWithRetryAfter := "API Error: 503 Service Unavailable (Retry-After: 1800)"
	if got, ok := ProviderRecoveryAt(proto.Session{}, proto.Session{TurnError: textWithRetryAfter, TurnErrorKind: proto.TurnErrorTransient}, textWithRetryAfter, now, now); !ok || !got.Equal(future) {
		t.Fatalf("transient 503 = (%v, %v), want (%v, true)", got, ok, future)
	}
	for _, tc := range []struct {
		name string
		sess proto.Session
		text string
	}{
		{"user kind", proto.Session{TurnErrorKind: proto.TurnErrorUser}, textWithRetryAfter},
		{"unrecoverable kind", proto.Session{TurnErrorKind: proto.TurnErrorUnrecoverable}, textWithRetryAfter},
		{"no_output kind", proto.Session{TurnErrorKind: proto.TurnErrorNoOutput}, textWithRetryAfter},
		{"stopped kind", proto.Session{TurnErrorKind: proto.TurnErrorStopped}, textWithRetryAfter},
		{"400 bad request", proto.Session{}, "API Error: 400 invalid_request_error (Retry-After: 1800)"},
		{"401 unauthorized", proto.Session{}, "API Error: 401 authentication_error (Retry-After: 1800)"},
		{"403 forbidden", proto.Session{}, "API Error: 403 forbidden (Retry-After: 1800)"},
		{"user aborted", proto.Session{}, "Request was aborted by user (Retry-After: 1800)"},
		{"safety refusal", proto.Session{TurnErrorKind: proto.TurnErrorTransient}, "API Error: 500 The model's safeguards flagged this request. (Retry-After: 1800)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.sess
			raw.TurnError = tc.text
			r := future
			raw.TurnErrorResetsAt = &r
			if got, ok := ProviderRecoveryAt(raw, raw, tc.text, now, now); ok || !strings.Contains(tc.text, "1800") {
				t.Fatalf("%s unexpectedly returned (%v, %v)", tc.name, got, ok)
			}
		})
	}
}
