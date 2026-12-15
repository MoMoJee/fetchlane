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
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MoMoJee/fetchlane/internal/config"
	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/aria2"
	"github.com/MoMoJee/fetchlane/internal/downloaders/baidu"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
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
		return fmt.Errorf("usage: fetchlane serve|version|config check|migrate status/apply|user create/disable/reset-password|backup create/verify/restore")
	}
	switch args[0] {
	case "version":
		fmt.Printf("FetchLane %s (%s)\n", version, commit)
		return nil
	case "serve":
		if raw := os.Getenv("FETCHLANE_BAIDU_BYTES_PER_SECOND"); raw != "" {
			rate, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || rate < 0 {
				return errors.New("invalid FETCHLANE_BAIDU_BYTES_PER_SECOND")
			}
			baidu.ConfigureBandwidth(rate)
		}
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
	case "backup":
		return backup(args[1:])
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func serve(settings config.Settings) error {
	var db *sql.DB
	var register func(*http.ServeMux)
	var ready func() error
	var taskService *tasks.Service
	var surgeClient *surge.Client
	var viewTurbo *surge.ViewTurbo
	if settings.Database.Path != "" {
		lock, err := store.LockDatabase(settings.Database.Path)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := settings.CheckStorage(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		db, err = store.Open(ctx, settings.Database.Path)
		if err != nil {
			return err
		}
		defer db.Close()
		if err := store.RequireCurrent(ctx, db); err != nil {
			return err
		}
		proxies := make([]netip.Prefix, 0, len(settings.Server.TrustedProxies))
		for _, text := range settings.Server.TrustedProxies {
			prefix, err := netip.ParsePrefix(text)
			if err != nil {
				return err
			}
			proxies = append(proxies, prefix)
		}
		service := identity.Service{DB: db, Origin: settings.Server.Origin, TrustedProxies: proxies}
		var oidc *identity.OIDCProvider
		if conf := settings.Identity.OIDC; conf.Issuer != "" {
			oidc, err = identity.DiscoverOIDC(ctx, conf.Issuer, conf.ClientID, os.Getenv(conf.ClientSecretEnv), settings.Server.Origin)
			if err != nil {
				return fmt.Errorf("OIDC discovery: %w", err)
			}
		}
		accountHealth := tasks.NewDownloaderHealth(os.Getenv(settings.Server.DownloaderHealthTokenEnv))
		engines := []tasks.Engine{{ID: "xunlei", Kinds: []string{"url"}, Slots: settings.Downloaders.Xunlei.Slots}, {ID: "baidu", Kinds: []string{"baidu_path", "baidu_file_id", "baidu_share"}, Slots: settings.Downloaders.Baidu.Slots}}
		if x := settings.Downloaders.Xunlei; x.Enabled {
			client, err := xunlei.NewClient(x.PanelBase, os.Getenv(x.UsernameEnv), os.Getenv(x.PasswordEnv), nil)
			if err != nil {
				return err
			}
			localRoot := x.LocalRoot
			if localRoot == "" {
				localRoot = settings.Storage.SSD.Path
			}
			adapter := xunlei.Adapter{Client: client, RemoteRoot: x.RemoteRoot, LocalRoot: localRoot}
			engines[0].Adapter = adapter
			accountHealth.Xunlei = downloaders.NewSessionMonitor(downloaders.CheckAccount(adapter))
			engines[0].Ready = accountHealth.Xunlei.AllowsDispatch
			engines[0].LocalRoot, engines[0].RemoteRoot = localRoot, x.RemoteRoot
			engines[0].Capability = downloaders.URLCapability()
			engines[0].Capability.Protocols = append(engines[0].Capability.Protocols, "ftp", "thunder", "ed2k", "magnet", "torrent_file", "torrent_url")
			engines[0].Kinds = append(engines[0].Kinds, "torrent_file", "torrent_url")
			if x.RAID.LocalRoot != "" {
				engines[0].RAIDLocalRoot, engines[0].RAIDRemoteRoot = x.RAID.LocalRoot, x.RAID.RemoteRoot
				engines[0].RAIDAdapter = xunlei.Adapter{Client: client, RemoteRoot: x.RAID.RemoteRoot, LocalRoot: x.RAID.LocalRoot}
			}
		}
		b := settings.Downloaders.Baidu
		if b.CLIPath != "" {
			engines[1].Account = baidu.CLI{Path: b.CLIPath, Config: b.CLIConfig}
			if b.Enabled {
				accountHealth.BaiduCLI = downloaders.NewSessionMonitor(downloaders.CheckAccount(engines[1].Account))
			}
		}
		if b.Enabled && b.ParallelDownload {
			client, err := baidu.NewOAuthClient(os.Getenv(b.AccessTokenEnv), b.OAuthTokenFile, b.AppRoot, b.UserAgent, nil)
			if err != nil {
				return err
			}
			accountHealth.BaiduOpen = downloaders.NewSessionMonitor(client.SessionHealth)
			adapter := baidu.NewParallelAdapter(client, b.CLIPath, b.CLIConfig, settings.Storage.SSD.Path, b.CLICleanup, b.CLIDownloadFallback)
			if b.DynamicScheduler {
				adapter.EnableDynamicScheduler()
			}
			engines[1].Adapter = adapter
			client.ProtectSelfShareRoot(b.SelfShareRoot)
			engines[1].Kinds = []string{"baidu_path", "baidu_file_id"}
			if b.CLIPath != "" {
				engines[1].Kinds = append(engines[1].Kinds, "baidu_share")
			}
		} else if b.Enabled && b.CLIPath != "" {
			engines[1].Adapter = baidu.NewCLIAdapter(b.CLIPath, b.CLIConfig, settings.Storage.SSD.Path, b.CLICleanup)
			engines[1].Kinds = []string{"baidu_share"}
		} else if b.Enabled {
			var broker baidu.ShareProvider
			if b.ShareBroker != "" {
				provider, err := baidu.NewShareBroker(b.ShareBroker, os.Getenv(b.ShareBrokerTokenEnv))
				if err != nil {
					return err
				}
				broker = provider
			}
			client, err := baidu.NewOAuthClient(os.Getenv(b.AccessTokenEnv), b.OAuthTokenFile, b.AppRoot, b.UserAgent, broker)
			if err != nil {
				return err
			}
			accountHealth.BaiduOpen = downloaders.NewSessionMonitor(client.SessionHealth)
			engines[1].Adapter = baidu.NewAdapter(client, settings.Storage.SSD.Path)
			engines[1].Kinds = []string{"baidu_path", "baidu_file_id"}
			if broker != nil {
				engines[1].Kinds = append(engines[1].Kinds, "baidu_share")
			}
		}
		engines[1].SourceReady = func(source downloaders.Source) bool {
			return accountHealth.BaiduOpen.AllowsDispatch() && (source.Kind != "baidu_share" || accountHealth.BaiduCLI.AllowsDispatch())
		}
		if a := settings.Downloaders.Aria2; a.Enabled {
			adapter, err := aria2.New(a.Endpoint, os.Getenv(a.SecretEnv), a.RemoteRoot)
			if err != nil {
				return err
			}
			engine := tasks.Engine{ID: "aria2", Capability: aria2.Capability(), LocalRoot: a.LocalRoot, RemoteRoot: a.RemoteRoot, Kinds: []string{"url", "torrent_file", "torrent_url"}, Slots: a.Slots, Adapter: adapter}
			if a.RAID.LocalRoot != "" {
				engine.RAIDLocalRoot, engine.RAIDRemoteRoot = a.RAID.LocalRoot, a.RAID.RemoteRoot
				engine.RAIDAdapter, err = aria2.New(a.Endpoint, os.Getenv(a.SecretEnv), a.RAID.RemoteRoot)
				if err != nil {
					return err
				}
			}
			engines = append(engines, engine)
		}
		var routing *tasks.SurgeRouting
		if sg := settings.Downloaders.Surge; sg.Enabled {
			surgeClient, err = surge.NewClient(sg.Endpoint, os.Getenv(sg.TokenEnv), sg.ReadinessURL)
			if err != nil {
				return err
			}
			if sg.ViewTurboEndpoint != "" {
				viewTurbo, err = surge.NewViewTurbo(sg.ViewTurboEndpoint, os.Getenv(sg.ViewTurboTokenEnv), os.Getenv(sg.ViewTurboWriteTokenEnv))
				if err != nil {
					return err
				}
			}
			accountHealth.Surge = tasks.NewSurgeControl(db, viewTurbo, surgeClient.Ready)
			routing, err = tasks.LoadSurgeRouting(sg)
			if err != nil {
				return err
			}
			engine := tasks.Engine{ID: "surge", Capability: surge.Capability(), LocalRoot: sg.LocalRoot, RemoteRoot: sg.RemoteRoot,
				Kinds: []string{"url"}, Slots: sg.Slots, Adapter: surge.Adapter{Client: surgeClient, LocalRoot: sg.LocalRoot, RemoteRoot: sg.RemoteRoot, Workers: sg.Workers},
				Ready: accountHealth.Surge.Ready, AcceptSource: surge.AcceptsSource}
			if sg.RAID.LocalRoot != "" {
				engine.RAIDLocalRoot, engine.RAIDRemoteRoot = sg.RAID.LocalRoot, sg.RAID.RemoteRoot
				engine.RAIDAdapter = surge.Adapter{Client: surgeClient, LocalRoot: sg.RAID.LocalRoot, RemoteRoot: sg.RAID.RemoteRoot, Workers: sg.Workers}
			}
			engines = append(engines, engine)
		}
		var sourceSize func(context.Context, downloaders.Source) int64
		var storageMountCheck func(bool) error
		if settings.Storage.RAID.Path != "" {
			sourceSize = tasks.HTTPSourceSize()
			storageMountCheck = settings.CheckStorageMounts
		}
		worker := tasks.New(tasks.Service{DB: db, Identity: service, Engines: engines, DownloaderHealth: accountHealth, SurgeRouting: routing, SmartHTTP: true, CleanupMode: os.Getenv("FETCHLANE_CLEANUP_MODE"), MaxRunning: settings.Scheduler.MaxRunning, UserMaxRunning: settings.Scheduler.UserMaxRunning, SSD: settings.Storage.SSD.Path, RAID: settings.Storage.RAID.Path, RAIDBytes: settings.Storage.RAID.Budget, SourceSize: sourceSize, StorageMountCheck: storageMountCheck, Persistent: settings.Storage.Persistent.Path, BaiduSequentialStorage: settings.Downloaders.Baidu.SequentialStorage, BaiduWriteProfile: settings.Downloaders.Baidu.WriteProfile, SSDBytes: settings.Storage.SSD.Budget, PersistentBytes: settings.Storage.Persistent.Budget, QuotaBytes: settings.Storage.QuotaBytes, FileTTL: settings.Storage.FileTTL, ZIPTTL: settings.Storage.ZIPTTL, MetricInterface: settings.Metrics.Interface, MetricDisks: settings.Metrics.Disks, MetricRAIDLowBytes: settings.Metrics.RAIDLowBytes, MetricInterval: time.Duration(settings.Metrics.IntervalSeconds) * time.Second, MetricCgroups: settings.Metrics.Cgroups, StorageCheck: settings.CheckStorage, StopAt: settings.Storage.SSD.StopAt, ResumeAt: settings.Storage.SSD.ResumeAt})
		if err := enableTestFixture(settings, &worker); err != nil {
			return err
		}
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
	if viewTurbo != nil {
		go viewTurbo.Run(ctx)
	}
	if surgeClient != nil {
		go surgeClient.RunHealth(ctx)
	}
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
		profile := settings.Downloaders.Baidu.WriteProfile
		if profile == "" {
			profile = "balanced"
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"status": "valid", "baidu_write_profile": profile, "scheduler": settings.Scheduler, "user_quota_bytes": settings.Storage.QuotaBytes, "oidc_configured": settings.Identity.OIDC.Issuer != ""})
	}
	if args[0] == "migrate" && args[1] == "apply" {
		lock, err := store.LockDatabase(settings.Database.Path)
		if err != nil {
			return err
		}
		defer lock.Close()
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

func backup(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("backup action required")
	}
	flags := flag.NewFlagSet("backup "+args[0], flag.ContinueOnError)
	file := flags.String("config", "", "configuration for offline backup creation")
	bundle := flags.String("bundle", "", "backup directory")
	target := flags.String("target", "", "new restore directory")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || *bundle == "" {
		return fmt.Errorf("provide --bundle")
	}
	switch args[0] {
	case "create":
		s, err := config.Load(*file)
		if err != nil {
			return err
		}
		if err := s.CheckStorage(); err != nil {
			return err
		}
		lock, err := store.LockDatabase(s.Database.Path)
		if err != nil {
			return err
		}
		defer lock.Close()
		ctx := context.Background()
		db, err := store.Open(ctx, s.Database.Path)
		if err != nil {
			return err
		}
		defer db.Close()
		if err := store.RequireCurrent(ctx, db); err != nil {
			return err
		}
		return store.BackupCreate(ctx, db, s.Storage.Persistent.Path, *bundle, tasks.OpenBackupContent)
	case "verify":
		return store.BackupVerify(*bundle)
	case "restore":
		if *target == "" {
			return fmt.Errorf("restore requires --target")
		}
		return store.BackupRestore(*bundle, *target)
	default:
		return fmt.Errorf("unknown backup action")
	}
}
