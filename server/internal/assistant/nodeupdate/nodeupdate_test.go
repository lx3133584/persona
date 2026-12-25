package nodeupdate

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

func TestHandoffGrace(t *testing.T) {
	seconds := func(n int) assistantwire.Hello {
		var h assistantwire.Hello
		h.Assistant.NodeUpdateHandoffGraceSeconds = &n
		return h
	}
	for _, tc := range []struct {
		name string
		h    assistantwire.Hello
		want time.Duration
	}{
		{"default", assistantwire.Hello{}, time.Minute},
		{"configured", seconds(45), 45 * time.Second},
		{"natural idle only", seconds(0), 0},
		{"the longest", seconds(86400), 24 * time.Hour},
		{"negative: default", seconds(-1), time.Minute},
		{"too long: default", seconds(86401), time.Minute},
	} {
		if got := HandoffGrace(tc.h); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// The push says which computer and which builds in the owner's language and opens that computer.
func TestFailedNotice(t *testing.T) {
	for _, tc := range []struct {
		lang, from, want string
	}{
		{"zh-Hans", "0.10.1", "「书房的 Mac」没能从 0.10.1 更新到 0.10.2，点开看原因，可以重试"},
		{"en", "0.10.1", "“书房的 Mac” could not update from 0.10.1 to 0.10.2. Open it to see why and try again."},
		{"ja", "0.10.1", "「书房的 Mac」を0.10.1から0.10.2に更新できませんでした。開いて原因を確認し、もう一度お試しください"},
		{"en", "", "“书房的 Mac” could not update to 0.10.2. Open it to see why and try again."},
	} {
		n := FailedNotice(i18n.Lang(tc.lang), "studio", "书房的 Mac", tc.from, "0.10.2") // i18n-ignore: a computer's name as the owner typed it
		if n.Body != tc.want {
			t.Errorf("%s from %q: body %q, want %q", tc.lang, tc.from, n.Body, tc.want)
		}
		if want := i18n.T(i18n.Lang(tc.lang), "devices-deploy.auto_failed_title"); n.Title != want || n.Title == "devices-deploy.auto_failed_title" {
			t.Errorf("%s: title %q", tc.lang, n.Title)
		}
		if n.Kind != assistantwire.NotifyPush || n.Level != assistantwire.LevelP1 || n.Link != "/machines/studio" ||
			n.RelatedKey != "node.update.studio" || n.SessionID != "" || n.DeviceID != "" {
			t.Errorf("%s: %+v", tc.lang, n)
		}
	}
}

// One id per computer and build, the same every time; an id a push link cannot carry opens the computers.
func TestFailedNoticeIdentityAndLink(t *testing.T) {
	a := FailedNotice(i18n.Default, "studio", "Studio", "1", "2")
	if b := FailedNotice(i18n.Default, "studio", "Studio", "1", "2"); a.ID == "" || b.ID != a.ID {
		t.Fatalf("ids %q and %q for the same computer and build", a.ID, b.ID)
	}
	if c := FailedNotice(i18n.Default, "studio", "Studio", "1", "3"); c.ID == a.ID {
		t.Fatalf("another build kept the id %q", c.ID)
	}
	if d := FailedNotice(i18n.Default, "laptop", "Laptop", "1", "2"); d.ID == a.ID {
		t.Fatalf("another computer kept the id %q", d.ID)
	}
	if n := FailedNotice(i18n.Default, "my laptop", "My laptop", "1", "2"); n.Link != "/machines" || !assistantwire.PushLinkOK(n.Link) {
		t.Fatalf("a computer id with a space: link %q, want /machines", n.Link)
	}
}

// The push about a relay left as it is stands beside the one about a failed update, and says which build stayed.
func TestRelayKeptNotice(t *testing.T) {
	for lang, want := range map[i18n.Lang]string{
		"zh-Hans": "「Studio」已更新到 0.10.2，但 SSH 连接经过的那份 Persona（0.10.1）没换：不能确认新版本包含它的全部内容。要换的话，请到那台电脑上手动安装",
		"en":      "“Studio” was updated to 0.10.2, but the Persona its SSH connection goes through (0.10.1) was left as it is: the new version isn’t known to include everything in it. To replace it, install Persona on that computer by hand.",
		"ja":      "「Studio」を0.10.2に更新しましたが、SSH接続が経由するPersona（0.10.1）はそのままです。新しいバージョンにその内容がすべて含まれているか確認できませんでした。置き換える場合は、そのコンピューターに手動でインストールしてください",
	} {
		n, failed := Notice(lang, "studio", "Studio", "0.10.1", "0.10.2", true), Notice(lang, "studio", "Studio", "0.10.1", "0.10.2", false)
		if n.Body != want || n.Title == "" || n.Title == failed.Title || n.Title == "devices-deploy.relay_kept_title" {
			t.Errorf("%s: %q, %q", lang, n.Title, n.Body)
		}
		if n.ID == "" || n.ID == failed.ID || n.Kind != assistantwire.NotifyPush || n.Link != "/machines/studio" {
			t.Errorf("%s: %+v", lang, n)
		}
	}
}
