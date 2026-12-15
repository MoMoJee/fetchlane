package baidu

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

var attemptName = regexp.MustCompile(`^[a-f0-9]{32}$`)

type Adapter struct {
	Client *Client
	SSD    string
	mu     sync.Mutex
	jobs   map[string]*job
}
type job struct {
	done               chan struct{}
	cancel             context.CancelFunc
	transferred, total atomic.Int64
	err                error
	output             string
	cancelled          bool
}

type checkpoint struct {
	ID   string `json:"id"`
	Size int64  `json:"size"`
	MD5  string `json:"md5"`
	Name string `json:"name"`
}

func NewAdapter(client *Client, ssd string) *Adapter {
	return &Adapter{Client: client, SSD: ssd, jobs: make(map[string]*job)}
}

func (a *Adapter) Submit(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	if !attemptName.MatchString(attempt.Folder) || attempt.Folder != attempt.ID {
		return downloaders.Observation{}, errors.New("invalid Baidu attempt folder")
	}
	a.mu.Lock()
	if a.jobs[attempt.ID] != nil {
		a.mu.Unlock()
		return a.Query(ctx, attempt.ID)
	}
	run, cancel := context.WithCancel(ctx)
	j := &job{done: make(chan struct{}), cancel: cancel}
	a.jobs[attempt.ID] = j
	a.mu.Unlock()
	go func() {
		defer close(j.done)
		defer cancel()
		j.output, j.err = a.download(run, attempt, j)
		j.cancelled = errors.Is(j.err, context.Canceled)
	}()
	return downloaders.Observation{JobID: attempt.ID, Phase: "running"}, nil
}

func (a *Adapter) Reconcile(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	return a.Submit(ctx, attempt)
}

func (a *Adapter) Query(ctx context.Context, id string) (downloaders.Observation, error) {
	a.mu.Lock()
	j := a.jobs[id]
	a.mu.Unlock()
	if j == nil {
		return downloaders.Observation{}, downloaders.ErrJobMissing
	}
	o := downloaders.Observation{JobID: id, Phase: "running", Bytes: j.transferred.Load(), Total: j.total.Load()}
	if o.Total > 0 {
		o.Progress = 100 * float64(o.Bytes) / float64(o.Total)
	}
	select {
	case <-j.done:
		if j.cancelled {
			o.Phase = "cancelled"
			return o, nil
		}
		if j.err != nil {
			o.Phase = "failed"
			return o, j.err
		}
		o.Phase = "complete"
		o.Progress = 100
		return o, nil
	default:
		return o, nil
	}
}

func (a *Adapter) Cancel(ctx context.Context, id string) error {
	a.mu.Lock()
	j := a.jobs[id]
	a.mu.Unlock()
	if j == nil {
		return downloaders.ErrJobMissing
	}
	j.cancel()
	select {
	case <-j.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *Adapter) Outputs(ctx context.Context, attempt downloaders.Attempt, id string) ([]downloaders.Output, error) {
	o, err := a.Query(ctx, id)
	if err != nil {
		return nil, err
	}
	if o.Phase != "complete" || id != attempt.ID {
		return nil, errors.New("Baidu result is not available")
	}
	a.mu.Lock()
	j := a.jobs[id]
	a.mu.Unlock()
	return []downloaders.Output{{RelativePath: attempt.Folder + "/" + j.output, Size: o.Total}}, nil
}

func (a *Adapter) download(ctx context.Context, attempt downloaders.Attempt, j *job) (string, error) {
	metadata, err := a.Client.metadata(ctx, attempt.Source, attempt.ID, true)
	if err != nil {
		return "", err
	}
	name := metadata.Name
	if name == "" {
		name = filepath.Base(metadata.Path)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || strings.HasPrefix(name, ".fetchlane-") || metadata.Size < 0 {
		return "", httpapi.NewProblem(502, "baidu_file_name", "Baidu returned invalid file metadata")
	}
	if attempt.ReserveBytes != nil {
		if err := attempt.ReserveBytes(ctx, metadata.Size); err != nil {
			return "", err
		}
	}
	j.total.Store(metadata.Size)
	root, err := os.OpenRoot(a.SSD)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.MkdirAll(attempt.Folder, 0700); err != nil {
		return "", err
	}
	folder, err := root.OpenRoot(attempt.Folder)
	if err != nil {
		return "", err
	}
	defer folder.Close()
	manifest := checkpoint{ID: string(metadata.ID), Size: metadata.Size, MD5: metadata.MD5, Name: name}
	previous, _ := folder.ReadFile(".fetchlane-source.json")
	var saved checkpoint
	if json.Unmarshal(previous, &saved) != nil || saved != manifest {
		if err := folder.Remove(".fetchlane-part"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		encoded, _ := json.Marshal(manifest)
		if err := folder.WriteFile(".fetchlane-source.json", encoded, 0600); err != nil {
			return "", err
		}
	}
	const temp = ".fetchlane-part"
	out, err := folder.OpenFile(temp, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer out.Close()
	offset, err := out.Seek(0, io.SeekEnd)
	if err != nil {
		return "", err
	}
	if offset > metadata.Size {
		return "", httpapi.NewProblem(502, "baidu_partial_size", "Local partial exceeds Baidu source length")
	}
	j.transferred.Store(offset)
	if offset < metadata.Size {
		body, err := a.Client.stream(ctx, metadata, offset, attempt.Priority)
		if err != nil {
			return "", err
		}
		defer body.Close()
		buffer := make([]byte, 1<<20)
		lastSync := time.Now()
		for offset < metadata.Size {
			want := min(int64(len(buffer)), metadata.Size-offset)
			n, readErr := io.ReadFull(sharedBudget.reader(ctx, body), buffer[:want])
			if n > 0 {
				if _, err := out.Write(buffer[:n]); err != nil {
					return "", err
				}
				offset += int64(n)
				j.transferred.Store(offset)
			}
			if time.Since(lastSync) >= time.Minute {
				if err := out.Sync(); err != nil {
					return "", err
				}
				lastSync = time.Now()
			}
			if readErr != nil {
				return "", readErr
			}
		}
	}
	if err := out.Sync(); err != nil {
		return "", err
	}
	if len(metadata.MD5) == 32 {
		if _, err := out.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		h, err := newSourceMD5()
		if err != nil {
			return "", err
		}
		if _, err := io.Copy(h, out); err != nil {
			return "", err
		}
		if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), metadata.MD5) {
			return "", httpapi.NewProblem(502, "baidu_integrity", "Baidu file checksum does not match")
		}
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := folder.Rename(temp, name); err != nil {
		return "", err
	}
	return name, nil
}
