package inboxreconcile

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestKeepNewest(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for keep, want := range map[int][]string{0: nil, 2: {"b", "c"}, 9: {"a", "b", "c"}} {
		m := map[string]time.Time{"a": at, "c": at.Add(2 * time.Hour), "b": at.Add(time.Hour)}
		KeepNewest(m, keep, func(v time.Time) time.Time { return v })
		if got := slices.Sorted(maps.Keys(m)); !slices.Equal(got, want) {
			t.Errorf("keep %d: %v, want %v", keep, got, want)
		}
	}
}

func TestRouteDelivered(t *testing.T) {
	route := &assistantwire.InboxExternalRoute{DeliveredOp: "a", DeliveredOps: []string{"a", "b"}}
	if got := RouteDelivered(route, "c", false, 2); got.DeliveredOp != "a" || !slices.Equal(got.DeliveredOps, []string{"b", "c"}) {
		t.Errorf("another route's: %+v", got)
	}
	if got := RouteDelivered(route, "c", true, 9); got.DeliveredOp != "c" || !slices.Equal(got.DeliveredOps, []string{"a", "b", "c"}) {
		t.Errorf("its own: %+v", got)
	}
	if !slices.Equal(route.DeliveredOps, []string{"a", "b"}) {
		t.Errorf("the route itself changed: %+v", route)
	}
}

func TestExternalPathKey(t *testing.T) {
	ref := func(kind assistantwire.ExternalRefKind, id string) assistantwire.ExternalRef {
		return assistantwire.ExternalRef{Provider: "push", Container: assistantwire.ExternalRefNode{Kind: kind, ID: "x"}, Item: assistantwire.ExternalRefNode{ID: assistantwire.ExternalRefID(id)}}
	}
	a, b := ref("source", "1"), ref("chat", "2")
	if ExternalPathKey(nil) != "" || ExternalPathKey([]assistantwire.ExternalRef{a, b}) != "push\x1f\x1fsource\x1fx\x1f\x1f1\x00push\x1f\x1fchat\x1fx\x1f\x1f2" {
		t.Errorf("%q", ExternalPathKey([]assistantwire.ExternalRef{a, b}))
	}
}
