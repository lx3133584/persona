package supervisionstore

import (
	"context"
	"encoding/json"
	"slices"
)

// about is what a signal of a supervision digest says of whose it is.
type about struct {
	Todo      string
	RaisedBy  string `json:"raised_by"`
	SpaceSlug string `json:"space_slug"`
}

// OneSpace reports whether conversations ids and all that a supervision digest (its encoded signals) is about are in one
// space, "" being the assistant's own. Only then may each of them have the digest's words. task names the conversations a
// task belongs to, noted and told say where conversations are; a seat is in the space it leads. False for whatever one of
// them could not read or tell.
func (d Directory) OneSpace(ctx context.Context, digest string, ids []string, task func(id string) ([]string, bool),
	noted func(context.Context, []string) (map[string]string, error), told func(context.Context, string) (string, bool)) bool {
	var signals []about
	if json.Unmarshal([]byte(digest), &signals) != nil || len(signals) == 0 {
		return false
	}
	var spaces []string
	for _, g := range signals {
		of, found := task(g.Todo)
		if !found && (g.Todo != "" || g.RaisedBy+g.SpaceSlug == "") {
			return false
		}
		if ids = append(ids, of...); !found && g.RaisedBy != "" {
			ids = append(ids, g.RaisedBy)
		}
		if g.SpaceSlug != "" {
			spaces = append(spaces, g.SpaceSlug)
		}
	}
	seats, err := d.Spaces(ctx)
	if err != nil {
		return false
	}
	kept, err := noted(ctx, ids)
	if err != nil {
		return false
	}
	for _, id := range ids {
		space, known := kept[id]
		if i := slices.IndexFunc(seats, func(v Record) bool { return v.ID == id }); i >= 0 {
			space, known = seats[i].Space, true
		} else if !known && id != "" && (id == d.main || id == d.background) {
			known = true // the assistant's own by what they are, listed or not
		} else if !known {
			space, known = told(ctx, id)
		}
		if !known {
			return false
		}
		spaces = append(spaces, space)
	}
	return len(slices.Compact(spaces)) == 1
}
