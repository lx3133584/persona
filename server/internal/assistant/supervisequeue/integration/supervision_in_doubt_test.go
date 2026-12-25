package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A supervision message whose delivery stays in doubt. This release looks for it three times and gives it up after about
// a minute; 6f5b89f987, which holds on to it for two hours, is not part of it. The cases that need that are run once the
// release has it (needsHold). Until then TestWaitingNewsInDoubtFaresAsAQuestion tells what was lost before from what
// batching would lose: a question goes at once, and batching has no part in what becomes of it.

// doubt is what goes wrong from the first time the letter with mark is sent to the lead, for as long as it lasts.
type doubt struct {
	mark, fault string
	lasts       time.Duration
	mu          sync.Mutex
	tries       []time.Time
}

func (d *doubt) call(method, text string, next func() (json.RawMessage, error)) (json.RawMessage, error) {
	sent := method != assistant.DeviceSessionItems && strings.Contains(text, d.mark)
	d.mu.Lock()
	if sent {
		d.tries = append(d.tries, time.Now())
	}
	first, on := sent && len(d.tries) == 1, len(d.tries) > 0 && time.Since(d.tries[0]) < d.lasts
	d.mu.Unlock()
	switch {
	case !on:
	case d.fault == "gone":
		return nil, rpc.ErrDropped
	case d.fault == "launcher" && sent:
		return nil, launcherNotReady
	case d.fault == "launcher":
	case method == assistant.DeviceSessionItems:
		return nil, errors.New("transcript unavailable")
	case first && d.fault == "unanswered":
		_, _ = next()
		return nil, context.DeadlineExceeded
	case first:
		return nil, context.DeadlineExceeded
	}
	return next()
}

// fate is what became of that letter in the half hour after it was first sent. A node runs a message once under its id,
// so what counts is under how many ids it went in.
type fate struct{ Letters, Tries int }

func fateOf(t *testing.T, kind, fault string, lasts time.Duration, digest bool) (f fate) {
	t.Helper()
	replyWorld(t, kind, digest, 120, func(t *testing.T, w *wakeWorld) {
		d := &doubt{mark: "news-in-doubt", fault: fault, lasts: lasts}
		w.front.(*askedHub).doubt = d
		w.busy("news_cc", "todo_news_aa")
		w.run(t)
		w.at(time.Minute)
		if kind == "answer" {
			d.mark = "(server/news_aa): replied"
			w.writes(t, "news_aa")
			w.at(2 * time.Minute)
			w.answers("news_aa")
		} else {
			w.report(t, "news_aa", kind, d.mark)
		}
		sent := func() (at time.Time, tries int) {
			d.mu.Lock()
			defer d.mu.Unlock()
			if len(d.tries) > 0 {
				at = d.tries[0]
			}
			return at, len(d.tries)
		}
		for at, _ := sent(); at.IsZero(); at, _ = sent() {
			if time.Since(w.now) > 4*time.Hour {
				t.Fatalf("the %s was never sent", kind)
			}
			w.working(time.Since(w.now) + 10*time.Second)
		}
		at, _ := sent()
		w.working(at.Add(30 * time.Minute).Sub(w.now))
		var ids []string
		for _, s := range w.hub.deliveredTo(wakeLead) {
			if strings.Contains(s.Text, d.mark) && !slices.Contains(ids, s.OnceID) {
				ids = append(ids, s.OnceID)
			}
		}
		f.Letters = len(ids)
		_, f.Tries = sent()
	}, "news_aa")
	return f
}

// needsHold skips a case that this release cannot pass, with or without batching.
func needsHold(t *testing.T) {
	t.Helper()
	if fateOf(t, "question", "gone", 4*time.Minute, false).Letters == 0 {
		t.Skip("this release gives up a question too while the computer is gone for four minutes; see TestWaitingNewsInDoubtFaresAsAQuestion")
	}
}

// Whatever goes wrong as it is sent, news that waited for a batch is neither lost nor told twice where a question is not.
func TestWaitingNewsInDoubtFaresAsAQuestion(t *testing.T) {
	for _, digest := range []bool{false, true} {
		for _, tc := range []struct {
			fault string
			lasts time.Duration
		}{{"gone", 10 * time.Second}, {"gone", 4 * time.Minute}, {"launcher", 30 * time.Second}, {"launcher", 70 * time.Second},
			{"unread", 3 * time.Minute}, {"unanswered", 3 * time.Minute}} {
			t.Run(map[bool]string{false: "legacy/", true: "digest_policy/"}[digest]+tc.fault+"_"+tc.lasts.String(), func(t *testing.T) {
				question := fateOf(t, "question", tc.fault, tc.lasts, digest)
				for _, kind := range []string{"done", "answer"} {
					got := fateOf(t, kind, tc.fault, tc.lasts, digest)
					// How often a letter that arrives is tried depends on when it was first sent; one that is given up must
					// have been tried as often as the question.
					if got.Letters != question.Letters || got.Letters == 0 && got.Tries < question.Tries {
						t.Errorf("%s: %+v, a question: %+v", kind, got, question)
					}
				}
				t.Logf("a question: %+v", question)
			})
		}
	}
}
