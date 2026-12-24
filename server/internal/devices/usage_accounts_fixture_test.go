package devices

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/quota"
)

func readUsageFixture(t *testing.T, name string, out any) {
	t.Helper()
	raw, err := os.ReadFile("../../../spec/fixtures/usage-windows/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
}

// TestUsageAccountsFixture replays spec/fixtures/usage-windows/accounts.json, which the web and iOS replay too: the
// answer marks the one window of each account that a single number is of, and no other.
func TestUsageAccountsFixture(t *testing.T) {
	var fixture struct {
		Now    time.Time `json:"now"`
		Scenes []struct {
			Name     string               `json:"name"`
			Accounts []proto.UsageAccount `json:"accounts"`
			Tightest map[string]*struct {
				Window int    `json:"window"`
				Left   string `json:"left"`
				Paused bool   `json:"paused"`
			} `json:"tightest"`
		} `json:"scenes"`
	}
	readUsageFixture(t, "accounts.json", &fixture)
	if len(fixture.Scenes) == 0 {
		t.Fatal("no scenes")
	}
	for _, scene := range fixture.Scenes {
		t.Run(scene.Name, func(t *testing.T) {
			for _, a := range publicUsageAccounts(scene.Accounts, fixture.Now) {
				want, listed := scene.Tightest[a.ID]
				if !listed {
					t.Fatalf("the fixture says nothing of %s", a.ID)
				}
				at := -1
				if want != nil {
					at = want.Window
				}
				for i, w := range a.Windows {
					if w.Tightest != (i == at) {
						t.Errorf("%s window %d (%s): tightest = %v, want window %d", a.ID, i, w.Label, w.Tightest, at)
					}
				}
				if want == nil {
					continue
				}
				got := tightnessOf(a.Windows[at])
				if left := fmt.Sprintf("%.0f%%", got.remaining); left != want.Left || got.paused != want.Paused {
					t.Errorf("%s: %s left, paused %v; want %s, %v", a.ID, left, got.paused, want.Left, want.Paused)
				}
			}
			for _, a := range scene.Accounts {
				for _, w := range a.Windows {
					if w.Tightest {
						t.Errorf("%s: the list the usage manager keeps was marked", a.ID)
					}
				}
			}
		})
	}
}

// TestLauncherSubscriptionFixture replays the launchers without a gateway of launchers.json: the weekly number of the
// one subscription the launcher runs on, and none when that could be more than one account.
func TestLauncherSubscriptionFixture(t *testing.T) {
	var fixture struct {
		Now           time.Time                 `json:"now"`
		Machine       struct{ ID, Name string } `json:"machine"`
		Accounts      []proto.UsageAccount      `json:"accounts"`
		Subscriptions []struct {
			Launcher string `json:"launcher"`
			Provider string `json:"provider"`
			Weekly   *struct {
				Label            string      `json:"label"`
				RemainingPercent int         `json:"remaining_percent"`
				Level            quota.Level `json:"level"`
			} `json:"weekly"`
		} `json:"subscriptions"`
	}
	readUsageFixture(t, "launchers.json", &fixture)
	if len(fixture.Subscriptions) == 0 {
		t.Fatal("no subscriptions")
	}
	for _, c := range fixture.Subscriptions {
		t.Run(c.Launcher, func(t *testing.T) {
			account, ok := launcherSubscription(fixture.Accounts, fixture.Machine.ID, fixture.Machine.Name, c.Launcher, c.Provider, fixture.Now)
			var got *quota.Shown
			if ok {
				got = quota.OfSubscription(account).Weekly()
			}
			switch {
			case c.Weekly == nil:
				if got != nil {
					t.Fatalf("got %s %d%%, want no number", got.Label, got.RemainingPercent)
				}
			case got == nil:
				t.Fatalf("no number, want %s %d%%", c.Weekly.Label, c.Weekly.RemainingPercent)
			case got.Label != c.Weekly.Label || got.RemainingPercent != c.Weekly.RemainingPercent || got.Level != c.Weekly.Level:
				t.Fatalf("got %s %d%% %s, want %+v", got.Label, got.RemainingPercent, got.Level, *c.Weekly)
			}
		})
	}
}

// TestLauncherSubscriptionReadsCurrentAccountsOnly: an out-of-date reading, and one whose week has started over, says
// nothing of now.
func TestLauncherSubscriptionReadsCurrentAccountsOnly(t *testing.T) {
	now := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	past, next := now.Add(-time.Minute), now.Add(72*time.Hour)
	seat := func(change func(*proto.UsageAccount)) []proto.UsageAccount {
		a := proto.UsageAccount{ID: "seat", Provider: "claude", Local: true, SampledAt: now, Windows: []proto.UsageWindow{{Label: "7d", UsedPercent: 40, ResetsAt: &next}}}
		change(&a)
		return []proto.UsageAccount{a}
	}
	for name, c := range map[string]struct {
		change func(*proto.UsageAccount)
		want   bool
	}{
		"current":            {func(*proto.UsageAccount) {}, true},
		"stale":              {func(a *proto.UsageAccount) { a.Stale = true }, false},
		"past stale_at":      {func(a *proto.UsageAccount) { a.StaleAt = &past }, false},
		"only from gateways": {func(a *proto.UsageAccount) { a.Local = false }, false},
		"started over":       {func(a *proto.UsageAccount) { a.Windows[0].ResetsAt = &past }, false},
	} {
		if _, ok := launcherSubscription(seat(c.change), "desk", "Example desk", "claude", "claude", now); ok != c.want {
			t.Errorf("%s: account found = %v, want %v", name, ok, c.want)
		}
	}
}
