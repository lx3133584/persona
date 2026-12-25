package nodeupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	// MaxSize is the largest executable a node takes. The limit is the node's own, so a hub cannot raise it on a node
	// already out there: it has to leave room for growth. It is also the most a hub's own update may unpack to
	// (internal/update/fetch.go), so a build a hub can install on itself is never too big for its nodes. personad was
	// 273,338,528 bytes on linux-amd64 when the limit was raised from LegacyMaxSize, which that build had outgrown.
	MaxSize = 512 << 20
	// PackageBudget is where a build is refused by the scripts that make it (CheckPackageSize): well before MaxSize, so
	// the build says it is growing too big while every node still takes it. Raise it only after the nodes in use run a
	// build with a larger MaxSize.
	PackageBudget = 384 << 20
	// LegacyMaxSize is what nodes built before MaxSize was raised take. They refuse a larger one with
	// LegacyBeginRefusal, and need one update by hand on their computer.
	LegacyMaxSize = 256 << 20
)

// LegacyBeginRefusal is how those older nodes refuse a package, whichever of the three it is about.
const LegacyBeginRefusal = "invalid node executable size, sha256, or version"

// checkBegin says which part of p a node cannot take. Its texts are shown on the computer's card: the hub finds them
// in its catalog and translates them (i18n.DeploymentText).
func checkBegin(p proto.NodeUpdateBeginParams) error {
	if p.Size <= 0 {
		return i18n.Err("devices-deploy.node_package_empty")
	}
	if p.Size > MaxSize {
		return i18n.Err("devices-deploy.node_package_too_big", i18n.Args{"size": Megabytes(p.Size), "limit": Megabytes(MaxSize)})
	}
	if sum, err := hex.DecodeString(p.SHA256); err != nil || len(sum) != sha256.Size {
		return i18n.Err("devices-deploy.node_package_no_checksum")
	}
	if !validVersion(p.Version) {
		return i18n.Err("devices-deploy.node_package_no_version")
	}
	return nil
}

// wrongPlatform refuses an executable made for another system than this computer's.
func wrongPlatform(goos, arch string) error {
	return i18n.Err("devices-deploy.node_package_wrong_platform", i18n.Args{"os": goos, "arch": arch})
}

func validVersion(v string) bool { return strings.TrimSpace(v) != "" && len(v) <= 256 }

// ExplainLegacyRefusal is what a LegacyBeginRefusal was about, for the package p a hub offered: nil when p has nothing
// those nodes are known to refuse.
func ExplainLegacyRefusal(p proto.NodeUpdateBeginParams) error {
	if p.Size > LegacyMaxSize && p.Size <= MaxSize {
		return i18n.Err("devices-deploy.node_package_too_big_legacy",
			i18n.Args{"size": Megabytes(p.Size), "limit": Megabytes(LegacyMaxSize)})
	}
	return checkBegin(p)
}

// Megabytes is n bytes in MB (of 1,048,576), rounded up to a tenth, so a size just over a limit never reads the same
// as the limit.
func Megabytes(n int64) string {
	tenths := (n*10 + 1<<20 - 1) >> 20
	if tenths%10 == 0 {
		return fmt.Sprint(tenths / 10)
	}
	return fmt.Sprintf("%d.%d", tenths/10, tenths%10)
}

// CheckPackageSize is what the scripts that build the node programs ask of each one (packagesize): an error once an
// executable of size bytes is over PackageBudget, and a warning while nodes from before MaxSize was raised refuse it.
func CheckPackageSize(size int64) (warning string, err error) {
	if size > PackageBudget {
		return "", fmt.Errorf("%s MB is over the %s MB budget; nodes refuse more than %s MB. Make it smaller before releasing it (docs/operations/node-update.md, \"Package size\")",
			Megabytes(size), Megabytes(PackageBudget), Megabytes(MaxSize))
	}
	if size > LegacyMaxSize {
		return fmt.Sprintf("nodes built before the limit was raised take %s MB at most: they refuse this one and need one update by hand on their computer",
			Megabytes(LegacyMaxSize)), nil
	}
	return "", nil
}
