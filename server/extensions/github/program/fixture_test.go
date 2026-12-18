package program

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/sdk/go/exttest"
	"github.com/nwverse/persona/sdk/go/wire"
	gh "github.com/nwverse/persona/server/extensions/github"
)

// Exercise the real checkpoint and request paths without starting a
// background poll. These tests drive each page and retry explicitly.
func testConnector(t *testing.T, api string) *connector {
	t.Helper()
	c, _ := testSession(t, api)
	c.loaded = true
	c.acct = gh.NewAccount(gh.DefaultSource(""))
	c.acct.Replace(oldToken)
	c.acct.Adopt(c.acct.Generation(), "example-user", "github.com")
	c.status = wire.ConnectorStatus{State: wire.ConnectorStateOk, Account: "example-user"}
	return c
}

func testSession(t *testing.T, api string) (*connector, *exttest.Host) {
	t.Helper()
	c := &connector{}
	p := c.program()
	h := exttest.Start(t, p.Manifest, exttest.Serve(t, p))
	c.api = api
	return c, h
}

const oldToken = "synthetic-token"

func checkLogin(t *testing.T, c *connector) {
	t.Helper()
	// Discard the seeded identity before the fixture's first /user call.
	if c.saved.Account == nil {
		c.acct = gh.NewAccount(gh.DefaultSource(""))
		c.acct.Replace(oldToken)
	}
	if _, err := c.identify(t.Context(), c.current()); err != nil {
		t.Fatal(err)
	}
}

func mediaText(t *testing.T, m wire.ConnectorMedia) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(m.Data)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Keep just the host's secret across program restarts. Every load and save
// still goes over the SDK protocol.
type checkpoints struct {
	data       []byte
	saves      int
	saveErr    error
	beforeSave func()
}

func (s *checkpoints) bind(h *exttest.Host) {
	h.Answer("connector.secrets.load", func(json.RawMessage) (any, error) {
		return wire.ConnectorSecret{Data: base64.StdEncoding.EncodeToString(s.data)}, nil
	})
	h.Answer("connector.secrets.save", func(raw json.RawMessage) (any, error) {
		s.saves++
		if s.beforeSave != nil {
			s.beforeSave()
		}
		if s.saveErr != nil {
			return nil, s.saveErr
		}
		var p wire.ConnectorSecretSaveParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		data, err := base64.StdEncoding.DecodeString(p.Data)
		if err != nil {
			return nil, err
		}
		s.data = data
		return wire.Empty{}, nil
	})
}
