package tasks

import "math"

// placementStats is relative to the volume's reported capacity. First and
// last follow logical order. Min and max describe the entire physical span.
type placementStats struct {
	First, Last, Min, Max, Weighted, Front15 float64
	Extents, Runs                            int
}

type placementAttempt struct {
	stats   placementStats
	outcome string
}

type placementResult struct {
	selected, best placementStats
	outcome        string
	attempts       []placementAttempt
}

const (
	preferredPlacementPct  = 15
	maxPlacementAveragePct = 25
	maxPlacementEndPct     = 45
)

func (s placementStats) preferred() bool { return s.Max <= preferredPlacementPct }

func (s placementStats) acceptable(size int64) bool {
	// A few ext4 extent boundaries do not make a slow allocation if they
	// remain physically adjacent. Reject clearly rearward or scattered runs.
	return s.Extents > 0 && s.Weighted <= maxPlacementAveragePct && s.Max <= maxPlacementEndPct && s.Runs <= max(8, int(size/(32<<20))+1)
}

func (s placementStats) betterThan(other placementStats) bool {
	if s.preferred() != other.preferred() {
		return s.preferred()
	}
	if s.Weighted != other.Weighted {
		return s.Weighted < other.Weighted
	}
	if s.Max != other.Max {
		return s.Max < other.Max
	}
	return s.Runs < other.Runs
}

// A good current allocation is worth retaining. Without room for a second
// full reservation, only a verified complete allocation still held on disk
// can be selected after the cursor budget expires.
func choosePlacementOutcome(stats, previous placementStats, size int64, exhausted bool) string {
	switch {
	case stats.preferred() && stats.acceptable(size):
		return "front_15"
	case stats.acceptable(size):
		return "early_available"
	case exhausted:
		return "budget_exhausted"
	case previous.Extents > 0 && math.Abs(stats.First-previous.First) < 0.01 && math.Abs(stats.Last-previous.Last) < 0.01 && math.Abs(stats.Weighted-previous.Weighted) < 0.01:
		return "rotate_inode"
	default:
		return "advance_cursor"
	}
}
