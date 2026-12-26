package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/browsersite"
	"github.com/nwverse/persona/server/internal/extwire"
)

// The addresses a browser is kept off (extwire.HubOwnSites): public, on the LAN and on this computer, and the group's.
func TestOwnSites(t *testing.T) {
	old, linkLocal := interfaceIPs, net.IPv4(169, 254, 7, 7)
	interfaceIPs = func() ([]net.IP, error) {
		return []net.IP{net.ParseIP("192.0.2.5"), net.ParseIP("100.64.0.7"), linkLocal, net.ParseIP("fe80::5"), net.ParseIP("2001:db8:1::5")}, nil
	}
	t.Cleanup(func() { interfaceIPs = old })
	h := newTestHub(t)
	h.cfg.PublicURL = "https://Persona.example/"
	h.cfg.Listen = ":18660"
	h.cfg.Public.TLSListen = ":18443"
	h.cfg.Public.Advertise = []string{"https://other.example:8443", "home.example"}
	h.cfg.Public.LinkAdvertise = []string{"https://link.example:9443"}
	h.cfg.Artifacts = &ArtifactsConfig{PublicOrigin: "https://pages.example"}
	h.public.mdnsHost = "studio.local"
	h.mesh.records = map[string]*hubRecord{
		h.hubID():  {AppOrigins: []string{"https://stale-self.example"}},
		"hub_door": {AppOrigins: []string{"https://door.example"}, Endpoints: []string{"https://203.0.113.9:18443"}, PlainEndpoints: []string{"http://198.51.100.9:18660"}},
	}
	raw, handled, err := h.extAppCall(context.Background(), assistantwire.AssistantID, assistantwire.AppCall{
		AppID: extwire.AppHub, Method: extwire.HubOwnSites, Params: json.RawMessage(`{}`)})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	var res struct {
		Origins []string `json:"origins"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	want := []string{"https://persona.example", "https://other.example:8443", "http://home.example:18660", "https://home.example:18443",
		"https://link.example:9443", "http://localhost:18660", "https://localhost:18443", "http://studio.local:18660",
		"http://192.0.2.5:18660", "https://192.0.2.5:18443", "http://100.64.0.7:18660", "http://" + linkLocal.String() + ":18660", "http://[fe80::5]:18660", "http://[2001:db8:1::5]:18660",
		"https://[2001:db8:1::5]:18443", "https://door.example", "https://203.0.113.9:18443", "http://198.51.100.9:18660"}
	if name, err := os.Hostname(); err == nil && name != "" {
		want = append(want, "http://"+strings.ToLower(name)+":18660")
	}
	for _, o := range want {
		if !slices.Contains(res.Origins, o) {
			t.Errorf("no %s in %v", o, res.Origins)
		}
	}
	for _, o := range res.Origins {
		if err := browsersite.CheckWebOrigin(o); err != nil {
			t.Errorf("%s is not an origin a node takes: %v", o, err)
		}
		if strings.Contains(o, "pages.example") || strings.Contains(o, "stale-self") {
			t.Errorf("%s is not Persona's web app", o)
		}
	}

	// Some of the addresses are not the addresses.
	interfaceIPs = func() ([]net.IP, error) { return nil, errors.New("route ip+net: no such network interface") }
	if raw, handled, err := h.extAppCall(context.Background(), assistantwire.AssistantID, assistantwire.AppCall{
		AppID: extwire.AppHub, Method: extwire.HubOwnSites, Params: json.RawMessage(`{}`)}); err == nil || !handled {
		t.Errorf("the computer's addresses not read: %s, handled=%v", raw, handled)
	}
}
