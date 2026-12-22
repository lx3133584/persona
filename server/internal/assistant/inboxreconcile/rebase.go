package inboxreconcile

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
)

// recordKeys tell one nested record of an Inbox row from its replacement: a change of a record is only put on the same
// one, never on the conversation, suggestion or route that took its place.
var recordKeys = []string{"id", "version", "session_id", "rule_id", "event_id", "cursor"}

// listKeys name the entries of the row's lists that several writers add to. The other lists change as one value.
var listKeys = map[string][]string{
	"chain":               {"id"},
	"merged_from":         {"id"},
	"handoffs":            {"op", "machine_id", "session_id", "at"},
	"suggestion_attempts": {"version", "client_id"},
	// The notes queued for the item's conversation. Told ones go while others are on their way to storage: one that is
	// taken back must not come back with them.
	"pending": {"name", "text", "context", "machine", "session", "task_id", "card"},
}

// Rebase puts on dst what changed between from and to. All three are decoded JSON of one Inbox row (nil: no row), and
// none is modified. Everything the change did not touch stays dst's.
func Rebase(dst, from, to any) any { return rebase("", dst, from, to) }

// SetFields is row with those fields as they are in to.
func SetFields(row, to any, fields []string) any {
	r, ok := row.(map[string]any)
	t, _ := to.(map[string]any)
	if !ok {
		return row
	}
	r = maps.Clone(r)
	for _, key := range fields {
		if v := t[key]; v == nil {
			delete(r, key)
		} else {
			r[key] = v
		}
	}
	return r
}

func rebase(field string, dst, from, to any) any {
	if reflect.DeepEqual(from, to) {
		return dst
	}
	if reflect.DeepEqual(dst, from) { // nothing else changed it: it is what the change left, its lists in their order
		return to
	}
	if field == "chain_seq" { // a count of the numbers given out: neither side takes back the other's
		return larger(dst, to)
	}
	d, dok := dst.(map[string]any)
	f, fok := from.(map[string]any)
	t, tok := to.(map[string]any)
	// meta is a connector's own document: it is handed back as it was written, never as a mix of two.
	if dok && fok && tok && field != "meta" && sameKeys(recordKeys, d, f) {
		out := maps.Clone(d)
		for _, side := range []map[string]any{f, t} {
			for key := range side {
				if v := rebase(key, d[key], f[key], t[key]); v == nil {
					delete(out, key)
				} else {
					out[key] = v
				}
			}
		}
		return out
	}
	if keys := listKeys[field]; keys != nil {
		if out, ok := rebaseList(keys, dst, from, to); ok {
			return out
		}
	}
	return to
}

func larger(a, b any) any {
	x, _ := a.(json.Number)
	y, _ := b.(json.Number)
	n, _ := x.Int64()
	if m, _ := y.Int64(); n > m {
		return a
	}
	return b
}

// rebaseList changes the entries the change added, edited or removed, each found by its keys. It reports false when a
// list has an entry they do not tell apart: the change then stands as a whole.
func rebaseList(keys []string, dst, from, to any) (any, bool) {
	d, dok := indexed(keys, dst)
	f, fok := indexed(keys, from)
	t, tok := indexed(keys, to)
	if !dok || !fok || !tok {
		return nil, false
	}
	var out []any
	for _, e := range d {
		old, was := find(keys, f, e)
		now, is := find(keys, t, e)
		switch {
		case is && was:
			out = append(out, rebase("", e, old, now))
		case is:
			out = append(out, now)
		case !was:
			out = append(out, e)
		}
	}
	for _, e := range t {
		if _, was := find(keys, f, e); was {
			continue
		}
		if _, there := find(keys, d, e); !there {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		return nil, true
	}
	return out, true
}

func indexed(keys []string, list any) ([]map[string]any, bool) {
	if list == nil {
		return nil, true
	}
	raw, ok := list.([]any)
	if !ok {
		return nil, false
	}
	out := make([]map[string]any, 0, len(raw))
	for _, e := range raw {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, false
		}
		if _, twice := find(keys, out, m); twice {
			return nil, false
		}
		out = append(out, m)
	}
	return out, true
}

func find(keys []string, list []map[string]any, e map[string]any) (map[string]any, bool) {
	i := slices.IndexFunc(list, func(x map[string]any) bool { return sameKeys(keys, x, e) })
	if i < 0 {
		return nil, false
	}
	return list[i], true
}

func sameKeys(keys []string, a, b map[string]any) bool {
	return !slices.ContainsFunc(keys, func(k string) bool { return !reflect.DeepEqual(a[k], b[k]) })
}
