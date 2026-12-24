package integration_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/rpc"
)

func (d *desk) withdraw(c card) string {
	d.t.Helper()
	raw, _ := json.Marshal(map[string]string{"card": c.ID, "reason": "Wrong day"})
	res := d.svc.Tool(d.t.Context(), assistant.ToolCall{Name: "card_withdraw", MachineID: machine, SessionID: twin, Arguments: raw})
	if len(res.Content) == 0 {
		d.t.Fatal("card_withdraw answered nothing")
	}
	return res.Content[0].Text
}

// Taking a draft back says that nothing was sent only when that is known: a Send whose answer never came may have reached
// the other side, also after a restart and also when a later try was refused. The card then stays as the Send left it.
func TestWithdrawDraftAfterASend(t *testing.T) {
	unknown := &rpc.Error{Code: assistantwire.CodeAssistantInDoubt, Message: "no answer in time"}
	refused := &rpc.Error{Code: assistantwire.CodeInboxSendDenied, Message: "no such person"}
	for name, c := range map[string]struct {
		sends     []error // what the source answers each Send with
		restarted bool
		want      string
		withdrawn bool
	}{
		"never sent":                {want: "Nothing was sent", withdrawn: true},
		"refused":                   {sends: []error{refused}, want: "Nothing was sent", withdrawn: true},
		"no answer":                 {sends: []error{unknown}, want: "may have gone out"},
		"an answer nobody knows":    {sends: []error{errors.New("bad gateway")}, want: "may have gone out"},
		"no answer, restarted":      {sends: []error{unknown}, restarted: true, want: "may have gone out"},
		"no answer, then refused":   {sends: []error{unknown, refused}, want: "may have gone out"},
		"no answer, then delivered": {sends: []error{unknown, nil}, want: "already sent"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, "Shall we meet on Monday?")
			draft := d.lastCard()
			for _, answer := range c.sends {
				d.hub.mu.Lock()
				d.hub.refused = answer
				d.hub.mu.Unlock()
				t.Logf("Send: %d", d.send(draft))
			}
			if c.restarted {
				d.restart()
			}
			out := d.withdraw(draft)
			if !strings.Contains(out, c.want) || strings.Contains(out, "Nothing was sent") != c.withdrawn {
				t.Errorf("withdraw = %s, want %q", out, c.want)
			}
			if row, err := d.db.FeedItem(t.Context(), draft.ID); err != nil || strings.Contains(string(row.Body), "withdrawn_reason") != c.withdrawn {
				t.Errorf("kept as %s %v, withdrawn %v", row.Body, err, c.withdrawn)
			}
		})
	}
}
