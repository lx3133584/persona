package traytell

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

type waitingPlan struct {
	ID           string `json:"id"`
	Conversation string `json:"conversation"`
	Space        string `json:"space,omitempty"`
	State        string `json:"state"`
	Tasks        []struct {
		Title string `json:"title"`
	} `json:"tasks"`
}

// What waits is read once and kept: a plan or a message card told to the apps has the next round read it again, and so
// does waitingFor. A read that fails keeps what the last one that worked said, and is not tried every round.
func TestWhatWaitsIsReadAgainOnceItChanged(t *testing.T) {
	var tl Teller
	now, reads, failing := time.Now(), 0, errors.New("the store is away")
	first, second := &Waiting{}, &Waiting{}
	answer, fail := first, error(nil)
	look := func(at time.Time) *Waiting {
		return tl.waits(at, func(context.Context, time.Time) (*Waiting, error) { reads++; return answer, fail })
	}
	fail = failing
	if w := look(now); w != nil || reads != 1 {
		t.Fatalf("before a read worked: %v after %d reads", w, reads)
	}
	fail = nil
	if w := look(now.Add(waitingFor)); w != first || reads != 2 {
		t.Fatalf("the first read that worked: %v after %d reads", w, reads)
	}
	now, answer = now.Add(waitingFor), second
	if w := look(now.Add(waitingFor - 1)); w != first || reads != 2 {
		t.Fatalf("nothing changed: %d reads", reads)
	}
	for _, ev := range []any{
		assistantwire.TaskPlanEvent[int]{},
		assistantwire.FeedEvent{Item: assistantwire.FeedItem{Kind: "task"}},
		assistantwire.ChangedEvent{},
	} {
		if Told[string](&tl, ev) {
			t.Errorf("%T changes nothing that waits", ev)
		}
	}
	for _, ev := range []any{assistantwire.TaskPlanEvent[string]{}, assistantwire.FeedEvent{Item: assistantwire.FeedItem{Kind: "message"}}} {
		before := reads
		if !Told[string](&tl, ev) || look(now) != second || look(now) != second || reads != before+1 {
			t.Errorf("after %T: %d reads", ev, reads-before)
		}
	}
	Told[string](&tl, assistantwire.TaskPlanEvent[string]{})
	fail = failing
	if before := reads; look(now) != second || look(now) != second || reads != before+1 {
		t.Errorf("a read that fails: %d reads", reads-before)
	}
	// told during a read: what it read is stale already
	fail = nil
	tl.waits(now.Add(waitingFor), func(context.Context, time.Time) (*Waiting, error) {
		Told[string](&tl, assistantwire.TaskPlanEvent[string]{})
		return first, nil
	})
	if before := reads; look(now.Add(waitingFor)) != second || reads != before+1 {
		t.Errorf("told during a read: %d reads", reads-before)
	}
}

// The plans come as the apps are told them; of the message cards, those the conversation still shows.
func TestNewWaitingKeepsWhatIsShown(t *testing.T) {
	at := time.Now()
	card := func(id, conversation string) assistantwire.FeedItem {
		return assistantwire.FeedItem{ID: id, Conversation: conversation, Kind: "message", At: at}
	}
	plan := waitingPlan{ID: "plan-1", Conversation: "chat", Space: "health", State: "open"}
	plan.Tasks = append(plan.Tasks, struct {
		Title string `json:"title"`
	}{"Book the hotel"})
	w, err := NewWaiting([]*waitingPlan{&plan}, map[string][]assistantwire.FeedItem{
		"chat": {card("old", "chat"), card("new", "chat")}, "gone": {card("hidden", "gone")},
	}, func(conversation string, items []assistantwire.FeedItem) ([]assistantwire.FeedItem, error) {
		return slices.DeleteFunc(items, func(it assistantwire.FeedItem) bool { return conversation == "gone" || it.ID == "old" }), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if p := w.plans["plan-1"]; len(w.plans) != 1 || p.Conversation != "chat" || p.State != "open" || p.Space != "health" || len(p.Tasks) != 1 {
		t.Errorf("plans = %+v", w.plans)
	}
	if len(w.drafts) != 1 || len(w.drafts["chat"]) != 1 || w.drafts["chat"][0].ID != "new" {
		t.Errorf("message cards = %+v", w.drafts)
	}
	unread := errors.New("unread")
	if _, err := NewWaiting([]*waitingPlan{}, map[string][]assistantwire.FeedItem{"chat": {card("new", "chat")}},
		func(string, []assistantwire.FeedItem) ([]assistantwire.FeedItem, error) { return nil, unread }); !errors.Is(err, unread) {
		t.Errorf("a conversation that cannot be read: %v", err)
	}
}
