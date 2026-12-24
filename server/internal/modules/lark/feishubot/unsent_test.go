package feishubot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/rpc"
)

// An error says whether the message may have gone out all the same (rpc.ErrNotSent: surely not). Everything after a
// request Feishu may have taken leaves that open, however the last try failed.
func TestSendErrorTellsWhetherItMayHaveLanded(t *testing.T) {
	const (
		lost  = -1 // the connection breaks before an answer
		empty = "" // a gateway's, with no body
	)
	type answer struct {
		status int
		body   string
	}
	const token = `{"code":0,"tenant_access_token":"tok","expire":7200}`
	for _, tc := range []struct {
		name          string
		tokens, sends []answer // the last one repeats
		unsent        bool
	}{
		{"no credential: 403 with no body", []answer{{403, empty}}, nil, true},
		{"no credential: a server failure", []answer{{502, empty}}, nil, true},
		{"no credential: no answer", []answer{{lost, empty}}, nil, true},
		{"a gateway turns the message away", []answer{{200, token}}, []answer{{403, empty}}, true},
		{"the token is dead and there is no other", []answer{{200, token}, {403, empty}}, []answer{{400, `{"code":99991663}`}}, true},
		{"the chat has its messages for now", []answer{{200, token}}, []answer{{400, `{"code":230020}`}}, true},
		{"too many calls", []answer{{200, token}}, []answer{{429, `{"code":99991400}`}}, true},
		{"no answer to the message", []answer{{200, token}}, []answer{{lost, empty}}, false},
		{"a gateway gives up on the message", []answer{{200, token}}, []answer{{504, empty}}, false},
		{"the message times out", []answer{{200, token}}, []answer{{408, empty}}, false},
		{"no answer, then turned away", []answer{{200, token}}, []answer{{lost, empty}, {403, empty}}, false},
		{"no answer, then too many calls", []answer{{200, token}}, []answer{{lost, empty}, {400, `{"code":230020}`}}, false},
		{"no answer, then the token is dead and there is no other", []answer{{200, token}, {403, empty}},
			[]answer{{lost, empty}, {400, `{"code":99991663}`}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tokens, sends atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				list, n := tc.sends, &sends
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					list, n = tc.tokens, &tokens
				}
				a := list[min(int(n.Add(1)), len(list))-1]
				if a.status == lost {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(a.status)
				_, _ = w.Write([]byte(a.body))
			}))
			t.Cleanup(srv.Close)
			unhurried(t)
			_, err := New("cli_x", "secret", srv.URL).Send(context.Background(), "chat_id", "synthetic-chat", TypeText, TextContent("synthetic text"), "synthetic-uuid")
			if err == nil || errors.Is(err, rpc.ErrNotSent) != tc.unsent {
				t.Fatalf("%v; surely not sent %v, want %v", err, errors.Is(err, rpc.ErrNotSent), tc.unsent)
			}
			if tc.sends == nil && sends.Load() != 0 {
				t.Fatalf("%d requests went out without a credential", sends.Load())
			}
		})
	}
	t.Run("no connection", func(t *testing.T) {
		c, srv, _, _ := retryAPIClient(t, func(http.ResponseWriter, *http.Request, *atomic.Int32) {})
		if _, err := c.tenantToken(context.Background(), false); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		if _, err := c.Send(context.Background(), "chat_id", "synthetic-chat", TypeText, TextContent("synthetic text"), "synthetic-uuid"); !errors.Is(err, rpc.ErrNotSent) {
			t.Fatalf("%v, want one that says nothing was sent", err)
		}
	})
}

// unhurried has a call's retries go at once.
func unhurried(t *testing.T) {
	prev := callSleep
	callSleep = func(context.Context, time.Duration) error { return nil }
	t.Cleanup(func() { callSleep = prev })
}
