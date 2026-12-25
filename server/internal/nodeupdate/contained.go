package nodeupdate

import (
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/update/lineage"
)

// SayContained is node.info's answer with its ContainsBuild: the manager's build, when this node's own is proven to
// contain all its code (docs/operations/node-update.md "Which build is newer").
func SayContained(info proto.NodeInfo, manager string) proto.NodeInfo {
	if lineage.Own().Contains(info.Version, manager) {
		info.ContainsBuild = manager
	}
	return info
}
