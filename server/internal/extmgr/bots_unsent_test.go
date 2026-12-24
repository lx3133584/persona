package extmgr

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The bus tells the assistant that a card surely did not go out, by a code, as it carries no other mark; a refusal of
// Feishu's or of the hub's keeps its own code, and a card that may have gone out has none that says it did not.
func TestFeishuPostSaysThatNothingWentOut(t *testing.T) {
	w := newBotWorld(t)
	w.pair(t)
	card := botcard.NewCard("t", "green", "a").Markdown("a card").JSON()
	const token, messages = "/open-apis/auth/v3/tenant_access_token/internal", "/open-apis/im/v1/messages"
	fails := func(status map[string]int, body string) {
		w.api.mu.Lock()
		defer w.api.mu.Unlock()
		w.api.extra = func(rw http.ResponseWriter, r *http.Request, _ []byte) bool {
			for path, code := range status {
				if strings.HasPrefix(r.URL.Path, path) {
					rw.WriteHeader(code)
					if path == messages {
						_, _ = rw.Write([]byte(body))
					}
					return true
				}
			}
			return false
		}
	}
	for _, c := range []struct {
		name   string
		status map[string]int
		body   string
		code   string
	}{
		{"no credential", map[string]int{messages: 400, token: 403}, `{"code":99991663}`, assistantwire.CodeFeishuUnsent},
		{"turned away by a gateway", map[string]int{messages: 403}, "", assistantwire.CodeFeishuUnsent},
		{"the chat has its messages for now", map[string]int{messages: 400}, `{"code":230020,"msg":"frequency limit"}`, assistantwire.CodeFeishuUnsent},
		{"no answer from a gateway", map[string]int{messages: 504}, "", ""},
	} {
		fails(c.status, c.body)
		err := w.sendErr(assistantwire.FeishuPost, map[string]any{"card": card})
		var re *rpc.Error
		coded := errors.As(err, &re)
		if err == nil || coded && re.Code != c.code && c.code != "" || !coded && c.code != "" || coded && c.code == "" && re.Code == assistantwire.CodeFeishuUnsent {
			t.Errorf("%s: %#v, want code %q", c.name, err, c.code)
		}
		if botcard.NotSent(err) != (c.code != "") {
			t.Errorf("%s: not sent %v", c.name, botcard.NotSent(err))
		}
	}
	fails(nil, "")
	err := w.sendErr(assistantwire.FeishuPost, map[string]any{"card": card, "chat_id": topicOther})
	if !botcard.ChatDenied(err) {
		t.Errorf("a chat the bot may not write in: %v", err)
	}
}
