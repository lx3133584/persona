package host

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// Each key and the close are asked for on their own: who answers for one of them says nothing of the next.
func TestQuitThenCloseAsksAheadOfEachStep(t *testing.T) {
	gone, changed, refused := errors.New("gone"), errors.New("changed"), errors.New("refused")
	type answer struct {
		live bool
		err  error
	}
	yes, left := answer{live: true}, answer{}
	for _, c := range []struct {
		name       string
		who        []answer
		press      error
		shut       error
		did        []string
		gone, fail bool
	}{
		{"stays", []answer{yes, yes, yes}, nil, nil, []string{"key", "key", "close"}, false, false},
		{"leaves its shell", []answer{yes, left, left}, nil, nil, []string{"key", "close"}, false, false},
		{"left before", []answer{left, left}, nil, nil, []string{"close"}, false, false},
		{"no longer its own", []answer{{err: changed}}, nil, nil, nil, false, true},
		{"changes after a key", []answer{yes, {err: changed}}, nil, nil, []string{"key"}, false, true},
		{"changes after both keys", []answer{yes, yes, {err: changed}}, nil, nil, []string{"key", "key"}, false, true},
		{"changes once it left", []answer{yes, left, {err: changed}}, nil, nil, []string{"key"}, false, true},
		{"goes after a key", []answer{yes, {err: gone}}, nil, nil, []string{"key"}, true, true},
		{"goes at the key", []answer{yes}, gone, nil, []string{"key"}, true, true},
		{"a key fails", []answer{yes, yes, yes}, refused, nil, []string{"key", "key", "close"}, false, false},
		{"goes at the close", []answer{left, left}, nil, gone, []string{"close"}, true, true},
		{"the close is refused", []answer{left, left}, nil, refused, []string{"close"}, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var did []string
			asked := 0
			is, err := QuitThenClose(func(touched bool) (Agent, bool, error) {
				a := c.who[asked]
				asked++
				if touched != slices.Contains(did, "key") {
					t.Errorf("touched = %v after %v", touched, did)
				}
				return Agent{PaneID: "p"}, a.live, a.err
			}, func() error {
				did = append(did, "key")
				return c.press
			}, func(p Agent) error {
				if p.PaneID != "p" {
					t.Errorf("closes %q", p.PaneID)
				}
				did = append(did, "close")
				return c.shut
			}, func(err error) bool { return errors.Is(err, gone) })
			if !slices.Equal(did, c.did) || is != c.gone || (err != nil) != c.fail || asked != len(c.who) {
				t.Fatalf("did %v, gone %v, err %v, asked %d times; want %+v", did, is, err, asked, c)
			}
		})
	}
}

type closer struct{ space, slot string }

func (*closer) RenameSpace(context.Context, string, string) error { return nil }
func (*closer) RenameSlot(context.Context, string, string) error  { return nil }
func (c *closer) Close(_ context.Context, _ PaneRef, space, slot string) error {
	c.space, c.slot = space, slot
	return nil
}

type reaper struct {
	closer
	created *Created
}

func (r *reaper) Reap(_ context.Context, created *Created) error {
	r.created = created
	return nil
}

// A host with its own way to take a start's terminal back is asked for that, any other for a plain close.
func TestReapAsksTheHostThatCan(t *testing.T) {
	for _, c := range []struct{ made, space string }{{"", "of-the-start"}, {"made", "made"}} {
		plain, own, created := &closer{}, &reaper{}, &Created{SpaceID: c.made, SlotID: "tab"}
		if err := errors.Join(Reap(t.Context(), plain, created, "of-the-start"), Reap(t.Context(), own, created, "of-the-start")); err != nil {
			t.Fatal(err)
		}
		if plain.space != c.space || plain.slot != "tab" || own.created != created || own.slot != "" {
			t.Fatalf("closed %+v and %+v for %+v", plain, own, c)
		}
	}
}
