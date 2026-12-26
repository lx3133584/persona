package hub

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
)

// interfaceIPs is every address this computer has, a seam for tests. Unlike the endpoints handed to the apps it leaves
// none out (a VPN's or a container bridge's, a temporary IPv6 or a link-local one): the web app answers on all of them.
var interfaceIPs = func() ([]net.IP, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []net.IP
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() {
			out = append(out, n.IP)
		}
	}
	return out, nil
}

// ownSites is every origin this hub's web app is known to answer on (extwire.HubOwnSites), for the managers to keep the
// browser an Agent drives off it (docs/extensions/computer-use.md "Persona itself"): the configured public addresses,
// the hubs of the group, whose web apps reach the same account, and on each port it listens on, this computer's names,
// addresses and loopback. The publishing, preview, sandbox and dedicated sharing origins are other hosts by their own
// checks (config_artifacts.go), so they are not among them. When the computer's addresses cannot be read it fails: a
// list that lacks some would be taken for all of them.
func (h *Hub) ownSites() ([]string, error) {
	ips, err := interfaceIPs()
	if err != nil {
		return nil, fmt.Errorf("hub: read this computer's addresses: %w", err)
	}
	out := []string{}
	add := func(raw, scheme string, port int) {
		if o := webOrigin(raw, scheme, port); o != "" && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	type listener struct {
		scheme string
		port   int
	}
	var listeners []listener
	if p, err := strconv.Atoi(portOf(h.cfg.Listen)); err == nil && p > 0 {
		listeners = append(listeners, listener{"http", p})
	}
	tlsPort, _ := h.tlsPin()
	if tlsPort == 0 {
		tlsPort, _ = strconv.Atoi(portOf(h.cfg.Public.TLSListen))
	}
	if tlsPort > 0 {
		listeners = append(listeners, listener{"https", tlsPort})
	}
	for _, raw := range slices.Concat([]string{h.cfg.PublicURL}, h.cfg.Public.Advertise, h.cfg.Public.LinkAdvertise) {
		if strings.Contains(raw, "://") || len(listeners) == 0 {
			add(raw, "https", 0)
			continue
		}
		for _, l := range listeners { // a bare host is one of this hub's own ports
			add(raw, l.scheme, l.port)
		}
	}
	for _, e := range h.endpointList() {
		add(e.URL, "", 0)
	}

	hosts := []string{"localhost"}
	if name, err := os.Hostname(); err == nil && name != "" {
		first, _, _ := strings.Cut(name, ".")
		hosts = append(hosts, name, first, first+".local")
	}
	h.public.mu.RLock()
	hosts = append(hosts, h.public.mdnsHost)
	h.public.mu.RUnlock()
	for _, ip := range ips {
		hosts = append(hosts, ip.String())
	}
	for _, l := range listeners {
		for _, host := range hosts {
			add(host, l.scheme, l.port)
		}
	}

	self := h.hubID()
	var members []string
	h.mesh.mu.Lock()
	for id, rec := range h.mesh.records {
		if id != self && rec != nil {
			members = append(members, slices.Concat(rec.AppOrigins, rec.Endpoints, rec.PlainEndpoints)...)
		}
	}
	h.mesh.mu.Unlock()
	slices.Sort(members)
	for _, raw := range members {
		add(raw, "https", 0)
	}
	return out, nil
}

// webOrigin is raw's http or https origin; a bare host or address takes scheme and, when it names none, port. "" when
// it is neither.
func webOrigin(raw, scheme string, port int) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		if ip := net.ParseIP(strings.Trim(raw, "[]")); ip != nil {
			raw = ip.String()
			if strings.Contains(raw, ":") {
				raw = "[" + raw + "]"
			}
		}
		raw = scheme + "://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	if u.Port() == "" && port > 0 {
		host = net.JoinHostPort(strings.ToLower(u.Hostname()), strconv.Itoa(port))
	}
	return u.Scheme + "://" + strings.TrimSuffix(host, ":")
}
