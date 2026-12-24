package tray

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// The tray as the clients from before Needs you was in it read it (frozen: never add a field). They sort Needs you
// themselves and draw these five entries as sent.
type (
	olderEntries struct {
		Running  *olderEntry `json:"running,omitempty"`
		Verify   *olderEntry `json:"verify,omitempty"`
		Parked   *olderEntry `json:"parked,omitempty"`
		Review   *olderEntry `json:"review,omitempty"`
		Finished *olderEntry `json:"finished,omitempty"`
	}
	olderEntry struct {
		N        int        `json:"n"`
		Rows     []olderRow `json:"rows,omitempty"`
		Shelved  []olderRow `json:"shelved,omitempty"`
		Backlog  []olderRow `json:"backlog,omitempty"`
		BacklogN int        `json:"backlog_n,omitempty"`
		More     int        `json:"more,omitempty"`
	}
	olderRow struct {
		Key       string `json:"key"`
		Root      string `json:"root,omitempty"`
		Uncounted bool   `json:"uncounted,omitempty"`
		Fresh     bool   `json:"fresh,omitempty"`
	}
)

// TestAnOlderClientReadsItsFiveEntries holds a phone or a web page from before Needs you was in the tray to the entries
// it has always drawn: Needs you is one more key it skips, and nothing new is in the others, which it reads whole.
func TestAnOlderClientReadsItsFiveEntries(t *testing.T) {
	for _, path := range []string{entriesCases, trayCases} {
		for _, c := range readCases(t, path) {
			t.Run(c.Name, func(t *testing.T) {
				sent := Sort(c.Input, time.UTC)
				all := map[string]json.RawMessage{}
				if err := json.Unmarshal(encode(t, sent), &all); err != nil {
					t.Fatal(err)
				}
				if _, ok := all["needs_you"]; !ok {
					t.Error("the tray has no needs_you")
				}
				delete(all, "needs_you")
				var older olderEntries
				d := json.NewDecoder(bytes.NewReader(encode(t, all)))
				d.DisallowUnknownFields()
				if err := d.Decode(&older); err != nil {
					t.Fatalf("an older client cannot read the other entries as before: %v", err)
				}
				want := sent
				want.NeedsYou = nil
				var read assistantwire.ConversationTrayEntries
				if err := json.Unmarshal(encode(t, older), &read); err != nil {
					t.Fatal(err)
				}
				if !jsonEqual(t, read, want) {
					t.Errorf("an older client reads\n %s\n of %s", encode(t, older), encode(t, want))
				}
			})
		}
	}
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
