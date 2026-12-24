package inboxcontext

import (
	"testing"

	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/kb"
)

func TestResolvePersonID(t *testing.T) {
	got := ResolvePersonID("larkx", "", "", []connector.Tag{{Key: connector.TagSender, Value: "ou_123"}})
	if got != kb.PersonID("larkx", "ou_123") {
		t.Fatalf("connector tag personID = %q", got)
	}
	if got := ResolvePersonID("lark", "u_9", "", nil); got != kb.PersonID("lark", "u_9") {
		t.Fatalf("lark personID = %q", got)
	}
	if got := ResolvePersonID("mail", "", "Sam@Example.COM", nil); got != kb.PersonID("mail", "sam@example.com") {
		t.Fatalf("mail personID = %q", got)
	}
	if got := ResolvePersonID("", "", "", nil); got != "" {
		t.Fatalf("empty personID = %q", got)
	}
}
