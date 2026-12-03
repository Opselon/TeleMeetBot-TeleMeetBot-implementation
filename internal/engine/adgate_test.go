package engine

// Tests for the media-health gate: the two-consecutive-samples rule that
// stops one transient bad read (an ad swap, a slow eval) from reloading the
// media tab, and the rule that a recovery landing on an ad never resets the
// failure counter.
//
// These are pure-logic tests on mediaHealthGate (playback.go); the browser
// half of the same fix lives in adrecovery_test.go.

import "testing"

// TestWatchAdTransitionSingleBadSampleNoRecovery proves one bad sample never
// triggers a recovery: a single bad read followed by a healthy one must not
// reach healthBad.
func TestWatchAdTransitionSingleBadSampleNoRecovery(t *testing.T) {
	var g mediaHealthGate
	if v := g.observe(false, false); v != healthUnconfirmed {
		t.Fatalf("first bad sample: verdict %v, want healthUnconfirmed", v)
	}
	if v := g.observe(true, false); v != healthClean {
		t.Fatalf("healthy sample after one bad: verdict %v, want healthClean (no recovery may trigger)", v)
	}
}

// TestMediaHealthGateTwoConsecutiveBadSamplesRecover proves the second
// consecutive bad sample does trigger: the gate delays, it does not disable.
func TestMediaHealthGateTwoConsecutiveBadSamplesRecover(t *testing.T) {
	var g mediaHealthGate
	if v := g.observe(false, false); v != healthUnconfirmed {
		t.Fatalf("first bad sample: verdict %v, want healthUnconfirmed", v)
	}
	if v := g.observe(false, false); v != healthBad {
		t.Fatalf("second consecutive bad sample: verdict %v, want healthBad", v)
	}
}

// TestRecoverMediaLandsOnAdNotCountedRecovered proves an ad-healthy sample
// between two bad samples does not reset the streak: a recovery that lands
// on a pre-roll must not buy a fresh failure budget, or a video that is
// broken behind endless ads would never exhaust.
func TestRecoverMediaLandsOnAdNotCountedRecovered(t *testing.T) {
	var g mediaHealthGate
	g.observe(false, false)
	if v := g.observe(false, false); v != healthBad {
		t.Fatalf("two bad samples: verdict %v, want healthBad", v)
	}
	// The recovery runs and lands on an ad: healthy only because of the ad.
	if v := g.observe(true, true); v != healthAd {
		t.Fatalf("ad-healthy sample: verdict %v, want healthAd", v)
	}
	// The next bad sample must trigger at once: the ad did not reset the
	// consecutive-failure counter.
	if v := g.observe(false, false); v != healthBad {
		t.Fatalf("bad sample after an ad landing: verdict %v, want healthBad (the ad must not reset the failure counter)", v)
	}
}

// TestMediaHealthGateCleanSampleResets proves a genuinely clean sample (real
// content, no ad) does reset the streak, so a recovered stream is not
// punished for an old failure.
func TestMediaHealthGateCleanSampleResets(t *testing.T) {
	var g mediaHealthGate
	g.observe(false, false)
	if v := g.observe(true, false); v != healthClean {
		t.Fatalf("clean sample: verdict %v, want healthClean", v)
	}
	if v := g.observe(false, false); v != healthUnconfirmed {
		t.Fatalf("one bad sample after a clean one: verdict %v, want healthUnconfirmed (the streak must have reset)", v)
	}
}
