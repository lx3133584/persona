package todolist_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/todolist"
	"github.com/nwverse/persona/server/internal/bus"
)

// The hub unpacks a manager's list before it merges it and refuses one over bus.MaxMessage; the hub's stamp and the
// envelope need room below that. An answer that dropped its detail should also be one the caches can keep.
func TestListSizesFitTheRelay(t *testing.T) {
	if todolist.AnswerBytes > bus.MaxMessage-4<<20 {
		t.Errorf("an answer of %d bytes leaves the relay's %d no room", todolist.AnswerBytes, bus.MaxMessage)
	}
	if todolist.DetailBytes >= todolist.MaxResponseBytes {
		t.Errorf("detail goes at %d bytes, past what the cache keeps (%d)", todolist.DetailBytes, todolist.MaxResponseBytes)
	}
}

// fitted encodes a list whose open rows are o and settled ones the digit of the hour they closed in, each 99 bytes whole
// and 19 compact beside its comma, and answers each row's form (W or c) with its index, and last.
func fitted(t *testing.T, list string, keep, detail, limit int) (string, int) {
	t.Helper()
	form := func(mark string, size int) func(int) any {
		return func(i int) any { return fmt.Sprintf("%s%02d%s", mark, i, strings.Repeat("x", size-5)) }
	}
	closed := func(i int) (time.Time, bool) {
		return time.Date(2026, 12, 1, int(list[i]-'0'), 0, 0, 0, time.UTC), list[i] != 'o'
	}
	rows, last, err := todolist.FitRows(len(list), keep, detail, limit, closed, form("W", 99), form("c", 19))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(rows))
	for i, raw := range rows {
		got[i] = string(raw[1:4])
	}
	return strings.Join(got, " "), last
}

func TestFitRows(t *testing.T) {
	const roomy = 10_000
	for _, tc := range []struct {
		name, list          string
		keep, detail, limit int
		want                string
		last                int
	}{
		{"empty", "", 1, 0, 0, "", -1},
		{"everything whole", "o21o", 0, 400, roomy, "W00 W01 W02 W03", -1},
		{"one byte short", "o21o", 0, 399, roomy, "W00 W01 c02 W03", -1},
		{"one byte short, the old one closed last", "o12o", 0, 399, roomy, "W00 c01 W02 W03", -1},
		{"no older detail", "o21o", 0, 319, roomy, "W00 c01 c02 W03", -1},
		{"closed last stay whole", "o4321o", 2, 0, roomy, "W00 W01 W02 c03 c04 W05", -1},
		{"closed last stay whole wherever they are", "o1324o", 2, 0, roomy, "W00 c01 W02 c03 W04 W05", -1},
		{"closed together, in the list's order", "o1111o", 2, 0, roomy, "W00 W01 W02 c03 c04 W05", -1},
		{"compact fits exactly", "o21o", 0, 0, 240, "W00 c01 c02 W03", -1},
		{"the end of the list left out", "o21o", 0, 0, 239, "W00 c01 W03", 1},
		{"the end of the list left out, not what closed first", "o12o", 0, 0, 239, "W00 c01 W03", 1},
		{"open rows always there", "o4o32o1o", 0, 0, 0, "W00 c01 W02 W05 W07", 1},
		{"closed last never left out", "13245", 2, 0, 0, "c00 W03 W04", 0},
		{"as many as stay whole", "13245", 5, 0, 0, "W00 W01 W02 W03 W04", -1},
		{"only open rows", "ooo", 0, 0, 0, "W00 W01 W02", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, last := fitted(t, tc.list, tc.keep, tc.detail, tc.limit); got != tc.want || last != tc.last {
				t.Errorf("got %q, last %d; want %q, last %d", got, last, tc.want, tc.last)
			}
		})
	}
}

// At every size: open rows and those that closed last are whole and there, detail goes from what closed first, places go
// from the end of the list, the answer is within its limit once anything may go, and the rows after last are all that
// is missing.
func TestFitRowsAtEverySize(t *testing.T) {
	const list, keep = "3o71o526o4", 2
	for _, limit := range []int{0, 500, 560, 900, 1001} {
		for detail := range limit + 1 { // detail always goes before places
			got, last := fitted(t, list, keep, detail, limit)
			form, before := make(map[int]byte), -1
			for _, row := range strings.Fields(got) {
				i := int(row[1]-'0')*10 + int(row[2]-'0')
				if i <= before {
					t.Fatalf("detail %d, limit %d: %q is out of the list's order", detail, limit, got)
				}
				form[i], before = row[0], i
			}
			for i, mark := range list {
				if (mark == 'o' || mark == '7' || mark == '6') && form[i] != 'W' {
					t.Fatalf("detail %d, limit %d: row %d must stay whole in %q", detail, limit, i, got)
				}
				if form[i] == 0 && (last == -1 || i <= last) {
					t.Fatalf("detail %d, limit %d: row %d is missing and not after %d in %q", detail, limit, i, last, got)
				}
				for j, other := range list {
					if form[i] == 'c' && form[j] == 'W' && other != 'o' && other < mark {
						t.Fatalf("detail %d, limit %d: row %d has more than row %d, which closed later, in %q", detail, limit, j, i, got)
					}
				}
			}
			if last >= 0 && (form[last] == 0 || len(form) == len(list)) {
				t.Fatalf("detail %d, limit %d: %q, last %d", detail, limit, got, last)
			}
			if size := strings.Count(got, "W")*100 + strings.Count(got, "c")*20; size > limit && len(form) > 3+keep+1 {
				t.Fatalf("detail %d, limit %d: %q takes %d", detail, limit, got, size)
			}
		}
	}
}

func TestFitRowsReportsAnUnencodableRow(t *testing.T) {
	good := func(i int) any { return json.Number(fmt.Sprint(i + 1000)) }
	bad := func(int) any { return func() {} }
	closed := func(int) (time.Time, bool) { return time.Time{}, true }
	if _, _, err := todolist.FitRows(2, 1, 100, 100, closed, bad, good); err == nil {
		t.Error("whole: no error")
	}
	if _, _, err := todolist.FitRows(2, 1, 0, 100, closed, good, bad); err == nil {
		t.Error("compact: no error")
	}
}
