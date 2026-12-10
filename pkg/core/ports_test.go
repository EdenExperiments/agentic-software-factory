package core

import (
	"testing"
	"time"
)

func TestFixedClockNow(t *testing.T) {
	want := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clk := FixedClock{Time: want}
	if got := clk.Now(); !got.Equal(want) {
		t.Fatalf("FixedClock.Now() = %v, want %v", got, want)
	}
}

func TestDaemonStateIsValid(t *testing.T) {
	tests := []struct {
		state DaemonState
		want  bool
	}{
		{DaemonStateRunning, true},
		{DaemonStatePaused, true},
		{DaemonStateDraining, true},
		{DaemonState("unknown"), false},
		{DaemonState(""), false},
	}

	for _, tc := range tests {
		if got := tc.state.IsValid(); got != tc.want {
			t.Errorf("DaemonState(%q).IsValid() = %v, want %v", tc.state, got, tc.want)
		}
	}
}

func TestBudgetPoolIsValid(t *testing.T) {
	tests := []struct {
		pool BudgetPool
		want bool
	}{
		{BudgetPoolFactory, true},
		{BudgetPoolReviewExternal, true},
		{BudgetPool("other"), false},
		{BudgetPool(""), false},
	}

	for _, tc := range tests {
		if got := tc.pool.IsValid(); got != tc.want {
			t.Errorf("BudgetPool(%q).IsValid() = %v, want %v", tc.pool, got, tc.want)
		}
	}
}
