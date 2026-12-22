package transcript

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A turn that failed is asked about by when it stood, whatever the conversation did since; one that ended before it is not.
func TestRefusedSince(t *testing.T) {
	at := func(clock string, lines ...string) string { // every line of a turn, moved to clock
		return strings.NewReplacer("T12:00:0", "T"+clock+":0").Replace(strings.Join(lines, "\n"))
	}
	const ended = `"stop_reason":"end_turn"`
	refused := func(clock, turn string) string {
		return at(clock, refusalPrompt("u"+turn, ""), refusalOf("r"+turn, "u"+turn, "u"+turn, "a"))
	}
	answered := func(clock, turn string) string {
		return at(clock, refusalPrompt("u"+turn, ""), refusalReply("a"+turn, "u"+turn, "primary-model", ended))
	}
	padding := `{"type":"api-request-blob","content":"` + strings.Repeat("x", refusalReach) + `"}`
	stood := time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC) // in the turn of 12:00
	for _, tc := range []struct {
		name  string
		lines []string
		gone  []string
		want  bool
	}{
		{"it was refused, and another turn ended since", []string{answered("11:00", "0"), refused("12:00", "1"), answered("13:00", "2")}, nil, true},
		{"far back in the file", []string{refused("12:00", "1"), padding, answered("13:00", "2")}, nil, true},
		{"one since was refused", []string{answered("12:00", "1"), refused("13:00", "2"), answered("14:00", "3")}, nil, true},
		{"one before it was refused", []string{refused("11:00", "0"), answered("12:00", "1"), answered("13:00", "2")}, nil, false},
		{"none was", []string{answered("12:00", "1"), answered("13:00", "2")}, nil, false},
		{"it went on", []string{refused("12:00", "1"), at("12:00", refusalReply("a1", "r1", "primary-model", ended)), answered("13:00", "2")}, nil, false},
		{"the user went back over it", []string{answered("12:00", "1"), refused("13:00", "2"), answered("14:00", "3")}, []string{"u2", "r2"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.jsonl")
			addLines(t, path, tc.lines...)
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if got, had := RefusedSince(f, st.Size(), tc.gone, stood); got != tc.want || !had {
				t.Errorf("refused %t, a turn stood %t; want %t, true", got, had, tc.want)
			}
			if _, had := RefusedSince(f, st.Size(), tc.gone, stood.Add(-24*time.Hour)); had {
				t.Error("a turn is said to have stood the day before the first")
			}
		})
	}
}
