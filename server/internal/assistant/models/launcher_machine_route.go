package models

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const LauncherMachineRoutesKey = "launchers.machine_routes"

type launcherMachineRoutes map[string]map[string]proto.LauncherMachineRoute

func (c *Component) machineRoutes(ctx context.Context) (launcherMachineRoutes, error) {
	st := c.host.Store()
	if st == nil {
		return nil, nil
	}
	routes := launcherMachineRoutes{}
	_, err := st.Setting(ctx, LauncherMachineRoutesKey, &routes)
	return routes, err
}

func (c *Component) machineRoute(routes launcherMachineRoutes, machine string, l StoredLauncher) (proto.LauncherMachineRoute, bool) {
	if !l.AllowsLauncherMachineRoute() {
		return proto.LauncherMachineRoute{}, false
	}
	if r, ok := routeFor(routes[machine], l); ok {
		return r, true
	}
	for _, id := range slices.Sorted(maps.Keys(routes)) {
		if id != machine && c.host.SameMachine(id, machine) {
			if r, ok := routeFor(routes[id], l); ok {
				return r, true
			}
		}
	}
	return proto.LauncherMachineRoute{}, false
}

func routeFor(m map[string]proto.LauncherMachineRoute, l StoredLauncher) (proto.LauncherMachineRoute, bool) {
	if r, ok := m[l.Name]; ok {
		return r, true
	}
	if l.ChannelAlias != "" {
		r, ok := m["channel."+l.ChannelAlias]
		return r, ok
	}
	return proto.LauncherMachineRoute{}, false
}

func routeRev(rev string, r proto.LauncherMachineRoute) string {
	raw, _ := json.Marshal(r)
	sum := sha256.Sum256(raw)
	return rev + "-route-" + hex.EncodeToString(sum[:12])
}

func machineRoutedLauncher(l StoredLauncher, r proto.LauncherMachineRoute) proto.ManagedLauncher {
	m := l.ManagedLauncher.Public()
	m.BaseURL = r.BaseURL
	m.BaseURL = m.LaunchBaseURL()
	m.Proxy, m.NoProxy = "", ""
	m.MachineRouteRequired = true
	m.Rev = routeRev(l.SavedRev(), r)
	m.ProcRev = routeRev(l.ProcRevFor(""), r)
	return m
}

// CheckMachineRouteReady fences a manager start against an old or stale target node before content is sent.
// An unconfigured launcher continues to work with nodes from before machine routes.
func (c *Component) CheckMachineRouteReady(ctx context.Context, machine, launcher string) error {
	l, ok := c.ManagedNamed(ctx, launcher)
	if !ok || !l.AllowsLauncherMachineRoute() {
		return nil
	}
	routes, err := c.machineRoutes(ctx)
	if err != nil {
		return err
	}
	r, ok := c.machineRoute(routes, machine, l)
	if !ok {
		return nil
	}
	var got struct{ Rev string }
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := c.host.Call(ctx, machine, "launchers.machine_route.check", map[string]string{"name": launcher}, &got); err != nil {
		return err
	}
	if got.Rev != routeRev(l.SavedRev(), r) {
		return i18n.Err("assistant-settings_tool.pending_launcher_machine_routes")
	}
	return nil
}

// GetLauncherMachineRoutes returns only node-local references and model/endpoint metadata.
func (c *Component) GetLauncherMachineRoutes(ctx context.Context) (string, error) {
	routes, err := c.machineRoutes(ctx)
	if err != nil {
		return "", err
	}
	return routeJSON(routes), nil
}

func routeJSON(routes launcherMachineRoutes) string {
	if len(routes) == 0 {
		return "{}"
	}
	raw, _ := json.Marshal(routes)
	return string(raw)
}

// PrepareLauncherMachineRoutes prepares a whole-map replacement, then rechecks the before-image and device scope at apply.
func (c *Component) PrepareLauncherMachineRoutes(ctx context.Context, raw json.RawMessage) (before, after string, apply func(context.Context) (string, error), err error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var routes launcherMachineRoutes
	if err := dec.Decode(&routes); err != nil || routes == nil || dec.Decode(new(any)) != io.EOF {
		return "", "", nil, errors.New("expected an object of machine → launcher or channel → route; plaintext keys are not accepted")
	}
	if err := c.validateMachineRoutes(ctx, routes); err != nil {
		return "", "", nil, err
	}
	current, err := c.GetLauncherMachineRoutes(ctx)
	if err != nil {
		return "", "", nil, err
	}
	next := routeJSON(routes)
	if current == next {
		return current, next, nil, nil
	}
	return current, next, func(ctx context.Context) (string, error) {
		c.models.Mu.Lock()
		defer c.models.Mu.Unlock()
		previous, err := c.machineRoutes(ctx)
		if err != nil {
			return "", err
		}
		if routeJSON(previous) != current {
			return "", errors.New("machine routes changed after approval was requested; read the current value and try again")
		}
		if err := c.validateMachineRoutes(ctx, routes); err != nil {
			return "", err
		}
		stored, err := c.ReadStoredLaunchers(ctx)
		if err != nil {
			return "", err
		}
		keys, err := c.ReadMachineKeys(ctx)
		if err != nil {
			return "", err
		}
		if err := c.PutSetting(ctx, LauncherMachineRoutesKey, routes); err != nil {
			return "", err
		}
		affected := map[string]bool{}
		for _, snapshot := range []launcherMachineRoutes{previous, routes} {
			for machine := range snapshot {
				affected[machine] = true
			}
		}
		for _, machine := range slices.Sorted(maps.Keys(affected)) {
			c.InvalidateLauncherListCache(machine)
			if d, ok := c.host.Device(ctx, machine); !ok || !d.Online || c.host.MachinePending(ctx, machine) {
				continue // delivered on reconnect; the saved result still calls for a node probe
			}
			if err := c.deliverNodeLaunchers(ctx, machine, stored, keys, len(routes[machine]) != 0); err != nil {
				c.host.Logf("launchers: machine route catalog not acknowledged on %s: %v", machine, err)
				return "", i18n.Err("assistant-settings_tool.pending_launcher_machine_routes")
			}
		}
		return next, nil
	}, nil
}

func (c *Component) validateMachineRoutes(ctx context.Context, routes launcherMachineRoutes) error {
	if len(routes) == 0 {
		return nil
	}
	stored, err := c.ReadStoredLaunchers(ctx)
	if err != nil {
		return err
	}
	var machines []string
	for machine, entries := range routes {
		if d, ok := c.host.Device(ctx, machine); !ok || d.ID != machine || c.host.MachinePending(ctx, machine) {
			return errors.New("each machine route must name a confirmed computer by ID")
		}
		if c.inScopeList(machines, machine) || len(entries) == 0 {
			return errors.New("machine route entries must be unique and non-empty")
		}
		machines = append(machines, machine)
		for selector, r := range entries {
			if err := r.Validate(); err != nil {
				return err
			}
			channel, channelSelector := strings.CutPrefix(selector, "channel.")
			matched := false
			for _, l := range stored {
				if !l.AllowsLauncherMachineRoute() || c.ScopeReason(l, machine) != "" {
					continue
				}
				if !channelSelector && l.Name == selector || channelSelector && channel != "" && l.ChannelAlias == channel {
					matched = true
					break
				}
			}
			if !matched {
				return errors.New("each route must name a managed Claude Code or Codex launcher, or its shared channel, in scope on that computer")
			}
		}
	}
	return nil
}
