package proto

import (
	"net"
	"testing"
)

func TestLauncherRouteOriginLoopbackHTTP(t *testing.T) {
	allowed := []struct {
		raw      string
		origin   string
		loopback bool
	}{
		{raw: "http://127.0.0.1:18417", origin: "http://127.0.0.1:18417", loopback: true},
		{raw: "http://127.0.0.1:18417/v1", origin: "http://127.0.0.1:18417", loopback: true},
		{raw: "HTTP://127.0.0.1:18417/v1", origin: "http://127.0.0.1:18417", loopback: true},
		{raw: "http://localhost:18417", origin: "http://localhost:18417", loopback: true},
		{raw: "http://LOCALHOST:18417/v1", origin: "http://localhost:18417", loopback: true},
		{raw: "http://[::1]:18417", origin: "http://[::1]:18417", loopback: true},
		{raw: "http://[::1]:18417/v1", origin: "http://[::1]:18417", loopback: true},
		{raw: "http://[::1]", origin: "http://[::1]", loopback: true},
		{raw: "https://127.0.0.1:18417/v1", origin: "https://127.0.0.1:18417", loopback: true},
		{raw: "https://localhost:18417/v1", origin: "https://localhost:18417", loopback: true},
		{raw: "https://[::1]:18417/v1", origin: "https://[::1]:18417", loopback: true},
		{raw: "https://relay.example.com/v1", origin: "https://relay.example.com", loopback: false},
		{raw: "HTTPS://RELAY.EXAMPLE.COM:8443/v1", origin: "https://relay.example.com:8443", loopback: false},
	}
	for _, tc := range allowed {
		got, err := LauncherRouteOrigin(tc.raw)
		if err != nil {
			t.Errorf("LauncherRouteOrigin(%q) returned unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.origin {
			t.Errorf("LauncherRouteOrigin(%q) = %q, want %q", tc.raw, got, tc.origin)
		}
		if gotLoopback := IsLoopbackLauncherRoute(tc.raw); gotLoopback != tc.loopback {
			t.Errorf("IsLoopbackLauncherRoute(%q) = %v, want %v", tc.raw, gotLoopback, tc.loopback)
		}
		route := LauncherMachineRoute{BaseURL: tc.raw, CredentialRef: "local"}
		if err := route.Validate(); err != nil {
			t.Errorf("Validate(%q) returned unexpected error: %v", tc.raw, err)
		}
	}

	privateIP := net.IPv4(10, 0, 0, 1).String()
	rejected := []string{
		"http://relay.example.com",
		"http://relay.example.com:18417/v1",
		"http://" + privateIP + ":18417",
		"http://192.0.2.1:18417",
		"http://0.0.0.0:18417",
		"http://127.0.0.2:18417",
		"http://127.0.0.1.evil.test:18417",
		"http://localhost.evil.test:18417",
		"http://evil.localhost:18417",
		"http://localhost.:18417",
		"http://[::]:18417",
		"http://[::ffff:127.0.0.1]:18417",
		"http://[0:0:0:0:0:0:0:1]:18417",
		"http://[::1%25lo]:18417",
		"http://user:pass@127.0.0.1:18417",
		"http://user@localhost:18417",
		"http://user:pass@[::1]:18417",
		"http://127.0.0.1:18417?a=1",
		"http://localhost:18417?",
		"http://[::1]:18417?token=x",
		"http://127.0.0.1:18417#frag",
		"http://localhost:18417#",
		"http://[::1]:18417#frag",
		"http://127.0.0.1:18417 ",
		" http://127.0.0.1:18417",
		"http://127.0.0.1:",
		"http://[::1]:",
		"http:127.0.0.1:18417",
		"ftp://127.0.0.1:18417",
		"ws://127.0.0.1:18417",
	}
	for _, raw := range rejected {
		if got, err := LauncherRouteOrigin(raw); err == nil {
			t.Errorf("LauncherRouteOrigin(%q) = %q, want error", raw, got)
		}
		if IsLoopbackLauncherRoute(raw) {
			t.Errorf("IsLoopbackLauncherRoute(%q) = true, want false", raw)
		}
		route := LauncherMachineRoute{BaseURL: raw, CredentialRef: "local"}
		if err := route.Validate(); err == nil {
			t.Errorf("Validate(%q) succeeded, want error", raw)
		}
	}
}

func TestAllowsLauncherMachineRoute(t *testing.T) {
	cases := []struct {
		name string
		l    ManagedLauncher
		want bool
	}{
		{name: "default claude launcher", l: ManagedLauncher{Name: "relaygate-claude"}, want: true},
		{name: "explicit claude launcher", l: ManagedLauncher{Name: "box", Kind: "launcher", Agent: "claude", API: "messages"}, want: true},
		{name: "codex launcher", l: ManagedLauncher{Name: "relaygate-codex", Agent: "codex"}, want: true},
		{name: "codex responses launcher", l: ManagedLauncher{Name: "cx", Kind: "launcher", Agent: "codex", API: "responses"}, want: true},
		{name: "codex legacy messages api launcher", l: ManagedLauncher{Name: "cx-legacy", Agent: "codex", API: "messages"}, want: true},
		{name: "channel api messages launcher", l: ManagedLauncher{Name: "relaygate-api-messages", Kind: "api", API: "messages"}, want: true},
		{name: "standalone legacy empty api launcher", l: ManagedLauncher{Name: "anthropic-api", Kind: "api"}, want: true},
		{name: "api messages with explicit claude agent", l: ManagedLauncher{Name: "msg-claude", Kind: "api", Agent: "claude", API: "messages"}, want: true},
		{name: "hub-only responses api", l: ManagedLauncher{Name: "relaygate-api-responses", Kind: "api", API: "responses"}, want: false},
		{name: "hub-only chat api", l: ManagedLauncher{Name: "relaygate-api-chat", Kind: "api", API: "chat"}, want: false},
		{name: "hub-only unknown api", l: ManagedLauncher{Name: "custom-api", Kind: "api", API: "completions"}, want: false},
		{name: "api messages with codex agent", l: ManagedLauncher{Name: "bad-codex-api", Kind: "api", Agent: "codex", API: "messages"}, want: false},
		{name: "api messages with agy agent", l: ManagedLauncher{Name: "bad-agy-api", Kind: "api", Agent: "agy", API: "messages"}, want: false},
		{name: "api responses with codex agent", l: ManagedLauncher{Name: "bad-codex-resp-api", Kind: "api", Agent: "codex", API: "responses"}, want: false},
		{name: "claude launcher with chat api", l: ManagedLauncher{Name: "bad-claude-chat", Kind: "launcher", Agent: "claude", API: "chat"}, want: false},
		{name: "claude launcher with responses api", l: ManagedLauncher{Name: "bad-claude-resp", Kind: "launcher", Agent: "claude", API: "responses"}, want: false},
		{name: "codex launcher with chat api", l: ManagedLauncher{Name: "bad-codex-chat", Kind: "launcher", Agent: "codex", API: "chat"}, want: false},
		{name: "agy launcher", l: ManagedLauncher{Name: "relaygate-agy", Agent: "agy"}, want: false},
		{name: "omp launcher", l: ManagedLauncher{Name: "relaygate-omp", Agent: "omp"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.l.AllowsLauncherMachineRoute(); got != tc.want {
				t.Fatalf("AllowsLauncherMachineRoute(%+v) = %v, want %v", tc.l, got, tc.want)
			}
		})
	}
}
