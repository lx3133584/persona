package supervisequeue

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Reports waiting together keep the newer one's evidence first, whatever the queue's limit leaves out.
func TestJoinReportEvidenceKeepsTheNewest(t *testing.T) {
	at := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)
	report := func(minute int, lines ...string) []ReportedLine {
		return ReportedLines(lines, nil, at.Add(time.Duration(minute)*time.Minute))
	}
	old := report(1, "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l")
	got, times := JoinReportEvidence(old, report(5, "deploy failed", "b"))
	if len(got) != 12 || len(times) != 12 || got[0] != "deploy failed" || got[1] != "b" || got[2] != "a" || got[11] != "k" {
		t.Fatalf("joined = %v at %v", got, times)
	}
	// Each line keeps the time of the last report that had it, also through the next join and in whichever order.
	first := ReportedLines(got[:3], times[:3], at.Add(time.Hour))
	for _, pair := range [][2][]ReportedLine{{first, report(3, "fixed")}, {report(3, "fixed"), first}} {
		again, times := JoinReportEvidence(pair[0], pair[1])
		if strings.Join(again, ",") != "deploy failed,b,fixed,a" {
			t.Fatalf("joined again = %v", again)
		}
		for i, minute := range []int{5, 5, 3, 1} {
			if !times[i].Equal(at.Add(time.Duration(minute) * time.Minute)) {
				t.Errorf("%q was reported at %v", again[i], times[i])
			}
		}
	}
	if none, _ := JoinReportEvidence(nil, nil); old[0].text != "a" || none != nil {
		t.Fatal("the reports' own evidence changed")
	}
}

func TestReportRateAllowRetryAndRelease(t *testing.T) {
	var rate ReportRate
	base := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	const limit = 10
	const window = 10 * time.Minute

	for i := range limit {
		ok, retry := rate.AllowRetry("box", "s1", base.Add(time.Duration(i)*10*time.Second), limit, window)
		if !ok || retry != 0 {
			t.Fatalf("call %d: ok=%v retry=%v, want true 0", i, ok, retry)
		}
	}

	// 11th call within the window is rate-limited with retry duration until the oldest entry expires.
	at := base.Add(2 * time.Minute)
	ok, retry := rate.AllowRetry("box", "s1", at, limit, window)
	if ok {
		t.Fatal("expected 11th call to be rate-limited")
	}
	wantRetry := 8 * time.Minute
	if retry != wantRetry || RetryAfterSeconds(retry) != 480 {
		t.Fatalf("retry = %v (%ds), want %v (480s)", retry, RetryAfterSeconds(retry), wantRetry)
	}

	// Releasing a rejected reservation frees exactly one slot.
	rate.Release("box", "s1", base.Add(90*time.Second))
	if ok, _ := rate.AllowRetry("box", "s1", at, limit, window); !ok {
		t.Fatal("expected slot to be reusable after Release")
	}
	if ok, _ := rate.AllowRetry("box", "s1", at, limit, window); ok {
		t.Fatal("expected limit to hold again after refilling released slot")
	}

	// Once the oldest timestamp ages out of the window, a new report is allowed.
	if ok, retry := rate.AllowRetry("box", "s1", base.Add(window), limit, window); !ok || retry != 0 {
		t.Fatalf("after window expiry: ok=%v retry=%v, want true 0", ok, retry)
	}
}

func TestFormatReportArgsError(t *testing.T) {
	type waitTarget struct {
		Kind string `json:"kind"`
		Ref  string `json:"ref"`
	}
	type waitState struct {
		WaitingOn string     `json:"waiting_on"`
		Target    waitTarget `json:"wait_target"`
		Reason    string     `json:"reason"`
	}
	type payload struct {
		Kind     string     `json:"kind"`
		Text     string     `json:"text"`
		Evidence []string   `json:"evidence"`
		Step     int        `json:"step"`
		Urgent   *bool      `json:"urgent"`
		Wait     *waitState `json:"wait_state"`
	}

	cases := []struct {
		name      string
		raw       string
		wantParts []string
		forbid    []string
	}{
		{
			name:      "evidence string",
			raw:       `{"kind":"done","text":"ok","evidence":"tests passed"}`,
			wantParts: []string{`field "evidence"`, "JSON array of strings", "example:"},
			forbid:    []string{"[]string"},
		},
		{
			name:      "wait_target string",
			raw:       `{"kind":"done","text":"waiting","wait_state":{"waiting_on":"external","wait_target":"PR #1","reason":"CI"}}`,
			wantParts: []string{`field "wait_state.wait_target"`, `{"ref":"..."`, "example:"},
			forbid:    []string{"waitTarget"},
		},
		{
			name:      "wait_state string",
			raw:       `{"kind":"done","text":"waiting","wait_state":"waiting on CI"}`,
			wantParts: []string{`field "wait_state"`, `"waiting_on":"user|external|dependency|date"`, `"wait_target":{"ref":"..."}`},
			forbid:    []string{"waitState"},
		},
		{
			name:      "kind number",
			raw:       `{"kind":123,"text":"ok"}`,
			wantParts: []string{`field "kind"`, "progress, question, blocked or done", "example:"},
		},
		{
			name:      "syntax error",
			raw:       `{"kind":"done",`,
			wantParts: []string{"invalid JSON", `--json-file`, `"kind":"progress"`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var p payload
			err := json.Unmarshal([]byte(tc.raw), &p)
			if err == nil {
				t.Fatalf("expected unmarshal error for %s", tc.raw)
			}
			got := FormatReportArgsError(err).Error()
			for _, want := range tc.wantParts {
				if !strings.Contains(got, want) {
					t.Errorf("error %q missing %q", got, want)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(got, bad) {
					t.Errorf("error %q leaked Go type %q", got, bad)
				}
			}
		})
	}
}

// However many reports there are and however long, each is said: whole when it is short, else its start and its end. The
// whole stays within its room until the least of each takes more.
func TestJoinedReportWordsLeaveNoneOut(t *testing.T) {
	for _, sizes := range [][]int{
		{40}, {40, 50}, {3100, 7, 3100}, {7, 3100, 3100}, {3100, 3100, 7}, {reportWordsMax * 3, 40, reportWordsMax * 3},
		{2000, 2000, 1994}, {2000, 2000, 1995}, {5990, 7}, {5990, 8}, slices.Repeat([]int{700, 9}, 40), slices.Repeat([]int{9}, 3000),
	} {
		var words []string
		for i, size := range sizes {
			name := []rune(fmt.Sprintf("甲%d乙", i))
			words = append(words, string(name)+strings.Repeat("丙", max(size-2*len(name), 0))+string(name))
		}
		got := JoinReportWords(append(words, words...)...) // said again, it is said once
		least := 0
		for i, w := range words {
			size := utf8.RuneCountInString(w)
			least += min(size, reportWordsMin) + 3
			name := fmt.Sprintf("甲%d乙", i)
			if strings.Count(got, name) != 2 {
				t.Fatalf("%d reports: report %d of %d characters is not said once from start to end", len(words), i, size)
			}
			if size <= reportWordsMin && !strings.Contains(got, w) {
				t.Fatalf("%d reports: the short report %d is cut", len(words), i)
			}
		}
		if n := utf8.RuneCountInString(got); n > max(reportWordsMax, least) {
			t.Fatalf("%d reports take %d characters", len(words), n)
		}
	}
}

func TestAdmitInvestigationOptIn(t *testing.T) {
	for _, tc := range []struct {
		name            string
		findings        int
		readonly, optIn bool
		wantErr         bool
	}{
		{"writable without opt-in rejects", 1, false, false, true},
		{"writable with opt-in allows", 1, false, true, false},
		{"readonly without opt-in allows", 1, true, false, false},
		{"an empty list needs no opt-in", 0, false, false, false},
	} {
		if err := AdmitInvestigationOptIn(tc.findings, tc.readonly, tc.optIn); (err != nil) != tc.wantErr {
			t.Errorf("%s: %v, want error %t", tc.name, err, tc.wantErr)
		}
	}
}
