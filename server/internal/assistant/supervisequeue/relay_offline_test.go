package supervisequeue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
)

func TestIsOfflineRelayError(t *testing.T) {
	const machineOffline = "machine_offline"
	tests := []struct {
		name string
		err  error
		code string
		want bool
	}{
		{name: "nil error", err: nil, code: machineOffline, want: false},
		{name: "apierr offline", err: fmt.Errorf("send: %w", apierr.ErrOffline), code: "", want: true},
		{name: "machine offline code", err: errors.New("offline"), code: machineOffline, want: true},
		{name: "unrelated error", err: errors.New("timeout"), code: "deadline", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsOfflineRelayError(tt.err, tt.code, machineOffline); got != tt.want {
				t.Fatalf("IsOfflineRelayError(%v, %q) = %v, want %v", tt.err, tt.code, got, tt.want)
			}
		})
	}
}

func TestOfflineTrackerBackoffAndLogThrottling(t *testing.T) {
	const conv = "conv-offline"
	base := 30 * time.Second
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	var tracker OfflineTracker
	wantDelays := []time.Duration{
		30 * time.Second,
		time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		5 * time.Minute,
		5 * time.Minute,
	}

	for i, wantDelay := range wantDelays {
		delay, shouldLog, suppressed := tracker.Record(conv, base, OfflineBackoffMax, OfflineLogInterval, now)
		if delay != wantDelay {
			t.Fatalf("attempt %d: delay = %s, want %s", i+1, delay, wantDelay)
		}
		if got := tracker.Remaining(conv, now.Add(delay/2)); got != delay-delay/2 {
			t.Fatalf("attempt %d: Remaining = %s, want %s", i+1, got, delay-delay/2)
		}
		if got := tracker.Remaining(conv, now.Add(delay)); got != 0 {
			t.Fatalf("attempt %d: Remaining at deadline = %s, want 0", i+1, got)
		}
		switch i {
		case 0:
			if !shouldLog || suppressed != 0 {
				t.Fatalf("attempt 1: shouldLog=%v suppressed=%d, want true, 0", shouldLog, suppressed)
			}
		case 4:
			// Elapsed since first log: 30s + 1m + 2m + 4m = 7m30s < 10m -> still suppressed.
			if shouldLog || suppressed != 0 {
				t.Fatalf("attempt 5: shouldLog=%v suppressed=%d, want false, 0", shouldLog, suppressed)
			}
		case 5:
			// Elapsed since first log: 7m30s + 5m = 12m30s >= 10m -> logs with 4 suppressed attempts.
			if !shouldLog || suppressed != 4 {
				t.Fatalf("attempt 6: shouldLog=%v suppressed=%d, want true, 4", shouldLog, suppressed)
			}
		}
		now = now.Add(delay)
	}

	if got := tracker.Fails(conv); got != len(wantDelays) {
		t.Fatalf("Fails = %d, want %d", got, len(wantDelays))
	}
	if got := tracker.Len(); got != 1 {
		t.Fatalf("Len = %d, want 1", got)
	}

	// Clearing (on reconnect or successful delivery) resets both backoff and log throttle.
	if !tracker.Clear(conv) {
		t.Fatal("Clear returned false for tracked conversation")
	}
	if tracker.Clear(conv) {
		t.Fatal("second Clear returned true")
	}
	if got := tracker.Remaining(conv, now); got != 0 {
		t.Fatalf("Remaining after Clear = %s, want 0", got)
	}
	delay, shouldLog, suppressed := tracker.Record(conv, base, OfflineBackoffMax, OfflineLogInterval, now)
	if delay != base || !shouldLog || suppressed != 0 {
		t.Fatalf("after Clear: delay=%s shouldLog=%v suppressed=%d, want %s true 0", delay, shouldLog, suppressed, base)
	}
}

func TestOfflineTrackerRecordIfOfflineAndRelayFailureLog(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var tracker OfflineTracker

	if d, line, ok := tracker.RecordIfOffline("conv-1234", "conv-1234", errors.New("busy"), "busy", "machine_offline", 30*time.Second, now); ok || d != 0 || line != "" {
		t.Fatalf("non-offline error returned delay=%s line=%q ok=%v", d, line, ok)
	}

	offlineErr := fmt.Errorf("machine m4: %w", apierr.ErrOffline)
	d1, line1, ok1 := tracker.RecordIfOffline("conv-1234", "conv-1234", offlineErr, "machine_offline", "machine_offline", 30*time.Second, now)
	if !ok1 || d1 != 30*time.Second || !strings.Contains(line1, "next retry in 30s") {
		t.Fatalf("first offline attempt: delay=%s line=%q ok=%v", d1, line1, ok1)
	}
	if got := RelayFailureLog("conv-1234", offlineErr, ok1, line1); got != line1 {
		t.Fatalf("RelayFailureLog(first) = %q, want %q", got, line1)
	}

	d2, line2, ok2 := tracker.RecordIfOffline("conv-1234", "conv-1234", offlineErr, "machine_offline", "machine_offline", 30*time.Second, now.Add(30*time.Second))
	if !ok2 || d2 != time.Minute || line2 != "" {
		t.Fatalf("second offline attempt: delay=%s line=%q ok=%v", d2, line2, ok2)
	}
	if got := RelayFailureLog("conv-1234", offlineErr, ok2, line2); got != "" {
		t.Fatalf("RelayFailureLog(suppressed) = %q, want empty", got)
	}

	otherErr := errors.New("transient error")
	if got := RelayFailureLog("conv-1234", otherErr, false, ""); got != "relay to conv-1234: transient error" {
		t.Fatalf("RelayFailureLog(non-offline) = %q", got)
	}
}

func TestFormatOfflineRelayLog(t *testing.T) {
	err := errors.New("machine is offline")
	first := FormatOfflineRelayLog("conv-1234", err, 30*time.Second, 0)
	if !strings.Contains(first, "next retry in 30s") || strings.Contains(first, "suppressed") {
		t.Fatalf("unexpected first log: %q", first)
	}
	later := FormatOfflineRelayLog("conv-1234", err, 5*time.Minute, 4)
	if !strings.Contains(later, "next retry in 5m0s") || !strings.Contains(later, "4 earlier offline attempts suppressed") {
		t.Fatalf("unexpected throttled log: %q", later)
	}
}

func TestChainCtxFunc(t *testing.T) {
	var order []string
	first := func(context.Context) { order = append(order, "first") }
	second := func(context.Context) { order = append(order, "second") }
	if ChainCtxFunc(nil, nil) != nil {
		t.Fatal("ChainCtxFunc(nil, nil) must be nil")
	}
	ChainCtxFunc(first, nil)(context.Background())
	ChainCtxFunc(nil, second)(context.Background())
	ChainCtxFunc(first, second)(context.Background())
	want := []string{"first", "second", "first", "second"}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

// The day is counted from the moment a message was sent, to the instant, and only for what one conversation wrote to another.
func TestOnlyOrdinaryMessagesExpireAfterADay(t *testing.T) {
	sent := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		tool, from, to string
		after          time.Duration
		want           bool
	}{
		{"conversation_send", "a", "b", 24*time.Hour - time.Nanosecond, false},
		{"conversation_send", "a", "b", 24 * time.Hour, true},
		{"conversation_new", "a", "b", 24 * time.Hour, true},
		{"conversation_send", "a", "a", 48 * time.Hour, false},
		{"conversation_send", "", "b", 48 * time.Hour, false},
		{"supervise", "supervise", "b", 48 * time.Hour, false},
		{"ask_answer", "a", "b", 48 * time.Hour, false},
	} {
		if got := Expired(Ordinary(tc.tool, tc.from, tc.to), sent, sent.Add(tc.after)); got != tc.want {
			t.Errorf("%s from %q to %q after %s: expired %v, want %v", tc.tool, tc.from, tc.to, tc.after, got, tc.want)
		}
	}
	if Expired(true, time.Time{}, sent) {
		t.Error("a message that does not say when it was sent never expires")
	}
}

// The day of a message begins when it was last held for a stopped receiver. The due that the rate of messages gives is
// minutes away and does not move it.
func TestDayBeginsOnceTheReceiverIsNotStopped(t *testing.T) {
	sent := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		held, from time.Time
	}{
		{"never held", time.Time{}, sent},
		{"held at once", sent.Add(time.Second), sent.Add(time.Second)},
		{"held for three days", sent.Add(72 * time.Hour), sent.Add(72 * time.Hour)},
	} {
		if got := DayFrom(sent, tc.held); !got.Equal(tc.from) {
			t.Errorf("%s: its day begins at %s, want %s", tc.name, got, tc.from)
		}
	}
}
