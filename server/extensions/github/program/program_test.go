package program

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/sdk/go/exttest"
	"github.com/nwverse/persona/sdk/go/wire"
	gh "github.com/nwverse/persona/server/extensions/github"
)

func TestProtocol(t *testing.T) {
	p := New()
	h := exttest.Start(t, p.Manifest, exttest.Serve(t, p))
	params := wire.ConnectorParams{Contribution: id}
	var m wire.ConnectorManifest
	if err := h.Call("connector.manifest", params, &m); err != nil || m.ID != id || m.Protocol != 2 || !slices.Equal(m.Unlisted, []string{gh.SnapshotTool}) {
		t.Fatalf("manifest %v, %v", m, err)
	}
	for _, retired := range []string{"inbox", "archive", "threads", "settle", "options", "events"} {
		if slices.Contains(m.Capabilities, retired) {
			t.Errorf("GitHub still offers %s", retired)
		}
	}
	for _, kept := range []string{"login", "tools", "actions", "recall", "catalog"} {
		if !slices.Contains(m.Capabilities, kept) {
			t.Errorf("missing %s", kept)
		}
	}
	var read wire.ConnectorTools
	if err := h.Call("connector.tools.list", params, &read); err != nil {
		t.Fatal(err)
	}
	for _, name := range append(gh.ReadNames(), gh.SnapshotTool) {
		if !slices.ContainsFunc(read.Tools, func(tool wire.ConnectorTool) bool { return tool.Name == name && json.Valid(tool.InputSchema) }) {
			t.Fatal(name)
		}
	}
	var catalog wire.ConnectorCatalog
	if err := h.Call("connector.catalog.list", params, &catalog); err != nil || len(catalog.Sources) != 1 || len(catalog.Sources[0].Tools) != 4 {
		t.Fatalf("catalog: %v", err)
	}
	for _, tool := range catalog.Sources[0].Tools {
		if !tool.ReadOnly || tool.Name == gh.SnapshotTool {
			t.Fatal(tool.Name)
		}
	}
	var a wire.ConnectorAuth
	if err := h.Call("connector.auth.set", wire.ConnectorAuthSource{Contribution: id, Source: gh.SourceDevice}, &a); err != nil || a.Source != gh.SourceDevice {
		t.Fatal(err)
	}
	var actions wire.ConnectorTools
	if err := h.Call("connector.actions.list", params, &actions); err != nil || len(actions.Tools) != 0 {
		t.Fatalf("actions before login: %v, %v", actions, err)
	}
	if err := h.Call("connector.tools.list", wire.ConnectorParams{Contribution: "other"}, &read); err == nil {
		t.Fatal("served a foreign contribution")
	}
}

func TestSingleWritePerRequest(t *testing.T) {
	var calls atomic.Int32
	var w writes[wire.ConnectorCallResult]
	var wg sync.WaitGroup
	unknown := errors.New("unknown outcome")
	for range 20 {
		wg.Go(func() {
			result, err := w.do("first", func() (wire.ConnectorCallResult, error) {
				calls.Add(1)
				return wire.ConnectorCallResult{MessageRef: "42"}, unknown
			})
			if result.MessageRef != "42" || !errors.Is(err, unknown) {
				t.Error("lost first outcome")
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
}

func TestMachineGrant(t *testing.T) {
	c := &connector{}
	_, err := c.setAuth(context.Background(), wire.ConnectorAuthSource{Source: gh.SourceMachine, Machine: "box"})
	if err == nil {
		t.Fatal("asked for a computer token without permission")
	}
}

// A disabled connector can be started solely for logout. It receives no
// startup replay and must not start a watcher or discard its history.
func TestLogoutBeforeAuthReplay(t *testing.T) {
	p := New()
	h := exttest.StartWith(t, p.Manifest, exttest.Serve(t, p), func(init *wire.InitializeParams) {
		init.Active = map[string][]string{"connectors": {}}
	})
	h.Answer("connector.secrets.load", func(json.RawMessage) (any, error) {
		raw := []byte(`{"token":"synthetic-device","account":{"login":"example","epoch":7},"inbox_messages":{"example/repo#12":{"last":"old#7"}}}`)
		return wire.ConnectorSecret{Data: base64.StdEncoding.EncodeToString(raw)}, nil
	})
	if err := h.Call("connector.logout", wire.ConnectorParams{Contribution: id}, nil); err != nil {
		t.Fatal(err)
	}
	var got login
	if err := json.Unmarshal(h.Secret(id), &got); err != nil || got.Token != "" || got.Account == nil || got.Account.Epoch != 7 || got.InboxMessages["example/repo#12"].Last != "old#7" {
		t.Fatalf("logout failed to retain the checkpoint: %v", err)
	}
}
