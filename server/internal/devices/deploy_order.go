package devices

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/update/lineage"
)

// An update must not quietly take code away from a computer (docs/operations/node-update.md, "Which build is newer"):
// it may be ahead of the hub, as when its node was installed by hand from a later commit, or on another branch. So a
// build is an ordinary update only when it is proven to contain the one it replaces; anything else is a question for
// the user, whose yes is for the two builds they were shown.

// nodeOrder is how the build a node runs compares with target, the one Redeploy would put there: "" when they are the
// same, or when either is unknown or a development build.
func nodeOrder(target string, info proto.NodeInfo) proto.NodeBuildOrder {
	switch {
	case !buildDiffers(target, info.Version):
		return ""
	case lineage.Own().Contains(target, info.Version):
		return proto.NodeBuildOlder
	case info.ContainsBuild == target:
		return proto.NodeBuildNewer
	}
	return proto.NodeBuildUnclear
}

// deployConsent is what whoever asked for an update said about replacing a build that is not proven to be in the new
// one. The zero value said nothing: only an ordinary update goes.
type deployConsent struct {
	// Confirmed is the user's yes to exactly these two builds.
	Confirmed *proto.NodeBuilds `json:"confirmed,omitempty"`
	// Unasked: a person's Redeploy from an app that does not know the question. Only a build known to be newer is
	// refused, as that app would not have said that it is not clear.
	Unasked bool `json:"unasked,omitempty"`
}

// errBuildKept: the node keeps its build, because nobody said that target may replace it.
type errBuildKept struct {
	error
	code string // for the app that asked; "" when there is none to ask again
}

func (e errBuildKept) Unwrap() error { return e.error }

// allows is nil when the node with info may be given target, else errBuildKept.
func (c deployConsent) allows(target string, info proto.NodeInfo) error {
	args := i18n.Args{"version": info.Version, "target": target}
	order := nodeOrder(target, info)
	switch {
	case c.Confirmed != nil:
		if *c.Confirmed != (proto.NodeBuilds{NodeVersion: info.Version, NodeTarget: target}) {
			return errBuildKept{i18n.Err("devices-deploy.node_builds_changed", args), proto.CodeNodeBuildsChanged}
		}
		return nil
	case order == "" || order == proto.NodeBuildOlder:
		return nil
	case order == proto.NodeBuildNewer:
		return errBuildKept{i18n.Err("devices-deploy.node_newer", args), proto.CodeNodeNewer}
	case c.Unasked:
		return nil
	}
	return errBuildKept{i18n.Err("devices-deploy.node_unclear", args), ""}
}

// mayReplace is allows right before target is sent. The wait before that can be long: the computer may have come back
// on another build meanwhile, and what was confirmed holds only while target is still what the hub would send.
func (m *Machine) mayReplace(ctx context.Context, target string, c deployConsent) error {
	running := func() proto.NodeInfo {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.info
	}
	if c.Confirmed != nil {
		pkg, err := m.d.nodePackageForInfo(ctx, running())
		if err != nil {
			return err
		}
		target = pkg.Version
	}
	return c.allows(target, running())
}

// keepsBuild: an update the manager makes by itself leaves the node with info alone, as target is not proven to
// contain its build.
func (m *Machine) keepsBuild(target string, info proto.NodeInfo) bool {
	if (deployConsent{}).allows(target, info) == nil {
		return false
	}
	m.d.logf("[%s] node %s is not known to be part of build %s: left as it is, sent only on Redeploy", m.cfg.ID, info.Version, target)
	return true
}

// postDeploy is Redeploy (proto.MachineDeployParams).
func postDeploy(w http.ResponseWriter, r *http.Request, m *Machine) {
	var p proto.MachineDeployParams
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&p); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	_, err := m.startDeployOf(false, false, deployConsent{Confirmed: p.Confirmed, Unasked: !p.Asks && p.Confirmed == nil})
	var kept errBuildKept
	switch {
	case errors.As(err, &kept) && p.Asks: // what the app showed was an ordinary update, or the two builds confirmed
		writeErrCode(w, http.StatusConflict, proto.CodeNodeBuildsChanged, i18n.Err("devices-deploy.node_builds_changed"))
	case errors.As(err, &kept):
		writeErrCode(w, http.StatusConflict, kept.code, err)
	case err != nil:
		writeErr(w, http.StatusConflict, err)
	default:
		writeJSON(w, map[string]any{"ok": true})
	}
}
