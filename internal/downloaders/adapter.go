package downloaders

import (
	"context"
	"errors"
)

var ErrJobMissing = errors.New("backend job missing")

type Source struct {
	Kind           string `json:"kind"`
	URL            string `json:"url,omitempty"`
	Path           string `json:"path,omitempty"`
	FileID         string `json:"file_id,omitempty"`
	ExtractionCode string `json:"extraction_code,omitempty"`
}

type Attempt struct {
	ID     string
	TaskID string
	Source Source
	// Folder is the attempt-owned relative folder under the adapter's storage root.
	Folder string
}

type Observation struct {
	JobID    string
	Phase    string
	Progress float64
	Bytes    int64
	Total    int64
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
type Unsubmitted struct{ Err error }

func (e *Unsubmitted) Error() string { return e.Err.Error() }
func (e *Unsubmitted) Unwrap() error { return e.Err }
