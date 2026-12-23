package feedwindow_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/cardanswer"
	"github.com/nwverse/persona/server/internal/assistant/feedwindow"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// The apps' shared cases carry the hub's word on each card: it is what the hub works out from the same body.
func TestWhoseIsWhatTheSharedCasesSay(t *testing.T) {
	raw, err := os.ReadFile("../../../../spec/fixtures/owner-timeline/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var shared struct {
		Cases []struct {
			Name string                   `json:"name"`
			Feed []assistantwire.FeedItem `json:"feed"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &shared); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, c := range shared.Cases {
		// One case has cards from an older hub, another says other than the body does, to show which of the two counts.
		if c.Name == "picks_and_words_from_an_older_hub" || c.Name == "the_hub_says_whose" {
			continue
		}
		for _, it := range c.Feed {
			checked++
			if got := feedwindow.Whose(it); got != it.Whose {
				t.Errorf("%s: %s is %q, want %q", c.Name, it.ID, got, it.Whose)
			}
		}
	}
	if checked < 10 {
		t.Fatalf("only %d cards checked", checked)
	}
}

// Every way a card can end, through the record the hub keeps of it.
func TestWhoseARecordedAnswerIs(t *testing.T) {
	ix := proto.Interaction{Kind: proto.IxQuestion, Questions: []proto.Question{{Question: "Example question?"}}}
	picked, allow := map[string]string{"Example question?": "Option A"}, true
	for _, c := range []struct {
		want assistantwire.FeedWhose
		r    proto.Resolution
	}{
		{assistantwire.FeedWhoseOwner, proto.Resolution{Answers: picked}},
		{assistantwire.FeedWhoseOwner, proto.Resolution{Allow: &allow}},
		{assistantwire.FeedWhoseOwner, proto.Resolution{Dismiss: true}},
		{assistantwire.FeedWhoseOwner, proto.Resolution{Answers: picked, AnsweredBy: proto.AnsweredByTerminal}},
		{assistantwire.FeedWhoseAssistant, proto.Resolution{Answers: picked, AnsweredBy: proto.AnsweredByAssistant, Reason: "Example reason"}},
		{assistantwire.FeedWhoseNobody, proto.Resolution{Answers: picked, AnsweredBy: proto.AnsweredByDefault}},
		{assistantwire.FeedWhoseNobody, proto.Resolution{Answers: picked, AnsweredBy: proto.AnsweredByTimeout, Reason: "30 minutes"}},
		{assistantwire.FeedWhoseNobody, proto.Resolution{Allow: &allow, Remembered: true}},
		{assistantwire.FeedWhoseNobody, proto.Resolution{Dismiss: true, Reason: proto.DismissedExpired}},
	} {
		body, err := json.Marshal(cardanswer.FeedBody("", ix, c.r))
		if err != nil {
			t.Fatal(err)
		}
		if got := feedwindow.Whose(assistantwire.FeedItem{Kind: "answered", Body: body}); got != c.want {
			t.Errorf("%+v is %q, want %q", c.r, got, c.want)
		}
	}
}

// Anything that does not say whose it is counts as the owner's, so it stays in sight; other kinds say nothing.
func TestWhoseWithoutAWord(t *testing.T) {
	for _, c := range []struct {
		kind, body string
		want       assistantwire.FeedWhose
	}{
		{"answered", "", assistantwire.FeedWhoseOwner}, {"answered", "null", assistantwire.FeedWhoseOwner}, {"answered", "[1]", assistantwire.FeedWhoseOwner},
		{"routed", "", assistantwire.FeedWhoseOwner}, {"routed", `{"text":"Example"}`, assistantwire.FeedWhoseOwner}, {"routed", `{"relay":"answer"}`, assistantwire.FeedWhoseOwner},
		{"routed", `{"from":"assistant"}`, assistantwire.FeedWhoseAssistant},
		{"task", `{"from":"assistant"}`, ""}, {"notice", "{}", ""},
	} {
		if got := feedwindow.Whose(assistantwire.FeedItem{Kind: c.kind, Body: json.RawMessage(c.body)}); got != c.want {
			t.Errorf("%s %s is %q, want %q", c.kind, c.body, got, c.want)
		}
	}
}
