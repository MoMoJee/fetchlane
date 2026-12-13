package downloaders

import (
	"context"
	"encoding/json"
	"errors"
)

const MaxTorrentBytes = 2 << 20

var ErrJobMissing = errors.New("backend job missing")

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
	// Folder is the attempt-owned relative folder under the adapter's storage root.
	Folder string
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
	RelativePath string
	Size         int64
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

// AttemptCleaner removes provider-side staging after the attempt has stopped.
type AttemptCleaner interface {
	CleanupAttempt(context.Context, string) error
}
