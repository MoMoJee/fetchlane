package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"syscall"
)

type Problem struct {
	Status            int             `json:"-"`
	Code              any             `json:"code"`
	RawMessage        string          `json:"raw_message,omitempty"`
	Source            string          `json:"source"`
	HTTPStatus        int             `json:"http_status,omitempty"`
	Errno             any             `json:"errno,omitempty"`
	UpstreamRequestID json.RawMessage `json:"upstream_request_id,omitempty"`
	HitCode           json.RawMessage `json:"hitcode,omitempty"`
	TaskID            string          `json:"task_id,omitempty"`
	RequestID         string          `json:"request_id,omitempty"`
	Retryable         bool            `json:"retryable"`
}

func (p *Problem) Error() string { return fmt.Sprintf("%s: %v: %s", p.Source, p.Code, p.RawMessage) }

func NewProblem(status int, code, message string) *Problem {
	return &Problem{Status: status, Code: code, RawMessage: message, Source: "fetchlane"}
}

func WriteError(w http.ResponseWriter, err error) {
	var p *Problem
	if !errors.As(err, &p) {
		p = NewProblem(500, "internal_error", "Internal service error")
		var errno syscall.Errno
		if errors.As(err, &errno) {
			p.Source = "filesystem"
			p.Code = uint64(errno)
			p.RawMessage = errno.Error()
		}
	}
	copy := *p
	copy.RequestID = w.Header().Get("X-Request-ID")
	if copy.Status < 400 || copy.Status > 599 {
		copy.Status = 502
	}
	WriteJSON(w, copy.Status, &copy)
}

func RequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func ReadJSON(w http.ResponseWriter, r *http.Request, value any) error {
	return ReadJSONLimit(w, r, value, 1<<20)
}

func ReadJSONLimit(w http.ResponseWriter, r *http.Request, value any, limit int64) error {
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		return NewProblem(415, "content_type", "Expected JSON body")
	}
	body := http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return NewProblem(400, "invalid_json", "Invalid JSON body")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return NewProblem(400, "invalid_json", "Expected one JSON value")
	}
	return nil
}
