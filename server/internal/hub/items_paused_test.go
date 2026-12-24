package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// pausedReads is the manager's refusal while a computer leaves conversation reads unanswered.
func pausedReads() *rpc.Error {
	return &rpc.Error{Code: proto.CodeNodeReadsPaused, Message: "the computer is not answering conversation reads",
		Data: json.RawMessage(`{"delivered":"none","retryable":true,"retry_after_ms":3200,"machine_name":"Studio Mac"}`)}
}

func getItems(t *testing.T, h *Hub, m *Machine, query string, lang i18n.Lang) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/m1/s1/items?"+query, nil)
	r.SetPathValue("sid", "s1")
	rec := httptest.NewRecorder()
	h.sessionItems(apierr.WithMachine(langRecorder{rec, lang}, "Studio Mac"), r, m)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %s: %v", query, rec.Body, err)
	}
	return rec, body
}

// While the manager holds a computer's conversation reads back, the apps get a refusal they can retry, with when, in a
// sentence that names the computer: over HTTP a 503 with Retry-After, over the socket an error frame. Neither is a
// page: nothing in it says that no message came or how far the conversation was read.
func TestPausedItemsReadsAnswerAsRetryable(t *testing.T) {
	h := newTestHub(t)
	m := newPipedMachine(t, func(context.Context, string, json.RawMessage) (any, error) { return nil, pausedReads() })
	m.hub = h
	notAPage := func(what string, body map[string]any) {
		t.Helper()
		if body["code"] != proto.CodeNodeReadsPaused || body["retryable"] != true || body["delivered"] != "none" || body["retry_after_ms"] != 3200.0 {
			t.Errorf("%s: %v", what, body)
		}
		for _, field := range []string{"items", "to_seq", "from_seq", "history", "has_more", "more_after", "fallback"} {
			if v, ok := body[field]; ok {
				t.Errorf("%s says %s=%v", what, field, v)
			}
		}
	}
	for _, query := range []string{"turns=2", "after_seq=7&lazy_images=1", "before_seq=40&turns=2", "user_inputs=1"} {
		for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
			rec, body := getItems(t, h, m, query, lang)
			notAPage(query, body)
			want := i18n.T(lang, "apierr-apierr.computer_reads_paused", i18n.Args{"machine": "Studio Mac"})
			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "4" || body["user_message"] != want ||
				!strings.Contains(want, "Studio Mac") {
				t.Errorf("%s in %s: %d, Retry-After %q, %v", query, lang, rec.Code, rec.Header().Get("Retry-After"), body)
			}
		}
	}
	for _, since := range []int{0, 7} {
		c := &client{out: make(chan []byte, 8), subs: map[[2]string]bool{}}
		h.sendBacklog(context.Background(), c, m, "s1", since)
		if len(c.out) != 1 {
			t.Fatalf("since %d: %d frames, want the error alone", since, len(c.out))
		}
		var frame map[string]any
		if err := json.Unmarshal(<-c.out, &frame); err != nil {
			t.Fatal(err)
		}
		notAPage("the frame", frame)
		if frame["type"] != "error" || frame["session_id"] != "s1" || !strings.Contains(frame["user_message"].(string), "Studio Mac") {
			t.Errorf("since %d: %v", since, frame)
		}
	}
}

// An Agent conversation the hub kept a page of: its newest page still opens, marked as behind, but a read of what came
// after the last item is refused, not answered with nothing new.
func TestPausedItemsReadsDoNotClaimNothingCame(t *testing.T) {
	h := newTestHub(t)
	var mu sync.Mutex
	paused := false
	m := newPipedMachine(t, func(_ context.Context, _ string, _ json.RawMessage) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		if paused {
			return nil, pausedReads()
		}
		return map[string]any{"items": []proto.Item{{ID: "i7", Seq: 7, Role: "assistant", Kind: proto.KindText, Text: "hello"}},
			"history": "h1", "from_seq": 6, "to_seq": 7, "has_more": true}, nil
	})
	m.hub = h
	rev := func(rev int64) {
		m.mu.Lock()
		m.sessions = []proto.Session{{SessionID: "s1", Agent: "claude", Rev: rev}}
		m.mu.Unlock()
	}
	rev(1)
	if rec, body := getItems(t, h, m, "turns=2&lazy_images=1", i18n.En); rec.Code != http.StatusOK || body["to_seq"] != 7.0 {
		t.Fatalf("the first page: %d %v", rec.Code, body)
	}
	mu.Lock()
	paused = true
	mu.Unlock()
	rev(2) // something came after it
	rec, body := getItems(t, h, m, "after_seq=7&lazy_images=1", i18n.En)
	if rec.Code != http.StatusServiceUnavailable || body["code"] != proto.CodeNodeReadsPaused || body["items"] != nil || body["to_seq"] != nil {
		t.Fatalf("what came after the last item, while paused: %d %v", rec.Code, body)
	}
	rec, body = getItems(t, h, m, "turns=2&lazy_images=1", i18n.En)
	if rec.Code != http.StatusOK || body["fallback"] != true || body["partial"] != true || body["to_seq"] != 7.0 {
		t.Fatalf("the newest page the hub kept, while paused: %d %v", rec.Code, body)
	}
}

// The hub tells the manager who a conversation read is for.
func TestItemsReadsSayWhoAsked(t *testing.T) {
	for platform, want := range map[string]devicewire.ReadSource{
		"web": devicewire.ReadSourceWeb, "ios": devicewire.ReadSourcePhone, "watchos": devicewire.ReadSourcePhone,
		"visionos": devicewire.ReadSourcePhone, "android": devicewire.ReadSourcePhone, "harmony": devicewire.ReadSourcePhone,
		"macos": devicewire.ReadSourceOther, "unknown": devicewire.ReadSourceOther, "": devicewire.ReadSourceOther,
	} {
		if got := readSourceOf(platform); got != want {
			t.Errorf("%q reads as %q, want %q", platform, got, want)
		}
	}
	h := newTestHub(t)
	var asked []devicewire.ReadSource
	m := newMachine(h, MachineConfig{ID: "m1", Name: "m1"})
	m.peer = sourcePeer{func(ctx context.Context) { asked = append(asked, devicewire.ReadSourceOf(ctx)) }}
	for _, client := range []string{"web/1", "ios/1", ""} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/m1/s1/items?turns=2", nil)
		r.SetPathValue("sid", "s1")
		r.Header.Set("X-Persona-Client", client)
		h.sessionItems(httptest.NewRecorder(), r, m)
	}
	c := &client{out: make(chan []byte, 8), subs: map[[2]string]bool{}, traffic: trafficAttribution{platform: "ios"}}
	h.sendBacklog(context.Background(), c, m, "s1", 0)
	want := []devicewire.ReadSource{devicewire.ReadSourceWeb, devicewire.ReadSourcePhone, devicewire.ReadSourceOther, devicewire.ReadSourcePhone}
	if len(asked) != len(want) {
		t.Fatalf("asked by %q, want %q", asked, want)
	}
	for i := range want {
		if asked[i] != want[i] {
			t.Errorf("asked by %q, want %q", asked, want)
		}
	}
}

// sourcePeer is a computer's connection that shows a test each call's context and answers none.
type sourcePeer struct{ called func(context.Context) }

func (p sourcePeer) Call(ctx context.Context, _ string, _, _ any) error {
	p.called(ctx)
	return pausedReads()
}
func (sourcePeer) Notify(string, any) error { return nil }
func (sourcePeer) Done() <-chan struct{}    { return nil }
func (sourcePeer) Close(error)              {}
