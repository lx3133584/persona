package safetyrefusal

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestStands(t *testing.T) {
	const refused, down = "API Error: Opus 5.5's safeguards flagged this message", "API Error: 503 Service Unavailable"
	for _, tc := range []struct {
		name, failed, lastText, record string
		want                           bool
	}{
		{"by its own words", refused, "", `{}`, true},
		{"by its record", down, "", `{"refusal_stop":{"id":"r1","category":"frontier_llm"}}`, true},
		{"another failure over an earlier refusal's words", down, refused, `{}`, false},
		{"no failure over an earlier refusal's words", "", refused, `{}`, false},
		{"another failure", down, down, `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := proto.Session{Status: proto.StatusDone, State: proto.StateIdle, TurnError: tc.failed, LastText: tc.lastText}
			if err := json.Unmarshal([]byte(tc.record), &c); err != nil {
				t.Fatal(err)
			}
			if got := Stands(c); got != tc.want {
				t.Errorf("stands refused %t, want %t", got, tc.want)
			}
		})
	}
}
