package program

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/sdk/go/exttest"
	"github.com/nwverse/persona/sdk/go/wire"
	gh "github.com/nwverse/persona/server/extensions/github"
)

// The connector moving from one GitHub account to another (#7832): what was read as the first is retired, never
// answered or served as the second, by whichever way the account changes. Every test here runs two accounts
// against one fake GitHub.

const (
	tokenA  = "gho_exampleaccounta00000000000000000000001"
	tokenA2 = "gho_exampleaccounta00000000000000000000002" // account A's next token
	tokenB  = "gho_exampleaccountb00000000000000000000001"
	loginA  = "alice-a"
	loginB  = "bob-b"

	thread12 = "example-org/example-repo#12"
	issue12  = "/repos/example-org/example-repo/issues/12"
)

// twoAccounts is a GitHub that knows who each token is: every account has its own unread notifications and its
// own view of the paths it may read. It notes what was asked as whom, and can keep one answer back (hold).
type twoAccounts struct {
	srv *httptest.Server

	mu      sync.Mutex
	logins  map[string]string            // token -> login; a token not here is refused (401)
	feeds   map[string]string            // login -> its unread notifications (JSON)
	visible map[string]map[string]string // login -> path -> what it reads there (JSON)
	since   map[string][]string          // login -> the If-Modified-Since of each of its notification reads
	reads   map[string]int               // "login path" -> GETs answered
	posted  []string                     // "token path body" of every POST
	held    map[string]*heldAnswer       // "token path" -> the next answer to it waits
	wrote   chan struct{}                // a POST arrived (never blocks: one is kept)
}

// heldAnswer is one answer kept back: entered closes when the request has arrived, let lets it go on.
type heldAnswer struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *heldAnswer) let() { h.once.Do(func() { close(h.release) }) }

func newTwoAccounts(t *testing.T) *twoAccounts {
	f := &twoAccounts{
		logins:  map[string]string{tokenA: loginA, tokenA2: loginA, tokenB: loginB},
		feeds:   map[string]string{},
		visible: map[string]map[string]string{loginA: {}, loginB: {}},
		since:   map[string][]string{},
		reads:   map[string]int{},
		held:    map[string]*heldAnswer{},
		wrote:   make(chan struct{}, 1),
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *twoAccounts) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/" { // a node's port probe (node/ports.go), not this test's client
		http.NotFound(w, r)
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	h := f.held[tok+" "+r.URL.Path]
	delete(f.held, tok+" "+r.URL.Path)
	f.mu.Unlock()
	if h != nil {
		close(h.entered)
		select {
		case <-h.release:
		case <-r.Context().Done():
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	login, ok := f.logins[tok]
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		return
	}
	w.Header().Set("X-RateLimit-Limit", "5000")
	w.Header().Set("X-RateLimit-Remaining", "4000")
	switch {
	case r.URL.Path == "/user":
		_, _ = w.Write([]byte(`{"login":"` + login + `"}`))
	case r.Method == http.MethodPost:
		b, _ := io.ReadAll(r.Body)
		f.posted = append(f.posted, tok+" "+r.URL.Path+" "+string(b))
		select {
		case f.wrote <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	case f.visible[login][r.URL.Path] != "":
		f.reads[login+" "+r.URL.Path]++
		w.Header().Set("ETag", `"`+login+`"`)
		_, _ = w.Write([]byte(f.visible[login][r.URL.Path]))
	case strings.HasSuffix(r.URL.Path, "/comments") || strings.HasSuffix(r.URL.Path, "/reviews"):
		_, _ = w.Write([]byte(`[]`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}
}

// hold keeps the next answer to path asked with token back until let, or until the test ends.
func (f *twoAccounts) hold(t *testing.T, token, path string) *heldAnswer {
	h := &heldAnswer{entered: make(chan struct{}), release: make(chan struct{})}
	f.mu.Lock()
	f.held[token+" "+path] = h
	f.mu.Unlock()
	t.Cleanup(h.let) // before the server closes: a failed assertion must not leave it waiting
	return h
}

// revoke makes GitHub refuse token from now on.
func (f *twoAccounts) revoke(token string) {
	f.mu.Lock()
	delete(f.logins, token)
	f.mu.Unlock()
}

func (f *twoAccounts) posts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.posted...)
}

// connector is a connector reading a computer's gh login, which hands out tokens in turn, signed in with the first.
func (f *twoAccounts) connector(t *testing.T, tokens ...string) *connector {
	c, _ := f.session(t, nil, tokens...)
	if _, err := gh.Resolve(t.Context(), false, gh.Ask, c.tokenNow, c.identify); err != nil || c.current().Login() != f.logins[tokens[0]] {
		t.Fatalf("sign-in: %s %v", c.current().Login(), err)
	}
	return c
}

// The selected computer returns its next synthetic credential on refresh.
// Other computers keep their own stable logins.
func (f *twoAccounts) session(t *testing.T, kept *checkpoints, tokens ...string) (*connector, *exttest.Host) {
	t.Helper()
	c, h := testSession(t, f.srv.URL)
	if kept != nil {
		kept.bind(h)
	}
	var mu sync.Mutex
	h.Answer("connector.credentials.gh_token", func(raw json.RawMessage) (any, error) {
		var p wire.ConnectorGhTokenParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		tok := machineTokens[p.Machine]
		if p.Machine == "first" {
			tok = tokens[0]
			if len(tokens) > 1 {
				tokens = tokens[1:]
			}
		}
		return wire.ConnectorGhToken{Token: tok}, nil
	})
	if len(tokens) > 0 {
		if _, err := c.setAuth(t.Context(), wire.ConnectorAuthSource{Source: "machine", Machine: "first"}); err != nil {
			t.Fatal(err)
		}
	}
	return c, h
}

var machineTokens = map[string]string{"alpha": tokenA, "alpha-renewed": tokenA2, "beta": tokenB}

func switchTo(c *connector, token string) {
	ctx := context.Background()
	for machine, credential := range machineTokens {
		if credential == token {
			_, _ = c.setAuth(ctx, wire.ConnectorAuthSource{Source: "machine", Machine: machine})
			break
		}
	}
	_, _ = gh.Resolve(ctx, false, gh.Ask, c.tokenNow, c.identify)
}

func accountStatus(c *connector) wire.ConnectorStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// await is what ch gives, within a bound.
func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// An out-of-order /user answer: a check of A's token is still waiting for GitHub when the user chooses B, whose
// check answers first. A's answer, arriving last, must not put A back as the account in use.
func TestLateUserAnswerDoesNotRestoreTheAccount(t *testing.T) {
	f := newTwoAccounts(t)
	c := f.connector(t, tokenA)
	ctx := context.Background()

	h := f.hold(t, tokenA, "/user")
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		_, _ = gh.Resolve(ctx, false, gh.Ask, c.tokenNow, c.identify)
	}()
	await(t, h.entered, "A's check to reach GitHub")
	switchTo(c, tokenB)
	h.let()
	await(t, checked, "A's check to return")

	if st := accountStatus(c); st.State != wire.ConnectorStateOk || st.Account != loginB {
		t.Errorf("A's late /user answer changed the status: %+v", st)
	}
}
