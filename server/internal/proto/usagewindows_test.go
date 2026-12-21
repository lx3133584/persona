package proto

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAntigravityModelScopePartner(t *testing.T) {
	for name, want := range map[string]string{"partner": "claude/gpt", "partner models": "claude/gpt", " Partner Models ": "claude/gpt", "gemini": "gemini", "Gemini models": "gemini"} {
		if got := AntigravityModelScope(name); got != want {
			t.Errorf("scope of %q = %q, want %q", name, got, want)
		}
	}
}

func TestUsageBoardEnumsValid(t *testing.T) {
	for _, s := range []UsageSeatState{UsageSeatActive, UsageSeatCooling, UsageSeatFiveExhausted, UsageSeatWeekExhausted, UsageSeatDown} {
		if !s.Valid() {
			t.Errorf("seat state %q should be valid", s)
		}
	}
	if UsageSeatState("invalid").Valid() {
		t.Error("invalid seat state should fail Valid()")
	}
	for _, p := range []UsageFiveHourPolicy{UsageFiveHourMetered, UsageFiveHourUnlimited} {
		if !p.Valid() {
			t.Errorf("five hour policy %q should be valid", p)
		}
	}
	if UsageFiveHourPolicy("other").Valid() {
		t.Error("invalid five hour policy should fail Valid()")
	}
	for _, r := range []UsageWindowMissingReason{UsageWindowNone, UsageWindowUnreported} {
		if !r.Valid() {
			t.Errorf("missing reason %q should be valid", r)
		}
	}
	if UsageWindowMissingReason("other").Valid() {
		t.Error("invalid missing reason should fail Valid()")
	}
	for _, f := range []UsagePlanFamily{UsagePlanUnknown, UsagePlanFree, UsagePlanPlus, UsagePlanPro, UsagePlanMax, UsagePlanUltra, UsagePlanTeam} {
		if !f.Valid() {
			t.Errorf("plan family %q should be valid", f)
		}
	}
	if UsagePlanFamily("enterprise_custom").Valid() {
		t.Error("invalid plan family should fail Valid()")
	}
	for _, g := range []UsagePoolGroup{UsagePoolAccount, UsagePoolPrimary, UsagePoolPartner, UsagePoolFable} {
		if !g.Valid() {
			t.Errorf("pool group %q should be valid", g)
		}
	}
	if UsagePoolGroup("other").Valid() {
		t.Error("invalid pool group should fail Valid()")
	}
	for _, r := range []UsageWindowRole{UsageWindowFiveHour, UsageWindowWeekly, UsageWindowWeeklyFable} {
		if !r.Valid() {
			t.Errorf("window role %q should be valid", r)
		}
	}
	if UsageWindowRole("monthly").Valid() {
		t.Error("invalid window role should fail Valid()")
	}
	for _, s := range []UsageAntigravityStatus{UsageAntigravityOK, UsageAntigravityStale, UsageAntigravityError} {
		if !s.Valid() {
			t.Errorf("antigravity status %q should be valid", s)
		}
	}
	if UsageAntigravityStatus("down").Valid() {
		t.Error("invalid antigravity status should fail Valid()")
	}
	for _, c := range []UsageBoardErrorCode{
		UsageBoardErrorUnauthorized, UsageBoardErrorForbidden, UsageBoardErrorNotFound,
		UsageBoardErrorUnreachable, UsageBoardErrorTimeout, UsageBoardErrorBadResponse,
		UsageBoardErrorTooLarge, UsageBoardErrorRedirect, UsageBoardErrorServer,
		UsageBoardErrorUpstream,
	} {
		if !c.Valid() {
			t.Errorf("board error code %q should be valid", c)
		}
	}
	if UsageBoardErrorCode("free text").Valid() {
		t.Error("invalid board error code should fail Valid()")
	}
}

func TestUsageWindowsReplyForwardCompatJSON(t *testing.T) {
	now := time.Unix(1_760_000_000, 0).UTC()
	legacy := UsageWindowsReply{
		Accounts: []UsageAccount{{
			ID:        "codex-1",
			Provider:  "codex",
			Name:      "Codex Pro",
			SampledAt: now,
			Windows:   []UsageWindow{{Label: "7d", WindowMinutes: 10080, UsedPercent: 10}},
		}},
		CheckedAt:  now,
		CanRefresh: true,
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"board"`) || strings.Contains(string(raw), `"board_meta"`) {
		t.Fatalf("legacy reply must omit empty board fields: %s", raw)
	}

	rem := 80
	frac := 0.8059
	avg := 75
	reply := UsageWindowsReply{
		Accounts: []UsageAccount{{
			ID:        "antigravity-1",
			Provider:  "antigravity",
			Name:      "Google AI Ultra",
			SampledAt: now,
			Windows: []UsageWindow{{
				Label:         "7d",
				WindowMinutes: 10080,
				UsedPercent:   20,
				Board: &UsageBoardWindow{
					Role:              UsageWindowWeekly,
					PoolGroup:         UsagePoolPrimary,
					RemainingPct:      &rem,
					RemainingFraction: &frac,
					ResetsAtUnix:      now.Add(24 * time.Hour).Unix(),
				},
			}},
			Board: &UsageBoardAccount{
				EmailPrefix: "alice",
				PlanFamily:  UsagePlanUltra,
				SeatState:   UsageSeatActive,
				SelectedOn:  []string{"host-a"},
			},
		}},
		CheckedAt:  now,
		CanRefresh: true,
		BoardMeta: &UsageBoardMeta{
			ShownCheckedAtUnix:    now.Unix(),
			CodexCheckedAtUnix:    now.Add(-time.Minute).Unix(),
			ClaudeCheckedAtUnix:   now.Add(-2 * time.Minute).Unix(),
			WeeklyAvgRemainingPct: &avg,
			AntigravityStatus:     UsageAntigravityOK,
		},
	}
	raw, err = json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"claude_checked_at_unix"`) {
		t.Fatalf("expected claude_checked_at_unix in JSON: %s", raw)
	}
	var decoded UsageWindowsReply
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.BoardMeta == nil || decoded.BoardMeta.AntigravityStatus != UsageAntigravityOK || *decoded.BoardMeta.WeeklyAvgRemainingPct != 75 ||
		decoded.BoardMeta.CodexCheckedAtUnix != now.Add(-time.Minute).Unix() || decoded.BoardMeta.ClaudeCheckedAtUnix != now.Add(-2*time.Minute).Unix() {
		t.Fatalf("decoded board_meta mismatch: %+v", decoded.BoardMeta)
	}
	if decoded.Accounts[0].Board == nil || decoded.Accounts[0].Board.EmailPrefix != "alice" {
		t.Fatalf("decoded account board mismatch: %+v", decoded.Accounts[0].Board)
	}
	if decoded.Accounts[0].Windows[0].Board == nil || *decoded.Accounts[0].Windows[0].Board.RemainingPct != 80 || *decoded.Accounts[0].Windows[0].Board.RemainingFraction != 0.8059 {
		t.Fatalf("decoded window board mismatch: %+v", decoded.Accounts[0].Windows[0].Board)
	}
}
