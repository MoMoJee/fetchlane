package tasks

import "testing"

func TestPlacementCursorKeepsCompleteTailAtBudget(t *testing.T) {
	tail := placementStats{First: 83, Last: 85, Max: 85, Weighted: 84, Extents: 8, Runs: 2}
	front := placementStats{First: 7, Last: 12, Max: 12, Weighted: 9, Extents: 8, Runs: 2}
	early := placementStats{First: 16, Last: 20, Max: 20, Weighted: 18, Extents: 8, Runs: 2}
	for _, c := range []struct {
		now, previous placementStats
		exhausted     bool
		want          string
	}{
		{tail, placementStats{}, false, "advance_cursor"},
		{tail, tail, false, "rotate_inode"},
		{tail, tail, true, "budget_exhausted"},
		{front, tail, false, "front_15"},
		{early, tail, false, "early_available"},
	} {
		if got := choosePlacementOutcome(c.now, c.previous, 40<<30, c.exhausted); got != c.want {
			t.Fatalf("%+v: %s", c, got)
		}
	}
}
