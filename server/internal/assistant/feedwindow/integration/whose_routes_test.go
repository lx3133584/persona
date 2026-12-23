package integration_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
)

// Both reads of a chat's feed say whose each answer and message is, for records of any age.
func TestFeedSaysWhoseAnItemIs(t *testing.T) {
	service, database := openTailService(t, chat)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	want := map[string]string{
		"picked": `"owner"`, "answered-for": `"assistant"`, "timed-out": `"nobody"`, "said": `"owner"`, "relayed": `"owner"`, "sent": `"assistant"`, "handed-out": "absent",
	}
	for i, row := range []db.FeedRow{
		{ID: "picked", Kind: "answered", Body: json.RawMessage(`{"question":"Example question?","answer":"Option A"}`)},
		{ID: "answered-for", Kind: "answered", Body: json.RawMessage(`{"question":"Example question?","answer":"Option A","by":"assistant"}`)},
		{ID: "timed-out", Kind: "answered", Body: json.RawMessage(`{"question":"Example question?","answer":"Go on","by":"timeout"}`)},
		{ID: "said", Kind: "routed", Body: json.RawMessage(`{"text":"Example words"}`)},
		{ID: "relayed", Kind: "routed", Body: json.RawMessage(`{"text":"Example words","relay":"answer"}`)},
		{ID: "sent", Kind: "routed", Body: json.RawMessage(`{"text":"Example words","from":"assistant"}`)},
		{ID: "handed-out", Kind: "task", Body: json.RawMessage(`{}`)},
	} {
		row.Conversation, row.Ref, row.At = chat, "todo-1", at.Add(time.Duration(i)*time.Second)
		must(t, database.AppendFeed(t.Context(), row))
	}
	for _, query := range []string{"tail=100", "since=" + at.Add(-time.Minute).Format(time.RFC3339)} {
		var page struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		must(t, json.Unmarshal(getFeed(t, service, query, http.StatusOK), &page))
		got := map[string]string{}
		for _, item := range page.Items {
			var id string
			must(t, json.Unmarshal(item["id"], &id))
			got[id] = "absent"
			if raw, said := item["whose"]; said {
				got[id] = string(raw)
			}
		}
		for id, whose := range want {
			if got[id] != whose {
				t.Errorf("%s: %s is %q, want %s", query, id, got[id], whose)
			}
		}
	}
}
