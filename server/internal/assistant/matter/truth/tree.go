package truth

import "slices"

// Tree is which steps belong to one matter. Closed steps in between keep a matter together, as they do for
// db.ReconcileMatters.
type Tree struct {
	parent map[string]string // of every step, closed ones too
}

// NewTree is an empty Tree. All of its steps are added before anything is asked of it.
func NewTree() *Tree { return &Tree{parent: map[string]string{}} }

// Add adds to-do id, a part of partOf ("": of none). step: it counts as a step of a matter.
func (t *Tree) Add(id, partOf string, step bool) {
	if step {
		t.parent[id] = partOf
	}
}

// Above is the steps that id is a part of, the one right above it first and its matter's root last. A root has none.
func (t *Tree) Above(id string) []string {
	var above []string
	for up := t.parent[id]; up != id && !slices.Contains(above, up); up = t.parent[up] {
		if _, step := t.parent[up]; !step {
			break
		}
		above = append(above, up)
	}
	return above
}
