package httpauth

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/bus"
	"github.com/nwverse/persona/server/internal/db"
)

// A manager hears that a credential is one of the owner's own devices, also once it was signed out, and nothing of the
// kind of one that only may change permission modes.
func TestCredentialStatus(t *testing.T) {
	past, later := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	tokens := []db.DeviceToken{
		{ID: "web", Kind: "web", Role: "full"},
		{ID: "signed out web", Kind: "web", Role: "full", RevokedAt: &past},
		{ID: "script", Kind: "other", Role: "scoped", Scopes: []string{"agents.permission_mode"}},
		{ID: "expired script", Kind: "other", Role: "scoped", ExpiresAt: &past},
		{ID: "running script", Kind: "other", Role: "scoped", ExpiresAt: &later},
		{ID: "watch", Kind: "watch", Role: "answer"},
		{ID: "read only", Kind: "readonly", Role: "readonly"},
		{ID: "computer", Kind: "link", Role: "link"},
	}
	for id, want := range map[string]bus.CredentialStatus{
		"web":            {OwnerDevice: true},
		"signed out web": {Revoked: true, OwnerDevice: true},
		"script":         {},
		"expired script": {Revoked: true},
		"running script": {},
		"watch":          {},
		"read only":      {},
		"computer":       {},
		"unknown":        {Revoked: true},
	} {
		if got := CredentialStatus(tokens, id, false); got != want {
			t.Errorf("%s: %+v, want %+v", id, got, want)
		}
		want.Revoked = true
		if got := CredentialStatus(tokens, id, true); got != want {
			t.Errorf("%s, signed out just now: %+v, want %+v", id, got, want)
		}
	}
}
