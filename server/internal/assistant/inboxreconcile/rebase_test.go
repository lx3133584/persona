package inboxreconcile

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRebase(t *testing.T) {
	for _, tc := range []struct{ name, dst, from, to, want string }{
		{"no change leaves the row alone", `{"parent":"b"}`, `{"parent":"a"}`, `{"parent":"a"}`, `{"parent":"b"}`},
		{"only what changed moves", `{"tier":"fyi","folder":"F"}`, `{"tier":"action"}`, `{"tier":"action","parent":{"id":"p"}}`,
			`{"tier":"fyi","folder":"F","parent":{"id":"p"}}`},
		{"a removed field goes", `{"parent":{"id":"p"},"tier":"fyi"}`, `{"parent":{"id":"p"}}`, `{}`, `{"tier":"fyi"}`},
		{"a record's own field", `{"agent":{"session_id":"s","state":"running","note":"kept"}}`, `{"agent":{"session_id":"s","state":"queued"}}`,
			`{"agent":{"session_id":"s","state":"queued","wake":true}}`, `{"agent":{"session_id":"s","state":"running","note":"kept","wake":true}}`},
		{"another record is replaced, not mixed", `{"suggestion":{"version":1,"text":"stored"}}`, `{}`, `{"suggestion":{"version":2,"text":"mine"}}`,
			`{"suggestion":{"version":2,"text":"mine"}}`},
		{"a change of a record that is gone brings its own", `{"agent":{"session_id":"new","state":"running"}}`,
			`{"agent":{"session_id":"old","state":"running"}}`, `{"agent":{"session_id":"old","state":"skipped"}}`,
			`{"agent":{"session_id":"old","state":"skipped"}}`},
		{"chain entries join", `{"chain":[{"id":"c1"},{"id":"c2","text":"stored"}]}`, `{"chain":[{"id":"c1"}]}`,
			`{"chain":[{"id":"c1"},{"id":"c3","text":"mine"}]}`, `{"chain":[{"id":"c1"},{"id":"c2","text":"stored"},{"id":"c3","text":"mine"}]}`},
		{"an entry put between others stays there", `{"chain":[{"id":"c1"},{"id":"c2"}],"tier":"fyi"}`, `{"chain":[{"id":"c1"},{"id":"c2"}]}`,
			`{"chain":[{"id":"c1"},{"id":"c3"},{"id":"c2"}]}`, `{"chain":[{"id":"c1"},{"id":"c3"},{"id":"c2"}],"tier":"fyi"}`},
		{"both sides count their chain entries", `{"chain_seq":5}`, `{"chain_seq":3}`, `{"chain_seq":4}`, `{"chain_seq":5}`},
		{"the later chain number stands", `{"chain_seq":4}`, `{"chain_seq":3}`, `{"chain_seq":6}`, `{"chain_seq":6}`},
		{"a first chain number", `{}`, `{}`, `{"chain_seq":2}`, `{"chain_seq":2}`},
		{"a change put back gives its chain numbers back", `{"chain_seq":4}`, `{"chain_seq":4}`, `{}`, `{}`},
		{"but not the other side's", `{"chain_seq":5}`, `{"chain_seq":4}`, `{}`, `{"chain_seq":5}`},
		{"a dropped chain entry goes", `{"chain":[{"id":"c1"},{"id":"c2"},{"id":"c3"}]}`, `{"chain":[{"id":"c1"},{"id":"c2"}]}`,
			`{"chain":[{"id":"c1"}]}`, `{"chain":[{"id":"c1"},{"id":"c3"}]}`},
		{"the last entry leaves no empty list", `{"chain":[{"id":"c1"}],"tier":"fyi"}`, `{"chain":[{"id":"c1"}]}`, `{}`, `{"tier":"fyi"}`},
		{"applied twice is applied once", `{"parent":"b","chain":[{"id":"c1"},{"id":"c2"}]}`, `{"parent":"a","chain":[{"id":"c1"}]}`,
			`{"parent":"b","chain":[{"id":"c1"},{"id":"c2"}]}`, `{"parent":"b","chain":[{"id":"c1"},{"id":"c2"}]}`},
		{"a connector's document is one value", `{"connector":{"thread":"t","meta":{"a":1}}}`, `{"connector":{"thread":"t","meta":{"a":0}}}`,
			`{"connector":{"thread":"t","meta":{"b":2}}}`, `{"connector":{"thread":"t","meta":{"b":2}}}`},
		{"a note told meanwhile takes no other's place", `{"pending":[{"name":"instructed","text":"told"}]}`,
			`{"pending":[{"name":"instructed","text":"told"},{"name":"instructed","text":"taken back","card":"c"}]}`,
			`{"pending":[{"name":"instructed","text":"taken back","card":"c"}]}`, `{}`},
		{"a note queued meanwhile brings no told one back", `{"pending":[{"name":"closed"}]}`, `{"pending":[{"name":"new_messages","text":"told"}]}`,
			`{"pending":[{"name":"new_messages","text":"told"},{"name":"instructed","text":"mine"}]}`, `{"pending":[{"name":"closed"},{"name":"instructed","text":"mine"}]}`},
		{"notes nobody can tell apart are one value", `{"pending":[{"name":"closed"},{"name":"closed"}]}`, `{"pending":[{"name":"closed"}]}`, `{}`, `{}`},
		{"no row yet", `null`, `null`, `{"id":"x"}`, `{"id":"x"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode := func(s string) (v any) {
				d := json.NewDecoder(strings.NewReader(s))
				d.UseNumber() // as the ledger reads its rows
				if err := d.Decode(&v); err != nil {
					t.Fatal(err)
				}
				return v
			}
			dst, from, to := decode(tc.dst), decode(tc.from), decode(tc.to)
			if got := Rebase(dst, from, to); !reflect.DeepEqual(got, decode(tc.want)) {
				raw, _ := json.Marshal(got)
				t.Fatalf("got %s, want %s", raw, tc.want)
			}
			if !reflect.DeepEqual(dst, decode(tc.dst)) || !reflect.DeepEqual(from, decode(tc.from)) || !reflect.DeepEqual(to, decode(tc.to)) {
				t.Fatal("an input was modified")
			}
		})
	}
	row := map[string]any{"parent": "a", "tier": "fyi"}
	if got := SetFields(row, map[string]any{"parent": "a"}, []string{"parent", "folder"}); !reflect.DeepEqual(got, row) {
		t.Fatalf("set to what it was: %v", got)
	}
	if got := SetFields(row, map[string]any{}, []string{"parent"}); !reflect.DeepEqual(got, map[string]any{"tier": "fyi"}) || row["parent"] != "a" {
		t.Fatalf("cleared: %v of %v", got, row)
	}
}
