package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/MoMoJee/fetchlane/internal/config"
	"github.com/MoMoJee/fetchlane/internal/downloaders/xunlei"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
	"github.com/MoMoJee/fetchlane/internal/store"
	"github.com/MoMoJee/fetchlane/internal/tasks"
	"github.com/MoMoJee/fetchlane/web"
)

var version = "dev"
var commit = "unknown"

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("fetchlane", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: fetchlane serve|version|config check|migrate status/apply|user create/disable/reset-password")
	}
	switch args[0] {
	case "version":
		fmt.Printf("FetchLane %s (%s)\n", version, commit)
		return nil
	case "serve":
		flags := flag.NewFlagSet("serve", flag.ContinueOnError)
		listen := flags.String("listen", "", "override HTTP listen address")
		file := flags.String("config", "", "JSON configuration")
		if err := flags.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if flags.NArg() != 0 {
			return fmt.Errorf("unexpected serve arguments")
		}
		settings, err := config.Load(*file)
		if err != nil {
			return err
		}
		if *listen != "" {
			settings.Server.Listen = *listen
		}
		return serve(settings)
	case "config", "migrate", "user":
		return maintenance(args)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func serve(settings config.Settings) error {
	var db *sql.DB
	var register func(*http.ServeMux)
	var ready func() error
	var taskService *tasks.Service
	if settings.Database.Path != "" {
		if err := settings.CheckStorage(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var err error
		db, err = store.Open(ctx, settings.Database.Path)
		if err != nil {
			return err
		}
		defer db.Close()
		if err := store.RequireCurrent(ctx, db); err != nil {
			return err
		}
		service := identity.Service{DB: db, Origin: settings.Server.Origin}
		var oidc *identity.OIDCProvider
		if conf := settings.Identity.OIDC; conf.Issuer != "" {
			oidc, err = identity.DiscoverOIDC(ctx, conf.Issuer, conf.ClientID, os.Getenv(conf.ClientSecretEnv), settings.Server.Origin)
			if err != nil {
				return fmt.Errorf("OIDC discovery: %w", err)
			}
		}
		engines := []tasks.Engine{{ID: "xunlei", Kinds: []string{"url"}, Slots: settings.Downloaders.Xunlei.Slots}, {ID: "baidu", Kinds: []string{"baidu_path", "baidu_file_id", "baidu_share"}, Slots: settings.Downloaders.Baidu.Slots}}
		if x := settings.Downloaders.Xunlei; x.Enabled {
			client, err := xunlei.NewClient(x.PanelBase, os.Getenv(x.UsernameEnv), os.Getenv(x.PasswordEnv), nil)
			if err != nil {
				return err
			}
			engines[0].Adapter = xunlei.Adapter{Client: client, RemoteRoot: x.RemoteRoot}
		}
		if settings.Downloaders.Baidu.Enabled || settings.Downloaders.Aria2.Enabled {
			return fmt.Errorf("requested downloader has not been wired into this build")
		}
		worker := tasks.New(tasks.Service{DB: db, Identity: service, Engines: engines, MaxRunning: settings.Scheduler.MaxRunning, UserMaxRunning: settings.Scheduler.UserMaxRunning, SSD: settings.Storage.SSD.Path, Persistent: settings.Storage.Persistent.Path, SSDBytes: settings.Storage.SSD.Budget, PersistentBytes: settings.Storage.Persistent.Budget, QuotaBytes: settings.Storage.QuotaBytes, FileTTL: settings.Storage.FileTTL, ZIPTTL: settings.Storage.ZIPTTL, MetricInterface: settings.Metrics.Interface})
		taskService = &worker
		register = func(mux *http.ServeMux) { service.Register(mux, oidc); worker.Register(mux) }
		ready = func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := db.PingContext(ctx); err != nil {
				return err
			}
			return settings.CheckStorage()
		}
	}
	api := httpapi.Server{Build: httpapi.Build{Version: version, Commit: commit}, Assets: web.Assets(), Register: register, Ready: ready}
	server := &http.Server{Addr: settings.Server.Listen, Handler: api.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if taskService != nil {
		stopped := make(chan struct{})
		go func() { defer close(stopped); taskService.Run(ctx) }()
		defer func() { stop(); <-stopped }()
	}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

func maintenance(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("missing %s action", args[0])
	}
	flags := flag.NewFlagSet(args[0]+" "+args[1], flag.ContinueOnError)
	file := flags.String("config", "", "JSON configuration")
	var name, role *string
	if args[0] == "user" {
		name = flags.String("name", "", "local username")
		if args[1] == "create" {
			role = flags.String("role", "user", "user or admin")
		}
	}
	if err := flags.Parse(args[2:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	settings, err := config.Load(*file)
	if err != nil {
		return err
	}
	if err := settings.CheckStorage(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if args[0] == "config" {
		if args[1] != "check" {
			return fmt.Errorf("unknown config action")
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"status": "valid", "scheduler": settings.Scheduler, "user_quota_bytes": settings.Storage.QuotaBytes, "oidc_configured": settings.Identity.OIDC.Issuer != ""})
	}
	db, err := store.Open(ctx, settings.Database.Path)
	if err != nil {
		return err
	}
	defer db.Close()
	if args[0] == "migrate" {
		if args[1] != "apply" && args[1] != "status" {
			return fmt.Errorf("unknown migration action")
		}
		result, err := store.Migrate(ctx, db, args[1] == "apply")
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	if err := store.RequireCurrent(ctx, db); err != nil {
		return err
	}
	service := identity.Service{DB: db}
	switch args[1] {
	case "disable":
		return service.ChangeLocal(ctx, *name, "", true)
	case "create", "reset-password":
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 1024), 4096)
		if !scanner.Scan() {
			return fmt.Errorf("supply password on standard input")
		}
		password := strings.TrimSuffix(scanner.Text(), "\r")
		if args[1] == "reset-password" {
			return service.ChangeLocal(ctx, *name, password, false)
		}
		created, err := service.CreateLocal(ctx, *name, password, *role)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(created)
	default:
		return fmt.Errorf("unknown user action")
	}
}
