package tasks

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
	selected  placementStats
	probes    int
	attempts  []placementAttempt
	bestProbe placementStats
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
