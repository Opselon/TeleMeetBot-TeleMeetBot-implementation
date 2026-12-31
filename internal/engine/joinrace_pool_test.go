package engine

import (
	"strings"
	"testing"
	"time"
)

func TestJoinRaceFastYield(t *testing.T) {
	if joinRaceYieldAttempts > 2 {
		t.Fatalf("yield attempts = %d, want <=2 (blocked is an instant per-IP verdict)", joinRaceYieldAttempts)
	}
	if joinRaceYieldAfter > 25*time.Second {
		t.Fatalf("yield after = %s, want <=25s", joinRaceYieldAfter)
	}
}

func TestJoinRaceSummaryLargePool(t *testing.T) {
	names := []string{"CH", "NL", "FR", "BE", "DE", "PL", "AT", "SE", "GB", "DK", "CZ", "FI", "IE", "ES", "CA", "NO"}
	var cands []JoinCandidateStatus
	for i, n := range names {
		state := joinCandQueued
		switch {
		case i < 7:
			state = joinCandRetry
		case i < 9:
			state = joinCandTrying
		}
		cands = append(cands, JoinCandidateStatus{Name: n, State: state})
	}
	got := joinRaceSummary(cands)
	for _, want := range []string{"tried 9/16", "SE trying", "7 blocked", "7 queued"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q: %s", want, got)
		}
	}
	// Small pools keep per-country detail.
	small := joinRaceSummary(cands[:4])
	if !strings.Contains(small, "CH "+joinCandRetry) {
		t.Fatalf("small pool summary = %s", small)
	}
}
