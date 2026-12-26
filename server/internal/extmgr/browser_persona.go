package extmgr

// Persona's own web app, which no browser an Agent drives opens or acts on (docs/extensions/computer-use.md "Persona
// itself"): the user answers approvals there, and a page of it holds the browser's sign-in. Every browser.call carries
// the addresses the hub answers on, asked of it each time (extwire.HubOwnSites), and the node's site guard keeps the
// call off them (nodebrowser browserSiteGuardJS), with no card to allow it on.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/browsersite"
	"github.com/nwverse/persona/server/internal/extwire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// errOldBrowserNode: a computer whose node would ignore persona_sites.
type errOldBrowserNode struct{ machine string }

func (e errOldBrowserNode) Error() string {
	return fmt.Sprintf("Nothing was done on %s: Persona on this computer must be updated first. Its version cannot keep the browser off "+
		"Persona's own pages, where the user approves what you do, so browser_run and browser_look are off there until then. "+
		"Tell the user to update Persona on %s; do not look for another way to use its browser.", e.machine, e.machine)
}

// keepOffPersona adds Persona's own addresses to a browser.call's params, or says why the call cannot go: a node too
// old to keep to them, or a hub that did not name them.
func (h *Manager) keepOffPersona(ctx context.Context, m *Machine, in map[string]any) error {
	m.mu.Lock()
	supported := slices.Contains(m.info.Capabilities, nodeproto.BrowserPersonaSites)
	m.mu.Unlock()
	if !supported {
		return errOldBrowserNode{m.name()}
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var own struct {
		Origins []string `json:"origins"`
	}
	if err := h.callHub(cctx, extwire.HubOwnSites, map[string]any{}, &own); err != nil {
		return fmt.Errorf("nothing was done: Persona could not read its own addresses, which the browser must keep off: %w", err)
	}
	if len(own.Origins) == 0 {
		return errors.New("nothing was done: Persona named no addresses of its own, which the browser must keep off")
	}
	in["persona_sites"] = own.Origins
	return nil
}

// browserCallErr is a failed browser.call's error as the model reads it: a refusal of Persona's own pages in words.
func browserCallErr(m *Machine, err error) error {
	var coded *rpc.Error
	if !errors.As(err, &coded) || coded.Code != browsersite.CodePersona {
		return err
	}
	var data struct {
		Origin string `json:"origin"`
	}
	_ = json.Unmarshal(coded.Data, &data)
	said := fmt.Sprintf("Refused on %s: %s is Persona itself, where the user approves what you do, so no browser call opens it, reads it or "+
		"acts on it for them. If something there needs an answer, ask the user to do it themselves; do not look for another way around "+
		"this. Other sites can still be used: if this conversation's tab is on it, start with page.goto to another site.", m.name(), data.Origin)
	return errors.New(said)
}
