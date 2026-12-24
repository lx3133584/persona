package models

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestModelPickRefusalEnforcesInboxPolicy(t *testing.T) {
	s, f, _ := modelService(t)
	extLauncher := proto.ExternalLauncherPrefix + "0123456789abcdef0123456789abcdef"
	f.launcherList = []proto.Launcher{
		{Name: "claude", Agent: "claude", Source: "builtin", Assistant: true, InboxPolicy: true},
		{Name: "agy-no-policy", Agent: "agy", Source: "agy", Assistant: true, BuiltinCompanion: true, InboxPolicy: false},
		{Name: "cursor", Agent: "cursor", Source: "zshrc"},
		{Name: extLauncher, Source: proto.ExternalLauncherSource, External: &proto.ExternalLauncher{ID: "0123456789abcdef0123456789abcdef", Name: "External Bot"}},
	}

	inboxCtx := context.WithValue(t.Context(), InboxAssistantFitKey{}, true)

	if err := s.ModelPickRefusal(inboxCtx, "server", "claude", i18n.En, false); err != nil {
		t.Fatalf("claude should be allowed for inbox drafting: %v", err)
	}
	for _, bad := range []string{"agy-no-policy", "cursor", extLauncher} {
		err := s.ModelPickRefusal(inboxCtx, "server", bad, i18n.En, false)
		var pe *PickError
		if !errors.As(err, &pe) || pe.Status != http.StatusBadRequest {
			t.Fatalf("ModelPickRefusal(%q) = %v, want 400 *PickError", bad, err)
		}
	}
}
