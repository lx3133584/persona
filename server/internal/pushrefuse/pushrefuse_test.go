package pushrefuse

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A post that never went out is worth sending again; one the channel refused is not.
func TestUnsentPostIsNoRefusal(t *testing.T) {
	for code, refused := range map[string]bool{assistantwire.CodeFeishuUnsent: false, assistantwire.CodeTryAgain: false, assistantwire.CodeChatDenied: true} {
		if got := ChannelRefused(&rpc.Error{Code: code, Message: "synthetic"}); got != refused {
			t.Errorf("%s: refused %v, want %v", code, got, refused)
		}
	}
}
