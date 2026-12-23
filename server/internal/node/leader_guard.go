package node

import (
	"path/filepath"
	"runtime"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/node/secgate/leaderguard"
	"github.com/nwverse/persona/server/internal/nodeclient"
)

// leaderGuarded says whether a conversation in role gets the hook of the guard on a direction lead's own hands-on work
// (secgate/leaderguard) at its start. The hook stays asleep until a message says the guard is on. Windows has no shell
// for it.
func leaderGuarded(role assistantwire.SupervisionRole) bool {
	return role == assistantwire.SupervisionRoleLeader && runtime.GOOS != "windows"
}

func (n *Node) leaderGuardCommand(bin, agent, marker string) string {
	return leaderguard.Command(shellQuote, []string{bin, "hook", nodeclient.HomeFlag, n.dir, nodeclient.LeaderGuardFlag}, n.dir, agent, marker)
}

// leaderGuardSettings adds the hook to a Claude Code start's settings file base, which stays as it is when it cannot.
func (n *Node) leaderGuardSettings(id, cwd, base string) string {
	settings, err := map[string]any{}, error(nil)
	if base != "" {
		settings, err = readLauncherSettings(base, cwd, n.home)
	}
	if err == nil {
		var out []byte
		if out, err = marshalJSON(mergeClaudeSettings(settings, leaderguard.ClaudeSettings(n.leaderGuardCommand(n.bin, leaderguard.Claude, id)))); err == nil {
			var path string
			if path, err = writeModelSettings(n.dir, "assistant-leader-guard", out); err == nil {
				return path
			}
		}
	}
	n.logf("leader guard: %s starts without it: %v", short(id), err)
	return base
}

// syncAgyLeaderGuard puts the hook's plugin into the Antigravity CLI's home and each account's, which loads no other,
// while one of its conversations is guarded, and takes it out again after.
func (n *Node) syncAgyLeaderGuard() {
	if n.sessionScope != nil || n.dir == "" || n.bin == "" || runtime.GOOS == "windows" {
		return
	}
	homes := []string{filepath.Dir(n.agyDataRoot())}
	profiles, _ := loadAgyProfiles(n.home)
	for _, p := range profiles {
		homes = append(homes, filepath.Dir(agyProfileData(agyProfileHome(n.home, p.ID))))
	}
	command := ""
	if !n.agyHooksOptedOut() {
		command = n.leaderGuardCommand(stableAgyHookBinIn(n.bin, n.dir, n.home), leaderguard.Agy, "")
	}
	if err := n.resident.LeaderGuard().SyncAgy(homes, command); err != nil {
		n.logf("leader guard: Antigravity CLI plugin: %v", err)
	}
}
