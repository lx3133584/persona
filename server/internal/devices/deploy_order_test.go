package devices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/update/lineage"
	"github.com/nwverse/persona/server/internal/update/updatetest"
)

// A commit and its parent, and a branch of that same parent. The child was built first, from a checkout without the
// latest tag, so its name reads as the older one.
const (
	parentBuild = "v0.22.0-151-g59c82aaf12-202612250010"
	childBuild  = "v0.21.0-513-g3fb1621e16-202612242311"
	forkBuild   = "v0.22.0-152-g0fc01779a0-202612250200"
	// The same two as scripts/release/build_hub_release.py names them, and with changes not committed.
	parentMaster = "master-59c82aaf1249-202612250010"
	childMaster  = "master-3fb1621e16ce-202612242311"
	parentDirty  = "v0.22.0-151-g59c82aaf12-dirty-202612242245"
	childDirty   = "v0.21.0-513-g3fb1621e16-dirty-202612242311"
)

const (
	rootCommit   = "81cd4fb185000000000000000000000000000000"
	parentCommit = "59c82aaf12490000000000000000000000000000"
	childCommit  = "3fb1621e16ce0000000000000000000000000000"
	forkCommit   = "0fc01779a0000000000000000000000000000000"
)

// listOf is the list of commits the build called name carries.
func listOf(t *testing.T, name string) *lineage.Commits {
	t.Helper()
	head, ancestors := "", []string{rootCommit}
	switch {
	case strings.Contains(name, "-dirty-"):
		return nil
	case strings.Contains(name, parentCommit[:10]):
		head = parentCommit
	case strings.Contains(name, childCommit[:10]):
		head, ancestors = childCommit, append(ancestors, parentCommit)
	case strings.Contains(name, forkCommit[:10]):
		head, ancestors = forkCommit, append(ancestors, parentCommit)
	default:
		t.Fatalf("no such build here: %s", name)
	}
	c, err := lineage.New(head, ancestors, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// hubMadeFrom makes this manager a build of commit, which is also what the builds with these plain names are.
func hubMadeFrom(t *testing.T, commit string, names ...string) {
	t.Helper()
	list, old := plainlyNamed(commit, names...), lineage.Own
	lineage.Own = func() *lineage.Commits { return list }
	t.Cleanup(func() { lineage.Own = old })
}

// hubIs makes this manager the build called name.
func hubIs(t *testing.T, name string) {
	list, old := listOf(t, name), lineage.Own
	lineage.Own = func() *lineage.Commits { return list }
	t.Cleanup(func() { lineage.Own = old })
}

// runs makes m's node the build called name, connected to the hub built as hub. A node from before the question does
// not say what its build contains.
func runs(t *testing.T, m *Machine, name, hub string, says bool) {
	t.Helper()
	contains := ""
	if says && listOf(t, name).Contains(name, hub) {
		contains = hub
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.info.Version, m.info.ContainsBuild = name, contains
}

// yes is what an app sends when the user, shown these two builds, said to replace the one with the other.
func yes(version, target string) string {
	return fmt.Sprintf(`{"asks":true,"confirmed":{"node_version":%q,"node_target":%q}}`, version, target)
}

const showedAnUpdate = `{"asks":true}` // the app showed an ordinary update

// orderFixture is a linked computer that runs the build node, and a hub of the build hub with its own build ready to
// be sent there.
func orderFixture(t *testing.T, hub, node string) (*Devices, *Machine, *updatingNode) {
	t.Helper()
	hubIs(t, hub)
	isolateNodeBinaries(t)
	h, m, n, _ := linkedDeployFixture(t, kindLink)
	h.cfg.HubVersion = hub
	h.opts.Store = newMemStore()
	expected := placeBuild(t, hub)
	n.mu.Lock()
	n.expected, n.target = expected, hub
	n.mu.Unlock()
	runs(t, m, node, hub, true)
	m.mu.Lock()
	info := m.info
	m.mu.Unlock()
	if target, known := h.resolvedTargetKnown(t.Context(), info); !known || target != hub {
		t.Fatalf("the fixture's build: %q, known %v", target, known)
	}
	return h, m, n
}

func packagePath() string { return filepath.Join(nodeBinaryDir(), "personad-linux-amd64") }

// placeBuild puts the build called name where the hub takes what it sends from.
func placeBuild(t *testing.T, name string) []byte {
	t.Helper()
	if err := os.MkdirAll(nodeBinaryDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, updatetest.VersionedProgram(t, "personad", "linux", "amd64", name), packagePath())
	b, err := os.ReadFile(packagePath())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// anotherBuildIsPlaced replaces the hub's package by a pinned build of another version.
func anotherBuildIsPlaced(t *testing.T, name string) {
	t.Helper()
	placeBuild(t, name)
	if err := os.WriteFile(packagePath()+".version", []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func begun(n *updatingNode) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.begin
}

// wireMachine is m as the apps read it.
func wireMachine(t *testing.T, m *Machine) map[string]any {
	t.Helper()
	b, err := json.Marshal(m.snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func redeploy(t *testing.T, h *Devices, body string) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/machines/example-node/deploy", strings.NewReader(body))
	h.Handler(http.NotFoundHandler()).ServeHTTP(w, r)
	var v map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	return w.Code, v
}

// Each pair both ways round: only a hub whose build contains the computer's offers an ordinary update and makes it by
// itself; a computer whose build contains the hub's needs none; the rest is said to be unclear and left to the user.
func TestAnUpdateIsWhatContainsTheRunningBuild(t *testing.T) {
	for _, tc := range []struct {
		what, hub, node string
		order           string
	}{
		{"parent to child, other tags", childBuild, parentBuild, "older"},
		{"child to parent, other tags", parentBuild, childBuild, "newer"},
		{"one branch to the other", childBuild, forkBuild, "unclear"},
		{"the other branch to the one", forkBuild, childBuild, "unclear"},
		{"parent to child, the release script's names", childMaster, parentMaster, "older"},
		{"child to parent, the release script's names", parentMaster, childMaster, "newer"},
		{"changes not committed on the computer", childBuild, parentDirty, "unclear"},
		{"changes not committed on the hub", childDirty, parentBuild, "unclear"},
		{"changes not committed on the hub, over a newer build", parentDirty, childBuild, "unclear"},
		{"the hub's own build", childBuild, childBuild, ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h, m, n := orderFixture(t, tc.hub, tc.node)
			s := wireMachine(t, m)
			offered, target := tc.order == "older" || tc.order == "unclear", ""
			if tc.order != "" {
				target = tc.hub
			}
			if got, _ := s["node_build_order"].(string); got != tc.order || (s["node_mismatch"] == true) != offered {
				t.Errorf("order %q, offered %v; want %q, %v", got, s["node_mismatch"], tc.order, offered)
			}
			if got, _ := s["node_target"].(string); got != target {
				t.Errorf("target %q, want %q", got, target)
			}
			m.updateOnConnect(t.Context())
			h.updateNodes(t.Context())
			want := 0
			if tc.order == "older" {
				want = 1
				waitMachine(t, m, 10*time.Second, func(s proto.Machine) bool { return !s.Deploying && s.NodeVersion == tc.hub })
			}
			if after := m.snapshot(); begun(n) != want || after.Deploying || after.DeployError != "" {
				t.Errorf("sent by itself %d times, want %d; %+v", begun(n), want, after)
			}
		})
	}
}

// A node from before the question does not say that its build contains the hub's: it is then unclear, never newer, and
// never an ordinary update.
func TestANodeThatDoesNotSayIsUnclear(t *testing.T) {
	h, m, n := orderFixture(t, parentBuild, childBuild)
	runs(t, m, childBuild, parentBuild, false)
	if s := wireMachine(t, m); s["node_build_order"] != "unclear" || s["node_mismatch"] != true {
		t.Fatalf("order %v, offered %v", s["node_build_order"], s["node_mismatch"])
	}
	m.updateOnConnect(t.Context())
	h.updateNodes(t.Context())
	if begun(n) != 0 || m.snapshot().Deploying {
		t.Fatalf("sent by itself: %d", begun(n))
	}
}

// Which Redeploys go, by what the computer runs and what the app that asks knows. The assistant has nobody to ask.
func TestRedeployNeedsAYesUnlessItIsAnOrdinaryUpdate(t *testing.T) {
	const went, assistant = "", "the assistant"
	for _, tc := range []struct {
		hub, node, body, refused string
	}{
		{childBuild, parentBuild, "", went},
		{childBuild, parentBuild, showedAnUpdate, went},
		{childBuild, parentBuild, yes(parentBuild, childBuild), went},
		{childBuild, parentBuild, assistant, went},

		{parentBuild, childBuild, "", "node_newer"},
		{parentBuild, childBuild, "{}", "node_newer"},
		{parentBuild, childBuild, `{"allow_older":true}`, "node_newer"}, // no yes to any two builds
		{parentBuild, childBuild, showedAnUpdate, "node_builds_changed"},
		{parentBuild, childBuild, yes(childBuild, parentBuild), went},
		{parentBuild, childBuild, assistant, "换回旧版"},

		{childBuild, forkBuild, "", went}, // an app from before the question; docs/operations/node-update.md
		{childBuild, forkBuild, showedAnUpdate, "node_builds_changed"},
		{childBuild, forkBuild, yes(forkBuild, childBuild), went},
		{childBuild, forkBuild, assistant, "不能确认"},
	} {
		t.Run(tc.node+" to "+tc.hub+" "+tc.body, func(t *testing.T) {
			h, m, n := orderFixture(t, tc.hub, tc.node)
			refused := ""
			if tc.body == assistant {
				if err := h.Redeploy(t.Context(), m.cfg.ID); err != nil {
					refused = err.Error()
				}
			} else if code, v := redeploy(t, h, tc.body); code != http.StatusOK {
				refused, _ = v["code"].(string)
				if text, _ := v["error"].(string); code != http.StatusConflict || text == "" {
					t.Errorf("%d %v", code, v)
				}
			}
			if tc.refused != went {
				if s := m.snapshot(); !strings.Contains(refused, tc.refused) || begun(n) != 0 || s.Deploying || s.DeployError != "" {
					t.Fatalf("refused with %q, want %q; begun %d, %+v", refused, tc.refused, begun(n), s)
				}
				return
			}
			s := waitMachine(t, m, 10*time.Second, func(s proto.Machine) bool { return !s.Deploying })
			if refused != "" || begun(n) != 1 || s.NodeVersion != tc.hub || s.DeployError != "" || s.NodeBuildOrder != "" {
				t.Fatalf("refused with %q; begun %d, %+v", refused, begun(n), s)
			}
		})
	}
	h, _, _ := orderFixture(t, parentBuild, childBuild)
	if code, v := redeploy(t, h, `{"confirmed":"yes"}`); code != http.StatusBadRequest {
		t.Fatalf("a malformed yes: %d %v", code, v)
	}
}

// A yes is for the two builds the user was shown: with another build on the computer, or another one to install,
// nothing is sent, and the app is told to ask again.
func TestAYesHoldsForTheTwoBuildsShown(t *testing.T) {
	for what, change := range map[string]func(*testing.T, *Machine){
		"the computer changed": func(t *testing.T, m *Machine) { runs(t, m, forkBuild, parentBuild, true) },
		"the package changed":  func(t *testing.T, _ *Machine) { anotherBuildIsPlaced(t, forkBuild) },
	} {
		t.Run(what+" before the request", func(t *testing.T) {
			h, m, n := orderFixture(t, parentBuild, childBuild)
			change(t, m)
			code, v := redeploy(t, h, yes(childBuild, parentBuild))
			if text, _ := v["error"].(string); code != http.StatusConflict || v["code"] != "node_builds_changed" || !strings.Contains(text, "重新确认") {
				t.Errorf("%d %v", code, v)
			}
			if s := m.snapshot(); begun(n) != 0 || s.Deploying {
				t.Errorf("begun %d, %+v", begun(n), s)
			}
		})
		// The wait for an idle computer, or for the package, can be long.
		t.Run(what+" before the transfer", func(t *testing.T) {
			h, m, n := orderFixture(t, parentBuild, childBuild)
			if err := m.startSaved(t, h, yes(childBuild, parentBuild), func() { change(t, m) }); err == nil || !strings.Contains(err.Error(), "重新确认") || begun(n) != 0 {
				t.Errorf("begun %d, %v", begun(n), err)
			}
		})
	}
	h, m, n := orderFixture(t, parentBuild, childBuild)
	if err := m.startSaved(t, h, yes(childBuild, parentBuild), func() {}); err != nil || begun(n) != 1 {
		t.Fatalf("nothing changed: begun %d, %v", begun(n), err)
	}
}

// startSaved is a linked computer's Redeploy with body, taken by the hub and then stopped before the transfer, where
// meanwhile happens.
func (m *Machine) startSaved(t *testing.T, h *Devices, body string, meanwhile func()) error {
	t.Helper()
	var p proto.MachineDeployParams
	if body != "" {
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
	}
	consent := deployConsent{Confirmed: p.Confirmed, Unasked: !p.Asks && p.Confirmed == nil}
	m.mu.Lock()
	info := m.info
	m.mu.Unlock()
	if err := consent.allows(h.hubVersion(), info); err != nil {
		t.Fatalf("the hub does not take it: %v", err)
	}
	record := nodeDeployRecord{Target: h.hubVersion(), State: "queued", From: info.Version, deployConsent: consent}
	bin := packagePath()
	meanwhile()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return m.performRPCDeployment(ctx, bin, &record)
}

// An ordinary update is looked at again before the transfer too: whoever asked for it did not ask to replace a build
// that came meanwhile. An older app's request goes on as it did, except over a newer build.
func TestTheRunningBuildIsLookedAtAgainBeforeTheTransfer(t *testing.T) {
	for _, tc := range []struct {
		hub, node, body, meanwhile string
		sent                       bool
	}{
		{childBuild, parentBuild, showedAnUpdate, parentMaster, true}, // still in the hub's build
		{childBuild, parentBuild, showedAnUpdate, forkBuild, false},
		{childBuild, parentBuild, "", forkBuild, true},
		{parentBuild, parentMaster, "", childBuild, false},
	} {
		h, m, n := orderFixture(t, tc.hub, tc.node)
		err := m.startSaved(t, h, tc.body, func() { runs(t, m, tc.meanwhile, tc.hub, true) })
		if (err == nil) != tc.sent || (begun(n) == 1) != tc.sent {
			t.Errorf("%+v: begun %d, %v", tc, begun(n), err)
		}
	}
}

// The same for a computer reached over ssh, whose package is downloaded first: what changes meanwhile stops it before
// anything is sent there. (Over tailcat it is the same look, before either way is taken: startDeployOf.)
func TestSSHRedeployLooksAgainAfterTheDownload(t *testing.T) {
	const version = "1.2.3"
	for _, tc := range []struct {
		what, body string
		change     bool
		sent       bool
	}{
		{"nothing changed", yes(childBuild, version), false, true},
		{"the computer changed", yes(childBuild, version), true, false},
		{"an ordinary update, and the computer changed", showedAnUpdate, true, false},
	} {
		t.Run(tc.what, func(t *testing.T) {
			full := updatetest.Program(t, "personad", otherOS, otherArch)
			r := newFakeRelease(t)
			r.publish(t, version, overlapping(version, 8), true, map[string]string{"personad-" + otherOS + "-" + otherArch: full})
			calls := fakeSSH(t)
			d, _, _ := packageDevices(t, version, r.srv.URL)
			d.opts.Store = newMemStore()
			m := newMachine(d, MachineConfig{ID: "example-node", Name: "far", Kind: "ssh", SSHHost: "far.invalid"})
			m.info = proto.NodeInfo{OS: otherOS, Arch: otherArch, Version: childBuild, Protocol: nodeproto.Version,
				ProtocolMin: nodeproto.MinManagerVersion, Capabilities: nodeproto.Announced}
			d.addEntry(m)
			attachExplicitSessionsListPeer(t, m, func(*rpc.Peer) (any, error) { return map[string]any{"sessions": []proto.Session{}}, nil })
			if !strings.Contains(tc.body, "confirmed") { // the computer's build is in the hub's
				hubMadeFrom(t, childCommit, version)
			}
			r.mu.Lock()
			r.delay = 300 * time.Millisecond // the download takes longer than the change below
			r.mu.Unlock()
			if code, v := redeploy(t, d, tc.body); code != http.StatusOK {
				t.Fatalf("%d %v", code, v)
			}
			if tc.change {
				runs(t, m, forkBuild, version, true)
			}
			s := waitMachine(t, m, 30*time.Second, func(s proto.Machine) bool { return !s.Deploying })
			if sent := len(sshCalls(t, calls)) > 0; sent != tc.sent {
				t.Errorf("sent over ssh: %v, want %v; %q", sent, tc.sent, s.DeployError)
			}
			if !tc.sent && !strings.Contains(s.DeployError, "确认") {
				t.Errorf("the card does not say why: %q", s.DeployError)
			}
		})
	}
}

// What was queued for a computer that was away is looked at again when it is back: an automatic update it is no longer
// due is dropped, and a yes that no longer holds is said on its card.
func TestQueuedUpdateLooksAtTheBuildThatCameBack(t *testing.T) {
	queued := nodeDeployRecord{Target: childBuild, State: "queued", Phase: "waiting_idle", Auto: true, From: parentBuild}
	earlier := queued
	earlier.Target = parentBuild
	confirmed := nodeDeployRecord{Target: childBuild, State: "queued", Phase: "waiting_idle", From: parentDirty,
		deployConsent: deployConsent{Confirmed: &proto.NodeBuilds{NodeVersion: parentDirty, NodeTarget: childBuild}}}
	for _, tc := range []struct {
		what, node string
		record     nodeDeployRecord
		begun      int
		says       string
	}{
		{"automatic, still due", parentBuild, queued, 1, ""},
		{"automatic, another branch now", forkBuild, queued, 0, ""},
		{"automatic for an earlier hub, another branch now", forkBuild, earlier, 0, ""},
		{"confirmed, as it was", parentDirty, confirmed, 1, ""},
		{"confirmed, another branch now", forkBuild, confirmed, 0, "重新确认"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h, m, n := orderFixture(t, childBuild, tc.node)
			if err := m.saveDeployRecord(t.Context(), tc.record); err != nil {
				t.Fatal(err)
			}
			m.nodeUpdateConnected(t.Context(), m.peer, m.info)
			if tc.begun > 0 {
				waitMachine(t, m, 10*time.Second, func(s proto.Machine) bool { return !s.Deploying && s.NodeVersion == childBuild })
			}
			if s := m.snapshot(); begun(n) != tc.begun || s.Deploying || !strings.Contains(s.DeployError, tc.says) || tc.says == "" && s.DeployError != "" {
				t.Errorf("begun %d, want %d; %+v", begun(n), tc.begun, s)
			}
			var record nodeDeployRecord
			if found, err := h.opts.Store.Setting(t.Context(), m.deployRecordKey(), &record); err != nil || !found || (record.State == "failed") != (tc.says != "") {
				t.Errorf("record %+v, %v", record, err)
			}
		})
	}
}

// A computer that is away gets an update queued only when it is an ordinary one.
func TestOfflineComputerIsQueuedOnlyAnOrdinaryUpdate(t *testing.T) {
	for node, queued := range map[string]bool{parentBuild: true, forkBuild: false, parentDirty: false} {
		h, m, _ := orderFixture(t, childBuild, node)
		m.mu.Lock()
		m.online = false
		m.mu.Unlock()
		h.updateNodes(t.Context())
		var record nodeDeployRecord
		found, err := h.opts.Store.Setting(t.Context(), m.deployRecordKey(), &record)
		if err != nil || found != queued || found && record.State != "queued" {
			t.Errorf("%s: record %+v, found %v, %v", node, record, found, err)
		}
	}
}

// A failed update stops being news once the computer runs a newer build, unless it was the user who chose the older one.
func TestFailedUpdateIsMootOnANewerBuild(t *testing.T) {
	chosen := deployConsent{Confirmed: &proto.NodeBuilds{NodeVersion: childBuild, NodeTarget: parentBuild}}
	for _, tc := range []struct {
		hub, node string
		consent   deployConsent
		shown     bool
	}{{parentBuild, childBuild, deployConsent{}, false}, {parentBuild, childBuild, chosen, true}, {childBuild, parentBuild, deployConsent{}, true}} {
		_, m, _ := orderFixture(t, tc.hub, tc.node)
		record := nodeDeployRecord{Target: tc.hub, State: "failed", Error: "准备 Persona 更新失败", deployConsent: tc.consent}
		if err := m.saveDeployRecord(t.Context(), record); err != nil {
			t.Fatal(err)
		}
		m.nodeUpdateConnected(t.Context(), m.peer, m.info)
		if got := m.snapshot().DeployError != ""; got != tc.shown {
			t.Errorf("%+v: the failure is shown: %v", tc, got)
		}
	}
}

// An older node refuses a package with one text for its size, its checksum and its version. The hub knows what it
// offered, so the computer's card says which it was, and what to do about it.
func TestOlderNodesRefusalSaysWhichItWas(t *testing.T) {
	const legacy = "invalid node executable size, sha256, or version"
	_, m, n, small := linkedDeployFixture(t, kindLink)
	n.peer.OnRequest = func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method == "node.update.begin" {
			return nil, errors.New(legacy)
		}
		return n.handle(ctx, method, params)
	}
	big := filepath.Join(t.TempDir(), "personad-linux-amd64")
	if err := os.WriteFile(big, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, 272_482_464); err != nil { // the package that was refused; a sparse file
		t.Fatal(err)
	}
	for bin, want := range map[string]string{
		big: "准备 Persona 更新失败：更新包太大：有 259.9 MB，这台电脑上的 Persona 版本较旧，最多接收 256 MB。请在那台电脑上手动更新一次 Persona，以后就能从这里更新",
		// Nothing those nodes are known to refuse: said as the node said it, in words.
		small: "准备 Persona 更新失败：" + legacy,
	} {
		record := nodeDeployRecord{Target: "new-build", State: "queued"}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		err := m.performRPCDeployment(ctx, bin, &record)
		cancel()
		if err == nil || err.Error() != want {
			t.Errorf("%v\nwant %s", err, want)
			continue
		}
		for _, l := range []i18n.Lang{i18n.ZhHans, i18n.En, i18n.Ja} {
			if text := i18n.DeploymentText(l, err.Error()); strings.Contains(text, "node executable") || strings.Contains(text, "sha256") {
				t.Errorf("%s: %s", l, text)
			}
		}
	}
}
