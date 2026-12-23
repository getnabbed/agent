package testsize

import "testing"

// Reduced is true exactly when the race detector and atomic coverage are
// both on, and Pick follows it.
func TestReducedFollowsRaceAndCoverage(t *testing.T) {
	want := raceEnabled && testing.CoverMode() == "atomic"

	if got := Reduced(); got != want {
		t.Fatalf("got Reduced = %v with race %v and cover mode %q, want %v", got, raceEnabled, testing.CoverMode(), want)
	}

	if got := Pick("full", "reduced"); (got == "reduced") != want {
		t.Fatalf("got Pick = %q with Reduced = %v", got, want)
	}

	t.Logf("race %v, cover mode %q: reduced %v", raceEnabled, testing.CoverMode(), Reduced())
}
