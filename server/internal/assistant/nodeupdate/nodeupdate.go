// Package nodeupdate is what the assistant manager decides and says about updating its computers' nodes, outside the
// root package (docs/server/architecture.md "The assistant root package"): how long an updating node may take to
// hand its headless conversations over, and the push that tells the owner an automatic update failed for good (the
// devices' Options.NodeUpdateFailed, devices/deploy_notice.go, #24921). It computes values only, nothing of its own
// runs, so it is a library (docs/server/architecture.md "Layers"); the root sends the push.
//
//persona:layer library
package nodeupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/deeplink"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// HandoffGrace is how long the hub waits for a node that is updating to hand its sessions over
// (assistant.node_update_handoff_grace_seconds in h, within its bounds; else the default).
func HandoffGrace(h assistantwire.Hello) time.Duration {
	if seconds := h.Assistant.NodeUpdateHandoffGraceSeconds; seconds != nil && *seconds >= 0 && *seconds <= proto.MaxNodeUpdateHandoffGraceSeconds {
		return time.Duration(*seconds) * time.Second
	}
	return time.Duration(proto.DefaultNodeUpdateHandoffGraceSeconds) * time.Second
}

// Notice is the push for the devices' Options.NodeUpdateFailed: RelayKeptNotice with relay, else FailedNotice.
func Notice(lang i18n.Lang, machine, name, from, target string, relay bool) assistantwire.Notification {
	if relay {
		return RelayKeptNotice(lang, machine, name, from, target)
	}
	return FailedNotice(lang, machine, name, from, target)
}

// FailedNotice is the push telling the owner, in lang, that the automatic update of the computer machine (name: what
// the apps call it) from build from ("" when not known) to build target failed for good. The tap opens that computer,
// whose card says why and offers Redeploy; the reason itself stays off the lock screen. The same computer and build
// always make the same id, so a push asked for again replaces the one the phone shows. The root sends it as an
// owner-subscribed alert (card ledger source node_update_failed, kind 7: the owner switched automatic updates on).
func FailedNotice(lang i18n.Lang, machine, name, from, target string) assistantwire.Notification {
	args := i18n.Args{"machine": name, "from": from, "target": target}
	body := i18n.T(lang, "devices-deploy.auto_failed_body", args)
	if from == "" {
		body = i18n.T(lang, "devices-deploy.auto_failed_body_to", args)
	}
	return notice("node_update_", machine, target, i18n.T(lang, "devices-deploy.auto_failed_title"), body)
}

// RelayKeptNotice is the push telling the owner that machine was updated to build target and the relay its ssh
// connection goes through still runs build version, which target is not known to contain (devices/deploy_relay.go).
// It is sent and replaced as FailedNotice is, and stands beside it.
func RelayKeptNotice(lang i18n.Lang, machine, name, version, target string) assistantwire.Notification {
	return notice("node_relay_", machine, target, i18n.T(lang, "devices-deploy.relay_kept_title"),
		i18n.T(lang, "devices-deploy.relay_kept_body", i18n.Args{"machine": name, "version": version, "target": target}))
}

// notice is a push about machine's update to build target, which opens that computer.
func notice(id, machine, target, title, body string) assistantwire.Notification {
	link := deeplink.Machine(machine)
	if !assistantwire.PushLinkOK(link) { // an id a push link cannot carry: the computers, where its card is
		link = deeplink.Machines()
	}
	sum := sha256.Sum256([]byte(machine + "\x00" + target))
	return assistantwire.Notification{
		ID:         id + hex.EncodeToString(sum[:8]),
		Kind:       assistantwire.NotifyPush,
		Level:      assistantwire.LevelP1,
		RelatedKey: "node.update." + machine,
		Title:      title,
		Body:       body,
		Link:       link,
	}
}
