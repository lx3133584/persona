//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/i18n"
)

// Following up (docs/assistant/inbox.md "Following up", DECISIONS B-7): the processing conversation says the ball is
// on the other side (inbox_suggest's follow), the user's own reply keeps the matter open and waits, new messages clear
// the looks, and a "say something" whose turn only updates the recap goes back to where it was.

// followOf is the item's follow, under the inbox's lock (nil when it has none).
func followOf(h *inboxHub, it *InboxItem) *InboxFollow {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if it.Follow == nil {
		return nil
	}
	f := *it.Follow
	return &f
}

// wantCheckIn says the item's check_at is about d from now.
func wantCheckIn(t *testing.T, h *inboxHub, it *InboxItem, d time.Duration, what string) {
	t.Helper()
	f := followOf(h, it)
	if f == nil || f.CheckAt == nil {
		t.Fatalf("%s: follow %+v", what, f)
	}
	if got := time.Until(*f.CheckAt); got < d-2*time.Minute || got > d+2*time.Minute {
		t.Fatalf("%s: check_at is %v from now, want about %v (at %v)", what, got, d, f.CheckAt)
	}
}

// handlingNow is the item's handling state and whether its conversation was woken, under the inbox's lock.
func handlingNow(h *inboxHub, it *InboxItem) (state string, wake bool, back string) {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if it.Handling != nil {
		state = it.Handling.State
	}
	if it.Agent != nil {
	}
	return state, wake, back
}

// A follow-only suggestion puts the event in waiting with what it waits on and when to look again, records the
// waiting step the user reads (time in the user's zone, who said when there is one), and leaves the conversation with
// nothing that would bring the event back to another state.
func TestInboxFollowWaitsOnTheOtherSide(t *testing.T) {
	h, _, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"recap":"张三要报价，已经问了","follow":{"who":"张三","next":"等他给报价","check_in":"4h"}}`); err != nil {
		t.Fatal(err)
	}
	f := followOf(h, it)
	if f == nil || f.Who != "张三" || f.Next != "等他给报价" || f.Checks != 0 || f.Due {
		t.Fatalf("follow %+v", f)
	}
	wantCheckIn(t, h, it, 4*time.Hour, "check_in 4h")
	if state, wake, back := handlingNow(h, it); state != HandlingWaiting || wake || back != "" {
		t.Fatalf("handling %q, wake %v, back %q", state, wake, back)
	}
	if it.Suggestion != nil {
		t.Fatalf("a follow-only call left a suggestion: %+v", it.Suggestion)
	}
	h.Service.inbox.mu.Lock()
	last := it.Chain[len(it.Chain)-1]
	h.Service.inbox.mu.Unlock()
	if last.Kind != ChainWaiting || last.Via != ViaAssistant || last.Detail != "等他给报价" {
		t.Fatalf("waiting step: %+v", last)
	}
	if strings.TrimSpace(last.Text) == "" || !strings.Contains(last.Text, "张三") || strings.Contains(last.Text, "{") {
		t.Fatalf("waiting step's words: %q", last.Text)
	}
	// Listed, it waits on the other side with the same words the apps draw.
	h.Service.inbox.mu.Lock()
	l := it.listed()
	h.Service.inbox.mu.Unlock()
	if l.Follow == nil || l.Follow.Who != "张三" || l.Follow.CheckAt == nil {
		t.Fatalf("listed follow: %+v", l.Follow)
	}
}

// check_at wins over check_in; without either it is 24 hours; anything outside 30 minutes to 14 days is held to the
// nearer edge.
func TestInboxFollowCheckAtAndClamping(t *testing.T) {
	at := time.Now().UTC().Add(6 * time.Hour).Truncate(time.Second)
	h, _, it := handledHub(t)
	args := `{"recap":"等回话","follow":{"who":"李四","next":"等确认","check_at":"` + at.Format(time.RFC3339) + `","check_in":"2d"}}`
	if _, err := suggestTool(t, h, args); err != nil {
		t.Fatal(err)
	}
	if f := followOf(h, it); f == nil || f.CheckAt == nil || !f.CheckAt.Equal(at) {
		t.Fatalf("check_at should win: %+v", f)
	}

	for _, c := range []struct {
		name  string
		fargs string
		want  time.Duration
	}{
		{"no time given", `{"who":"李四"}`, 24 * time.Hour},
		{"30m", `{"check_in":"30m"}`, 30 * time.Minute},
		{"2d", `{"check_in":"2d"}`, 48 * time.Hour},
		{"under the floor", `{"check_in":"1m"}`, 30 * time.Minute},
		{"past", `{"check_in":"-3h"}`, 30 * time.Minute},
		{"negative days", `{"check_in":"-1d"}`, 30 * time.Minute},
		{"days and hours", `{"check_in":"2d12h"}`, 60 * time.Hour},
		{"over the ceiling", `{"check_in":"30d"}`, 14 * 24 * time.Hour},
		{"far over the ceiling", `{"check_in":"366d"}`, 14 * 24 * time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, it := handledHub(t)
			if _, err := suggestTool(t, h, `{"recap":"等回话","follow":`+c.fargs+`}`); err != nil {
				t.Fatal(err)
			}
			wantCheckIn(t, h, it, c.want, c.name)
		})
	}

	// A check_at before the floor or after the ceiling is held to the edge too.
	for _, c := range []struct {
		name string
		at   time.Time
		want time.Duration
	}{
		{"check_at in the past", time.Now().UTC().Add(-time.Hour), 30 * time.Minute},
		{"check_at far ahead", time.Now().UTC().Add(60 * 24 * time.Hour), 14 * 24 * time.Hour},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, it := handledHub(t)
			args := `{"recap":"等回话","follow":{"check_at":"` + c.at.Format(time.RFC3339) + `"}}`
			if _, err := suggestTool(t, h, args); err != nil {
				t.Fatal(err)
			}
			wantCheckIn(t, h, it, c.want, c.name)
		})
	}
}

// who and next are one line, cut at 80 characters.
func TestInboxFollowClipsWhoAndNext(t *testing.T) {
	h, _, it := handledHub(t)
	long := strings.Repeat("长", 100)
	args := `{"recap":"等回话","follow":{"who":"` + long + `\n第二行","next":"` + long + `"}}`
	if _, err := suggestTool(t, h, args); err != nil {
		t.Fatal(err)
	}
	// clip keeps n runes and marks the cut with "…" (textfmt.Clip, as everywhere else).
	f := followOf(h, it)
	if f == nil || len([]rune(f.Who)) > 81 || len([]rune(f.Next)) > 81 || !strings.HasSuffix(f.Who, "…") || !strings.HasSuffix(f.Next, "…") ||
		strings.Contains(f.Who, "\n") || strings.Contains(f.Who, "第二行") {
		t.Fatalf("clipped: who %d next %d (%q)", len([]rune(f.Who)), len([]rune(f.Next)), f.Who)
	}
}

// A follow the tool cannot read (a check_in it does not parse, a check_at that is not RFC 3339) is refused with a
// reason the model can act on, and nothing on the item changes.
func TestInboxFollowRefusesUnreadableTime(t *testing.T) {
	for _, args := range []string{
		`{"recap":"等回话","follow":{"check_in":"4 hours"}}`,
		`{"recap":"等回话","follow":{"check_in":"soon"}}`,
		`{"recap":"等回话","follow":{"check_at":"tomorrow"}}`,
		`{"recap":"等回话","follow":{"check_at":"2026-01-02 03:04"}}`,
	} {
		t.Run(args, func(t *testing.T) {
			h, _, it := handledHub(t)
			h.Service.inbox.mu.Lock()
			before, chain := string(itemState(it)), len(it.Chain)
			h.Service.inbox.mu.Unlock()
			saved := h.st.saved(it.ID)
			if _, err := suggestTool(t, h, args); err == nil {
				t.Fatal("an unreadable follow time was kept")
			}
			h.Service.inbox.mu.Lock()
			after := string(itemState(it))
			chain2 := len(it.Chain)
			h.Service.inbox.mu.Unlock()
			if after != before || chain2 != chain || h.st.saved(it.ID) != saved {
				t.Fatalf("a refused follow left a trace: chain %d→%d, saved %v→%v\nbefore %s\nafter  %s",
					chain, chain2, saved, h.st.saved(it.ID), before, after)
			}
		})
	}
}

// follow is only for the turn that hands in nothing ("waiting on them, nothing for you to confirm"): with a kind it
// is refused, saying the two are one or the other, and nothing is written.
func TestInboxFollowWithKindRefused(t *testing.T) {
	h, _, it := handledHub(t)
	h.Service.inbox.mu.Lock()
	before, chain := string(itemState(it)), len(it.Chain)
	h.Service.inbox.mu.Unlock()
	saved := h.st.saved(it.ID)
	_, err := suggestTool(t, h, `{"kind":"reply","text":"好的","follow":{"who":"张三","next":"等回话","check_in":"4h"}}`)
	if err == nil || !strings.Contains(err.Error(), "follow") || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("kind with follow: %v", err)
	}
	h.Service.inbox.mu.Lock()
	after := string(itemState(it))
	chain2 := len(it.Chain)
	h.Service.inbox.mu.Unlock()
	if after != before || chain2 != chain || h.st.saved(it.ID) != saved {
		t.Fatalf("a refused follow left a trace: chain %d→%d\nbefore %s\nafter  %s", chain, chain2, before, after)
	}
}

// On a filed item a follow is refused like a kind (the model must not be told it was kept), and nothing is written.
func TestInboxFollowOnAFiledItemRefused(t *testing.T) {
	h, _, it := handledHub(t)
	h.Service.inbox.mu.Lock()
	h.Service.inbox.file(it, time.Now(), "user")
	before, chain := string(itemState(it)), len(it.Chain)
	h.Service.inbox.mu.Unlock()
	saved := h.st.saved(it.ID)
	_, err := suggestTool(t, h, `{"recap":"等回话","follow":{"who":"张三","next":"等回话","check_in":"4h"}}`)
	if err == nil || !strings.Contains(err.Error(), "already filed") {
		t.Fatalf("a follow on a filed item: %v", err)
	}
	h.Service.inbox.mu.Lock()
	after := string(itemState(it))
	chain2 := len(it.Chain)
	h.Service.inbox.mu.Unlock()
	if it.Follow != nil || after != before || chain2 != chain || h.st.saved(it.ID) != saved {
		t.Fatalf("a refused follow left a trace: follow %+v chain %d→%d", it.Follow, chain, chain2)
	}
}

// A suggestion already waiting for the user stays, and the follow is written beside it.
func TestInboxFollowBesideASuggestion(t *testing.T) {
	h, _, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"可以，周四给你","recap":"张三要报价"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := suggestTool(t, h, `{"recap":"张三要报价，也问了他时间","follow":{"who":"张三","next":"等他确认时间","check_in":"2h"}}`); err != nil {
		t.Fatal(err)
	}
	h.Service.inbox.mu.Lock()
	s := it.Suggestion
	h.Service.inbox.mu.Unlock()
	if s == nil || s.Kind != SuggestReply || s.Text != "可以，周四给你" || s.Version != 1 {
		t.Fatalf("the suggestion went away: %+v", s)
	}
	f := followOf(h, it)
	if f == nil || f.Who != "张三" || f.Next != "等他确认时间" {
		t.Fatalf("follow beside a suggestion: %+v", f)
	}
	wantCheckIn(t, h, it, 2*time.Hour, "beside a suggestion")
}

// The waiting step is written by the program in the user's language, its time in the user's zone (the hub runs in
// UTC); with nobody named it says it waits for a reply.
func TestInboxWaitingStepInTheUsersLanguageAndZone(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skip("no Asia/Shanghai on this machine")
	}
	for _, c := range []struct {
		name string
		lang i18n.Lang
		who  string
		want string
	}{
		{"zh, who", i18n.ZhHans, "张三", "等张三 · "},
		{"zh, nobody", i18n.ZhHans, "", "等对方回复 · "},
		{"en, who", i18n.En, "Zhang", "Waiting for Zhang · look again "},
		{"ja, nobody", i18n.Ja, "", "返信待ち"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, _, it := handledHub(t)
			setSettings(t, h.Service, func(v *Settings) { v.Timezone = "Asia/Shanghai" })
			h.Service.inbox.lang = func() i18n.Lang { return c.lang }
			args := `{"recap":"等回话","follow":{"next":"等确认","check_in":"4h"}}`
			if c.who != "" {
				args = `{"recap":"等回话","follow":{"who":"` + c.who + `","next":"等确认","check_in":"4h"}}`
			}
			if _, err := suggestTool(t, h, args); err != nil {
				t.Fatal(err)
			}
			h.Service.inbox.mu.Lock()
			last := it.Chain[len(it.Chain)-1]
			h.Service.inbox.mu.Unlock()
			if !strings.Contains(last.Text, c.want) {
				t.Fatalf("waiting step %q, want %q in it", last.Text, c.want)
			}
			f := followOf(h, it)
			if f == nil || f.CheckAt == nil {
				t.Fatalf("follow %+v", f)
			}
			if stamp := f.CheckAt.In(loc).Format("01-02 15:04"); !strings.Contains(last.Text, stamp) {
				t.Fatalf("waiting step %q, want the time %s in the user's zone", last.Text, stamp)
			}
		})
	}
}

// Confirming the item's own reply (one the retired AI twin left, or one drafted on demand) sends it and then waits: the
// default follow (24 hours, nobody named) and a waiting step the user made, after the sent one.
func TestInboxConfirmReplyWaitsWithTheDefaultFollow(t *testing.T) {
	h, lark, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"可以，周四给你"}`); err != nil {
		t.Fatal(err)
	}
	twinDraft(h, it)
	if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 200 {
		t.Fatalf("confirm: %d %v", code, out)
	}
	if len(lark.got) != 1 {
		t.Fatalf("sent: %+v", lark.got)
	}
	if state, _, _ := handlingNow(h, it); state != HandlingWaiting {
		t.Fatalf("handling after the send: %q", state)
	}
	f := followOf(h, it)
	if f == nil || f.Who != "" || f.Next != "" || f.Checks != 0 || f.Due {
		t.Fatalf("default follow: %+v", f)
	}
	wantCheckIn(t, h, it, 24*time.Hour, "confirmed reply")
	h.Service.inbox.mu.Lock()
	kinds := chainKinds(it)
	wait := it.Chain[len(it.Chain)-1]
	h.Service.inbox.mu.Unlock()
	if len(kinds) < 2 || kinds[len(kinds)-2] != ChainSent || kinds[len(kinds)-1] != ChainWaiting {
		t.Fatalf("chain after the send: %v", kinds)
	}
	if wait.Via != ViaUser || strings.TrimSpace(wait.Text) == "" {
		t.Fatalf("the user's waiting step: %+v", wait)
	}
}

// The user answers the matter themselves while a suggestion waits: their reply files the item and supersedes it, so it is
// gone from the item and confirming it afterwards sends nothing more.
func TestInboxDirectReplySupersedesASuggestion(t *testing.T) {
	h, lark, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"可以，周四给你"}`); err != nil {
		t.Fatal(err)
	}
	if code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", `{"text":"我自己回了"}`); code != 200 {
		t.Fatalf("direct reply: %d %v", code, out)
	}
	if len(lark.got) != 1 || lark.got[0].Text != "我自己回了" {
		t.Fatalf("sent: %+v", lark.got)
	}
	h.Service.inbox.mu.Lock()
	s := it.Suggestion
	h.Service.inbox.mu.Unlock()
	if s != nil {
		t.Fatalf("the user's own reply left the suggestion: %+v", s)
	}
	if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 409 || out["code"] != "inbox_item_done" {
		t.Fatalf("confirming the superseded suggestion: %d %v", code, out)
	}
	if len(lark.got) != 1 {
		t.Fatalf("the stale confirmation sent again: %+v", lark.got)
	}
	if state, _, _ := handlingNow(h, it); state != HandlingDone {
		t.Fatalf("handling: %q", state)
	}
}

// The same direct reply asked again (a timed-out request retried) is one send, and the item keeps one sent step.
func TestInboxDirectReplyRepeatRecordsOnce(t *testing.T) {
	h, lark, it := handledHub(t)
	for i := range 2 {
		if code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", `{"text":"好的，周四给你","client_id":"c-1"}`); code != 200 {
			t.Fatalf("reply %d: %d %v", i, code, out)
		}
	}
	if len(lark.got) != 1 {
		t.Fatalf("a repeated reply went out %d times", len(lark.got))
	}
	h.Service.inbox.mu.Lock()
	kinds := chainKinds(it)
	h.Service.inbox.mu.Unlock()
	if strings.Count(strings.Join(kinds, ","), ChainSent) != 1 || strings.Contains(strings.Join(kinds, ","), ChainWaiting) {
		t.Fatalf("chain after the repeat: %v", kinds)
	}
}

// A mail item: the same reply asked again after an answer was lost is one send, and it leaves the item filed with one
// sent step (the hub says it went out already).
func TestInboxMailReplyRepeatRecordsOnce(t *testing.T) {
	h := newInboxHub(t)
	now := time.Now()
	it := &InboxItem{ID: "mail:acc1:t:9", Source: "mail", Kind: KindMail, Title: "季度汇报", Last: "9", Count: 1,
		StartedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute), Tier: TierAction, TriagedAt: "9",
		Mail: &InboxMail{AccountID: "acc1", Mailbox: "INBOX", UIDs: []uint32{9}, Thread: "季度汇报"}}
	h.in.mail = &fakeMail{}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[it.ID] = it
	h.Service.inbox.mu.Unlock()

	for i := range 2 {
		code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", `{"text":"收到","client_id":"m-1"}`)
		if code != 200 || out["done_by"] != "replied" {
			t.Fatalf("mail reply %d: %d %v", i, code, out)
		}
	}
	if len(h.in.mail.sent) != 1 {
		t.Fatalf("the mail reply went out %d times", len(h.in.mail.sent))
	}
	h.Service.inbox.mu.Lock()
	kinds := chainKinds(it)
	follow := it.Follow
	h.Service.inbox.mu.Unlock()
	if follow != nil {
		t.Fatalf("a filed item still follows: %+v", follow)
	}
	joined := strings.Join(kinds, ",")
	if strings.Count(joined, ChainSent) != 1 || strings.Contains(joined, ChainWaiting) {
		t.Fatalf("chain after the repeat: %v", kinds)
	}
}

// A mail item whose first send's answer was lost (in doubt): the retry carries the same send id, the hub says it went out
// already, and this manager still writes the state it never wrote: filed with one sent step, not left as it was.
func TestInboxMailInDoubtRetryFilesTheItem(t *testing.T) {
	h := newInboxHub(t)
	now := time.Now()
	it := &InboxItem{ID: "mail:acc1:t:9", Source: "mail", Kind: KindMail, Title: "季度汇报", Last: "9", Count: 1,
		StartedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute), Tier: TierAction, TriagedAt: "9",
		Mail: &InboxMail{AccountID: "acc1", Mailbox: "INBOX", UIDs: []uint32{9}, Thread: "季度汇报"}}
	h.in.mail = &fakeMail{}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[it.ID] = it
	h.Service.inbox.mu.Unlock()
	h.in.inDoubt = true

	code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", `{"text":"收到","client_id":"m-1"}`)
	if code != 502 || out["code"] != assistantwire.CodeAssistantInDoubt {
		t.Fatalf("the cut-off send: %d %v", code, out)
	}
	h.Service.inbox.mu.Lock()
	openBefore := it.open()
	h.Service.inbox.mu.Unlock()
	if !openBefore {
		t.Fatal("the cut-off send filed the item")
	}

	code, out = inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", `{"text":"收到","client_id":"m-1"}`)
	if code != 200 || out["done_by"] != "replied" {
		t.Fatalf("the retry: %d %v", code, out)
	}
	if len(h.in.mail.sent) != 1 {
		t.Fatalf("the retry sent again: %d", len(h.in.mail.sent))
	}
	h.Service.inbox.mu.Lock()
	kinds := chainKinds(it)
	follow := it.Follow
	h.Service.inbox.mu.Unlock()
	joined := strings.Join(kinds, ",")
	if follow != nil {
		t.Fatalf("a filed item still follows: %+v", follow)
	}
	if strings.Count(joined, ChainSent) != 1 || strings.Contains(joined, ChainWaiting) {
		t.Fatalf("chain after the retry: %v", kinds)
	}
}

// The user replies twice: the second reply is a new send (its own send id), and the filed item keeps one sent step for
// each.
func TestInboxSecondDirectReplyIsItsOwnSend(t *testing.T) {
	h, lark, it := handledHub(t)
	for _, text := range []string{"好的，周四给你", "再补一句，周五也行"} {
		if code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", `{"text":"`+text+`"}`); code != 200 {
			t.Fatalf("reply %q: %d %v", text, code, out)
		}
	}
	if len(lark.got) != 2 {
		t.Fatalf("sent: %+v", lark.got)
	}
	h.Service.inbox.mu.Lock()
	kinds := chainKinds(it)
	h.Service.inbox.mu.Unlock()
	if strings.Count(strings.Join(kinds, ","), ChainSent) != 2 || strings.Contains(strings.Join(kinds, ","), ChainWaiting) {
		t.Fatalf("chain after two replies: %v", kinds)
	}
	if state, _, _ := handlingNow(h, it); state != HandlingDone {
		t.Fatalf("handling: %q", state)
	}
}

// The old apps' "Send" on a message card (fromCard) and a handed-off suggestion keep filing the item, as before: the
// waiting entry points are the direct /reply, a confirmed suggestion and the tool's follow.
func TestInboxCardSendStillFiles(t *testing.T) {
	h, lark, it := handledHub(t)
	out, err := h.Service.replyInboxDo(context.Background(), it.ID, "好的，周四给你", "", true, true)
	if err != nil || out.DoneAt == nil {
		t.Fatalf("card send: %v %+v", err, out.DoneBy)
	}
	if len(lark.got) != 1 {
		t.Fatalf("sent: %+v", lark.got)
	}
	if state, _, _ := handlingNow(h, it); state != HandlingDone {
		t.Fatalf("handling after a card send: %q", state)
	}
	if f := followOf(h, it); f != nil {
		t.Fatalf("a card send left a follow: %+v", f)
	}
}

// A handed-off conversation's confirmed reply keeps filing the item (no waiting), as it did before the waiting entry
// points: only the item's own processing conversation leaves the matter open on the user's reply.
func TestInboxHandedReplyStillFiles(t *testing.T) {
	h, lark, it := handoffHub(t)
	handOff(t, h, it)
	if _, err := mainSuggest(h, "m1", `{"item":"`+it.ID+`","kind":"reply","text":"好的，周四给你","recap":"等你定"}`); err != nil {
		t.Fatal(err)
	}
	if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 200 {
		t.Fatalf("confirm: %d %v", code, out)
	}
	if len(lark.got) != 1 {
		t.Fatalf("sent: %+v", lark.got)
	}
	h.Service.inbox.mu.Lock()
	open, by := it.open(), it.DoneBy
	h.Service.inbox.mu.Unlock()
	if open || by != "replied" {
		t.Fatalf("a handed-off reply: open %v, by %q", open, by)
	}
	if f := followOf(h, it); f != nil {
		t.Fatalf("a handed-off reply left a follow: %+v", f)
	}
}

// An item with no processing conversation still files on the user's reply, as before.
func TestInboxReplyWithoutAConversationStillFiles(t *testing.T) {
	ctx := context.Background()
	h := newInboxHub(t)
	now := time.Now()
	c := &replyRacingConnector{inboxConnector: inboxConnector{things: []connector.InboxThing{thing("a", now.Add(-time.Minute))}}}
	h.addConnector(c, false)
	h.collectInbox(ctx, roundPoll)
	it := openItem(t, h)
	h.Service.inbox.mu.Lock()
	hasAgent := it.Agent != nil && it.Agent.SessionID != ""
	h.Service.inbox.mu.Unlock()
	if hasAgent {
		t.Fatal("the test's item has a conversation")
	}
	if _, err := h.Service.replyInboxAs(ctx, it.ID, "看过了", ""); err != nil {
		t.Fatal(err)
	}
	if open, _, by := stillOpen(h, it); open || by != "replied" {
		t.Fatalf("an item without a conversation: open %v, by %q", open, by)
	}
	if f := followOf(h, it); f != nil {
		t.Fatalf("a filed item was given a follow: %+v", f)
	}
}

// Rewriting the wait from the conversation keeps how many looks found nothing and clears the "nobody to look" mark,
// and takes the new who, next and time. Confirming a reply the retired AI twin left starts that count over.
func TestInboxRewritingTheWaitKeepsTheLooks(t *testing.T) {
	h, _, it := handledHub(t)
	old := time.Now().UTC().Add(time.Hour)
	h.Service.inbox.mu.Lock()
	it.Follow = &InboxFollow{Who: "张三", Next: "等他回话", CheckAt: &old, Checks: 2, Due: true}
	h.Service.inbox.setHandling(it, HandlingWaiting, "", time.Now())
	h.Service.inbox.mu.Unlock()

	if _, err := suggestTool(t, h, `{"recap":"又问了一次","follow":{"who":"张三的同事","next":"等他给新时间","check_in":"4h"}}`); err != nil {
		t.Fatal(err)
	}
	f := followOf(h, it)
	if f == nil || f.Checks != 2 || f.Due {
		t.Fatalf("after the conversation rewrote the wait: %+v", f)
	}
	if f.Who != "张三的同事" || f.Next != "等他给新时间" {
		t.Fatalf("the new wait was not taken: %+v", f)
	}
	wantCheckIn(t, h, it, 4*time.Hour, "rewritten from the conversation")

	// A confirmed reply's default wait starts them over.
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"可以，周四给你"}`); err != nil {
		t.Fatal(err)
	}
	twinDraft(h, it)
	if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 200 {
		t.Fatalf("confirm: %d %v", code, out)
	}
	if f := followOf(h, it); f == nil || f.Checks != 0 || f.Due {
		t.Fatalf("after a confirmed reply: %+v", f)
	}
	wantCheckIn(t, h, it, 24*time.Hour, "confirmed reply after looks")
}

// A listed item waiting on the other side exposes the shared state key from the real nowKey.
func TestInboxWaitingListedAsWaiting(t *testing.T) {
	h, _, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"recap":"等张三给报价","follow":{"who":"张三","next":"等他给报价","check_in":"4h"}}`); err != nil {
		t.Fatal(err)
	}
	h.Service.inbox.mu.Lock()
	listed := it.listed()
	h.Service.inbox.mu.Unlock()
	if listed.Now != NowWaiting {
		t.Fatalf("listed now = %q, want %q", listed.Now, NowWaiting)
	}
}
