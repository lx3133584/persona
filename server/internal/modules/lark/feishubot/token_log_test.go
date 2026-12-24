package feishubot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// answering is an HTTP client on which every request takes 120 ms and gets what answer says.
type answering func() (status int, body string, err error)

func (a answering) RoundTrip(r *http.Request) (*http.Response, error) {
	<-time.After(120 * time.Millisecond)
	status, body, err := a()
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

const tokenBody = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`

// logged is a client of app cli_x as the bot's connection makes it, and its log.
func logged(answer answering) (*Client, *[]string) {
	c, lines := New("cli_x", "synthetic-secret", DomainFeishu).WithHTTP(&http.Client{Transport: answer}), &[]string{}
	NewConn(c, nil, func(format string, args ...any) { *lines = append(*lines, fmt.Sprintf(format, args...)) })
	return c, lines
}

// Each exchange for a token leaves one line: the app, how long it took and how it failed, without the secret, the token
// or anything of the answer's body.
func TestTokenExchangeIsLogged(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		err    error
		want   string
	}{
		{"had", 200, tokenBody, nil, "got an access token for app cli_x in 120ms"},
		{"403 with no body", 403, "", nil, "no access token for app cli_x: HTTP 403, empty body, in 120ms"},
		{"a gateway's page", 502, "<html>synthetic-body</html>", nil, "HTTP 502, body not empty, not an answer of Feishu's, in 120ms"},
		{"refused by Feishu", 200, `{"code":10003,"msg":"synthetic-body"}`, nil, "HTTP 200, body not empty, code 10003, in 120ms"},
		{"no answer", 0, "", errors.New("connection reset"), "no answer (connection reset), in 120ms"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, lines := logged(func() (int, string, error) { return c.status, c.body, c.err })
				_, err := client.tenantToken(t.Context(), false)
				if (err == nil) != (c.body == tokenBody) || len(*lines) != 1 || !strings.Contains((*lines)[0], c.want) {
					t.Fatalf("%v, logged %q, want one line with %q", err, *lines, c.want)
				}
				if strings.Contains((*lines)[0], "synthetic") {
					t.Fatalf("logged %q", (*lines)[0])
				}
			})
		})
	}
	t.Run("a token source", func(t *testing.T) {
		client, lines := logged(nil)
		client.tokens = &fakeTokens{err: errors.New("synthetic words")}
		if _, err := client.tenantToken(t.Context(), false); err == nil || len(*lines) != 1 || !strings.Contains((*lines)[0], "cli_x: the token source gave none") ||
			strings.Contains((*lines)[0], "synthetic") {
			t.Fatalf("%v, logged %q", err, *lines)
		}
	})
}

// A token from the cache leaves no line, and an hour and a half of failures a few: the first, one every ten minutes, and
// the token that ends them, which says how many there were.
func TestTokenLogStaysShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		status, body := 200, tokenBody
		client, lines := logged(func() (int, string, error) { return status, body, nil })
		get := func(ctx context.Context) { _, _ = client.tenantToken(ctx, false) }
		for range 50 {
			get(t.Context())
		}
		if len(*lines) != 1 {
			t.Fatalf("logged %q for one exchange and 49 tokens from the cache", *lines)
		}
		<-time.After(2 * time.Hour)
		status, body, *lines = 403, "", nil
		for range 540 { // six a minute for 90 minutes
			get(t.Context())
			<-time.After(10*time.Second - 120*time.Millisecond)
		}
		if n := len(*lines); n < 8 || n > 10 || !strings.Contains((*lines)[n-1], "HTTP 403, empty body") {
			t.Fatalf("%d lines about 540 failures: %q", n, *lines)
		}
		status, body, *lines = 200, tokenBody, nil
		get(t.Context())
		if len(*lines) != 1 || !strings.Contains((*lines)[0], "after 540 failures since ") {
			t.Fatalf("logged %q", *lines)
		}
	})
}
