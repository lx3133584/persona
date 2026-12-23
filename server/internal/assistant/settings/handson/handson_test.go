package handson

import (
	"encoding/json"
	"testing"
)

func TestCounts(t *testing.T) {
	if got := Show(Counts(nil, nil)); got != `{"remind":6,"refuse":13}` {
		t.Errorf("by default %s", got)
	}
	if got := Show(Counts(new(0), new(20))); got != `{"remind":0,"refuse":20}` {
		t.Errorf("as saved %s", got)
	}
	for raw, want := range map[string]string{
		`{"remind":3,"refuse":9}`:  `{"remind":3,"refuse":9}`,
		`{"refuse":20}`:            `{"remind":6,"refuse":20}`,
		`{"remind":0}`:             `{"remind":0,"refuse":13}`,
		`{"refuse":0}`:             `{"remind":6,"refuse":0}`,
		`{"remind":0,"refuse":1}`:  `{"remind":0,"refuse":1}`,
		`"off"`:                    "",
		`{"remind":13}`:            "",
		`{"remind":13,"refuse":6}`: "",
		`{"remind":-1}`:            "",
		`{"remind":null}`:          "",
		`{"refuse":1001}`:          "",
		`{"refuse":2.5}`:           "",
		`{"nudge":1}`:              "",
		`{} {}`:                    "",
	} {
		got := ""
		if remind, refuse, ok := Read(json.RawMessage(raw), 6, 13); ok {
			got = Show(remind, refuse)
		}
		if got != want {
			t.Errorf("%s reads as %q, want %q", raw, got, want)
		}
	}
}

func TestDirectionSwitch(t *testing.T) {
	for raw, want := range map[string]string{`"off"`: "off", `"inherit"`: "inherit", `""`: "", `true`: ""} {
		off, err := Off(json.RawMessage(raw))
		if got := Switch(off); (err == nil) != (want != "") || err == nil && got != want {
			t.Errorf("%s reads as %q, %v", raw, got, err)
		}
	}
}

func TestOnlyMainMayChange(t *testing.T) {
	for key, own := range map[string]bool{Key: true, DirectionKey("d1"): true, "direction.d1.prompt": false, "assistant.name": false} {
		if MayChange(key, true) != nil || (MayChange(key, false) != nil) != own {
			t.Errorf("%s", key)
		}
	}
}
