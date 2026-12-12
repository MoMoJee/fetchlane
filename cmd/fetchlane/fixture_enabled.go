//go:build integration

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"

	"github.com/MoMoJee/fetchlane/internal/config"
	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/tasks"
)

func enableTestFixture(settings config.Settings, worker *tasks.Service) error {
	if os.Getenv("FETCHLANE_TEST_FIXTURE") != "1" {
		return nil
	}
	host, _, err := net.SplitHostPort(settings.Server.Listen)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("integration fixture requires a loopback listener")
	}
	worker.Engines = append(worker.Engines, tasks.Engine{ID: "fixture", Capability: downloaders.URLCapability(), Kinds: []string{"url"}, Slots: 4, Adapter: fixtureDownloader{scratch: settings.Storage.SSD.Path}})
	worker.SourcePolicy = func(_ context.Context, source downloaders.Source) error {
		if source.Kind == "url" && !strings.HasPrefix(source.URL, "https://fetchlane-fixture.invalid/") {
			return errors.New("integration fixture accepts only its synthetic source host")
		}
		return nil
	}
	return nil
}

type fixtureDownloader struct{ scratch string }

func (f fixtureDownloader) Submit(ctx context.Context, a downloaders.Attempt) (downloaders.Observation, error) {
	root, err := os.OpenRoot(f.scratch)
	if err != nil {
		return downloaders.Observation{}, err
	}
	defer root.Close()
	if err := root.MkdirAll(a.Folder, 0700); err != nil {
		return downloaders.Observation{}, err
	}
	if err := root.WriteFile(a.Folder+"/same.bin", []byte(a.Source.URL), 0600); err != nil {
		return downloaders.Observation{}, err
	}
	return f.Query(ctx, a.ID)
}
func (f fixtureDownloader) Query(_ context.Context, id string) (downloaders.Observation, error) {
	root, err := os.OpenRoot(f.scratch)
	if err != nil {
		return downloaders.Observation{}, err
	}
	defer root.Close()
	stat, err := root.Stat(id + "/same.bin")
	if errors.Is(err, os.ErrNotExist) {
		return downloaders.Observation{}, downloaders.ErrJobMissing
	}
	if err != nil {
		return downloaders.Observation{}, err
	}
	return downloaders.Observation{JobID: id, Phase: "complete", Progress: 100, Bytes: stat.Size(), Total: stat.Size()}, nil
}
func (f fixtureDownloader) Reconcile(ctx context.Context, a downloaders.Attempt) (downloaders.Observation, error) {
	return f.Query(ctx, a.ID)
}
func (f fixtureDownloader) Cancel(context.Context, string) error { return nil }
func (f fixtureDownloader) Outputs(ctx context.Context, a downloaders.Attempt, id string) ([]downloaders.Output, error) {
	out, err := f.Query(ctx, id)
	if err != nil {
		return nil, err
	}
	return []downloaders.Output{{RelativePath: a.Folder + "/same.bin", Size: out.Bytes}}, nil
}
