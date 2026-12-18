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
