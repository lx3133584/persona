package nodeupdate_test

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/update/lineage"
)

// A node says that its build contains the manager's only when its own list proves it: the manager then offers no
// update. Asked about a build it does not know, or about none, it says nothing.
func TestNodeInfoSaysWhichManagerBuildItContains(t *testing.T) {
	const (
		own, contained = "v0.21.0-513-g3fb1621e16-202612242311", "v0.22.0-151-g59c82aaf12-202612250010"
		other          = "v0.22.0-152-g0fc01779a0-202612250200"
	)
	list, err := lineage.New("3fb1621e16ce0000000000000000000000000000", []string{"59c82aaf12490000000000000000000000000000"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := lineage.Own
	lineage.Own = func() *lineage.Commits { return list }
	t.Cleanup(func() { lineage.Own = old })
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PERSONA_HOME", filepath.Join(home, ".persona"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	n, err := node.New(own)
	if err != nil {
		t.Fatal(err)
	}
	managerIn, nodeOut := io.Pipe()
	nodeIn, managerOut := io.Pipe()
	manager := rpc.New("m", managerOut)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{}, 2)
	go func() { _ = n.Serve(ctx, nodeIn, nodeOut, nil); done <- struct{}{} }()
	go func() { _ = manager.Serve(ctx, managerIn); done <- struct{}{} }()
	t.Cleanup(func() {
		cancel()
		for _, c := range []io.Closer{managerIn, nodeOut, nodeIn, managerOut} {
			_ = c.Close()
		}
		<-done
		<-done
	})
	for asked, want := range map[string]string{contained: contained, own: own, other: "", "": ""} {
		var info proto.NodeInfo
		if err := manager.Call(ctx, "node.info", nodeproto.NodeInfoQuery{ManagerBuild: asked}, &info); err != nil {
			t.Fatal(err)
		}
		if info.Version != own || info.ContainsBuild != want {
			t.Errorf("asked about %q: %q contains %q, want %q", asked, info.Version, info.ContainsBuild, want)
		}
	}
}
