package truth

import (
	"slices"
	"testing"
)

func TestTreeKeepsMattersTogether(t *testing.T) {
	tree := NewTree()
	for id, partOf := range map[string]string{"root": "", "closed": "root", "leaf": "closed", "other": "", "orphan": "gone", "a": "b", "b": "a", "self": "self", "c": "a"} {
		tree.Add(id, partOf, true)
	}
	tree.Add("note", "", false)
	tree.Add("reminder", "note", true)
	for id, want := range map[string][]string{"root": nil, "closed": {"root"}, "leaf": {"closed", "root"}, "other": nil, "orphan": nil, "note": nil,
		"reminder": nil, "unknown": nil, "self": nil, "a": {"b"}, "c": {"a", "b"}} { // a and b are a circle
		if got := tree.Above(id); !slices.Equal(got, want) {
			t.Errorf("above %s: %v, want %v", id, got, want)
		}
	}
}
