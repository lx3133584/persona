package botcard

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A try read back from the chat's state is the one written: the next one goes under its key for as long, and shows as
// much. No try is written as nothing at all.
func TestAskTryOutlivesARestart(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	for _, try := range []AskTry{
		{key: "ask:k1", chat: "oc_g", reply: "om_1", since: at},
		{key: "ask:k2", since: at, hint: true},
	} {
		raw, err := json.Marshal(struct {
			Try AskTry `json:"try,omitzero"`
		}{try})
		if err != nil {
			t.Fatal(err)
		}
		var kept struct{ Try AskTry }
		if err := json.Unmarshal(raw, &kept); err != nil || kept.Try != try {
			t.Errorf("%+v came back as %+v (%v)", try, kept.Try, err)
		}
	}
	if raw, err := json.Marshal(struct {
		Try AskTry `json:"try,omitzero"`
	}{}); err != nil || string(raw) != "{}" {
		t.Errorf("no try is written as %s (%v)", raw, err)
	}
}

// What surely did not go out may be sent whole again; what will never be taken is not sent again.
func TestAskErrorsSortByWhatMayBeUp(t *testing.T) {
	for _, c := range []struct {
		name              string
		err               error
		notSent, hopeless bool
	}{
		{"never went out", rpc.NotSent(errors.New("no token")), true, false},
		{"never went out, says the hub", &rpc.Error{Code: assistantwire.CodeFeishuUnsent}, true, false},
		{"no answer", errors.New("EOF"), false, false},
		{"the chat is not the bot's", &rpc.Error{Code: assistantwire.CodeChatDenied}, true, true},
		{"the words are refused", &APIError{Code: 230028, Msg: "The messages do NOT pass the audit, ext=contain sensitive data: EMAIL_ADDRESS"}, true, true},
	} {
		if NotSent(c.err) != c.notSent || Hopeless(c.err) != c.hopeless {
			t.Errorf("%s: not sent %v, hopeless %v", c.name, NotSent(c.err), Hopeless(c.err))
		}
	}
}
