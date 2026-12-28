package integration_test

import (
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// A terminal Antigravity Agent's turn often cannot be verified natively. While it is at work its supervisor is not told
// that nobody is; once it has stopped, it still is.
func TestAgyAtWorkIsNotAnUnattendedMatter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		worker func(*proto.Session)
		told   bool
	}{
		{"on a turn", func(*proto.Session) {}, false},
		{"a background command still running", func(s *proto.Session) {
			s.Status, s.State = proto.StatusDone, proto.StateUnread
			s.Background = []proto.BackgroundTask{{ID: "b1", Kind: proto.BackgroundTaskKindShell}}
		}, false},
		{"stopped", func(s *proto.Session) { s.Status, s.State = proto.StatusDone, proto.StateUnread }, true},
	} {
		wakeBubble(t, tc.name, func(t *testing.T, w *wakeWorld) {
			w.supervise(wakeTodo)
			w.work()
			w.matter(wakeStep, "", 3*time.Hour)
			w.st.todos[0].PartOf = wakeStep // the worker's
			w.st.agents[0].Agent = "agy"
			w.worker(func(s *proto.Session) { s.Agent, s.PaneID = "agy", "w1:p2"; tc.worker(s) })
			w.st.matters[wakeStep] = "ok"
			w.run(t)
			w.at(15 * time.Minute)
			if got := strings.Contains(w.told(wakeLead), "matter_unattended"); got != tc.told || (len(w.st.opened) != 0) != tc.told {
				t.Fatalf("told unattended = %v, want %v:\n%s", got, tc.told, w.told(wakeLead))
			}
		})
	}
}
