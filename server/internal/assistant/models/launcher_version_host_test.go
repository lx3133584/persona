package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models/launcherversion"
)

// A deletion for one version of a launcher does it to no other, and hides none in its place. The app's own names none.
func TestADeletionForOneVersionLeavesAnother(t *testing.T) {
	s, f, _ := modelService(t)
	ctx := t.Context()
	remove := func(ctx context.Context, name string) (int, string) {
		t.Helper()
		r := httptest.NewRecorder()
		f.ServeHTTP(r, httptest.NewRequest(http.MethodDelete, "/api/v1/launchers/"+name, nil).WithContext(ctx))
		return r.Code, r.Body.String()
	}
	stored := func(name string) (StoredLauncher, bool) {
		t.Helper()
		list, err := s.ReadStoredLaunchers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(list, func(l StoredLauncher) bool { return l.Name == name })
		if i < 0 {
			return StoredLauncher{}, false
		}
		return list[i], true
	}
	refused := func(what string, ctx context.Context, name string) {
		t.Helper()
		before, was := stored(name)
		code, raw := remove(ctx, name)
		var body struct{ Error string }
		_ = json.Unmarshal([]byte(raw), &body)
		after, is := stored(name)
		if code != http.StatusPreconditionFailed || !strings.Contains(body.Error, name) || was != is || !before.Updated.Equal(after.Updated) || slices.Contains(s.HiddenLaunchers(ctx), name) {
			t.Fatalf("%s: %d %s, there before %t and after %t, hidden %v", what, code, raw, was, is, s.HiddenLaunchers(ctx))
		}
	}
	const fields = `"name":"mine","base_url":"https://gw.example.com","model":"m"`
	save := func(method, path, body string) string {
		t.Helper()
		if code, raw := launcherCall(t, f, method, path, body); code != http.StatusOK {
			t.Fatalf("%s: %d %s", method, code, raw)
		}
		l, _ := stored("mine")
		return launcherversion.Of(l.Created, l.Updated)
	}

	first := save("POST", "/api/v1/launchers", `{`+fields+`}`)
	second := save("PUT", "/api/v1/launchers/mine", `{`+fields+`,"headers":"X-Team: example"}`)
	refused("saved with other headers since", launcherversion.Only(ctx, first), "mine")
	refused("made in Persona since", launcherversion.Only(ctx, ""), "mine")
	if code, raw := remove(ctx, "mine"); code != http.StatusOK || !strings.Contains(raw, `"deleted":true`) {
		t.Fatalf("the app's own: %d %s", code, raw)
	}
	refused("gone, and not hidden instead", launcherversion.Only(ctx, second), "mine")
	third := save("POST", "/api/v1/launchers", `{`+fields+`,"headers":"X-Team: example"}`)
	refused("made again", launcherversion.Only(ctx, second), "mine")

	// What the manager itself notes of its gateway's models is no change of the user's.
	l, _ := stored("mine")
	if !s.saveGatewayCatalog(ctx, l, &gatewayModelCatalog{SyncedAt: time.Now().UTC()}) {
		t.Fatal("the gateway's models were not saved")
	}
	if code, raw := remove(launcherversion.Only(ctx, third), "mine"); code != http.StatusOK || !strings.Contains(raw, `"deleted":true`) {
		t.Fatalf("as it was: %d %s", code, raw)
	}
	if _, there := stored("mine"); there {
		t.Fatal("it is still there")
	}
	if code, raw := remove(launcherversion.Only(ctx, ""), "alpha"); code != http.StatusOK || !strings.Contains(raw, `"hidden":true`) || !slices.Contains(s.HiddenLaunchers(ctx), "alpha") {
		t.Fatalf("one a computer's file defines: %d %s", code, raw)
	}
}
