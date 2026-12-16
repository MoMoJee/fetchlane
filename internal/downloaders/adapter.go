package downloaders

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

const MaxTorrentBytes = 2 << 20

var ErrJobMissing = errors.New("backend job missing")

var ErrInvalidOutput = errors.New("backend artifact failed verification")

type Source struct {
	Kind           string `json:"kind"`
	URL            string `json:"url,omitempty"`
	Path           string `json:"path,omitempty"`
	FileID         string `json:"file_id,omitempty"`
	ExtractionCode string `json:"extraction_code,omitempty"`
	Torrent        string `json:"torrent,omitempty"`
	Name           string `json:"name,omitempty"`
}

type Attempt struct {
	ID       string
	TaskID   string
	Priority int
	Source   Source
	Options  map[string]json.RawMessage
	// BeforeSubmit commits a fence before the first native task mutation.
	BeforeSubmit func(context.Context) error
	// ReserveBytes admits a known total before an adapter starts writing payload data.
	ReserveBytes func(context.Context, int64) error
	// StageOutput may make a durable, unpublished copy of a verified output.
	// The adapter must finish this call before releasing the attempt to cleanup.
	StageOutput func(context.Context, Output) error
	// StageRanges may mirror checked intervals while a backend still receives data.
	OpenRangeBatch func(context.Context, []Output) (func(context.Context, RangeStream) error, func() error, error)
	// Folder is the attempt-owned relative folder under the adapter's storage root.
	Folder string
}

type RangeChunk struct {
	// StagingCRC is a transient check of local I/O for fresh full ranges only.
	// Never serialized. Resumed and stitched ranges use SHA256 on both reads.
	StagingCRC     *uint32
	Offset, Length int64
	SHA256         string
}

type RangeCompletion struct {
	SourceModified time.Time
}

// RangeStream is valid only during StageRanges. Snapshot returns newly committed
// intervals in completion order. Publication requires a successful Final value.
type RangeStream struct {
	Output   Output
	Source   io.ReaderAt
	Changes  <-chan struct{}
	Snapshot func(from int) []RangeChunk
	Final    <-chan RangeCompletion
}

type Observation struct {
	JobID       string
	Phase       string
	Progress    float64
	Bytes       int64
	Total       int64
	Speed       *int64
	SpeedSource string
	NativeState string
}

type Output struct {
	Transferred  bool `json:"-"`
	RelativePath string
	Size         int64
	ExactSize    bool
	SHA256       string
}

type Adapter interface {
	Submit(context.Context, Attempt) (Observation, error)
	Query(context.Context, string) (Observation, error)
	Cancel(context.Context, string) error
	Reconcile(context.Context, Attempt) (Observation, error)
	Outputs(context.Context, Attempt, string) ([]Output, error)
}

// Unsubmitted reports a failure before the backend could receive a task mutation.
type Unsubmitted struct {
	Err     error
	Cleanup bool
}

func (e *Unsubmitted) Error() string { return e.Err.Error() }
func (e *Unsubmitted) Unwrap() error { return e.Err }

// AttemptResumer restarts a recorded paused job with its existing attempt lease.
type AttemptResumer interface {
	Resume(context.Context, string) error
}

// AttemptCleaner removes provider-side staging after the attempt has stopped.
type AttemptCleaner interface {
	CleanupAttempt(context.Context, string) error
}

// JobCleaner also checks the persisted native ID when it can differ from the attempt.
type JobCleaner interface {
	CleanupJob(ctx context.Context, attemptID, jobID string) error
}
