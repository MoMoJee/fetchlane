package config

import (
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	defaults "github.com/MoMoJee/fetchlane/config"
)

type Settings struct {
	Server struct {
		Listen         string   `json:"listen"`
		Origin         string   `json:"origin"`
		TrustedProxies []string `json:"trusted_proxies"`
	} `json:"server"`
	Database struct {
		Path string `json:"path"`
	} `json:"database"`
	Identity struct {
		OIDC OIDC `json:"oidc"`
	} `json:"identity"`
	Scheduler struct {
		MaxRunning     int `json:"max_running_tasks"`
		UserMaxRunning int `json:"default_user_max_running_tasks"`
	} `json:"scheduler"`
	Storage struct {
		SSD        Volume `json:"ssd"`
		Persistent Volume `json:"persistent"`
		QuotaBytes int64  `json:"default_user_quota_bytes"`
		FileTTL    int64  `json:"file_retention_seconds"`
		ZIPTTL     int64  `json:"zip_retention_seconds"`
	} `json:"storage"`
	Downloaders struct {
		Xunlei Xunlei `json:"xunlei"`
		Baidu  Baidu  `json:"baidu"`
		Aria2  Aria2  `json:"aria2"`
	} `json:"downloaders"`
	Sources struct {
		AllowedHosts []string `json:"allowed_hosts"`
	} `json:"sources"`
	Metrics struct {
		Interface       string            `json:"interface"`
		Cgroups         map[string]string `json:"downloader_cgroups"`
		IntervalSeconds int               `json:"interval_seconds"`
	} `json:"metrics"`
	Recovery struct {
		CheckpointSeconds int `json:"max_checkpoint_interval_seconds"`
	} `json:"recovery"`
}

type Xunlei struct {
	LocalRoot   string `json:"local_root"`
	Enabled     bool   `json:"enabled"`
	PanelBase   string `json:"panel_base"`
	UsernameEnv string `json:"username_env"`
	PasswordEnv string `json:"password_env"`
	RemoteRoot  string `json:"remote_root"`
	Slots       int    `json:"slots"`
}

type Baidu struct {
	ShareBroker         string `json:"share_broker"`
	ShareBrokerTokenEnv string `json:"share_broker_token_env"`
	Enabled             bool   `json:"enabled"`
	AccessTokenEnv      string `json:"access_token_env"`
	AppRoot             string `json:"app_root"`
	UserAgent           string `json:"user_agent"`
	Slots               int    `json:"slots"`
}

type Aria2 struct {
	LocalRoot  string `json:"local_root"`
	Enabled    bool   `json:"enabled"`
	Endpoint   string `json:"endpoint"`
	SecretEnv  string `json:"secret_env"`
	RemoteRoot string `json:"remote_root"`
	Slots      int    `json:"slots"`
}

type OIDC struct {
	Issuer          string `json:"issuer"`
	ClientID        string `json:"client_id"`
	ClientSecretEnv string `json:"client_secret_env"`
}

type Volume struct {
	Path       string `json:"path"`
	MountPoint string `json:"mount_point"`
	Budget     int64  `json:"budget_bytes"`
	StopAt     int64  `json:"stop_at_bytes"`
	ResumeAt   int64  `json:"resume_at_bytes"`
}

func Load(file string) (Settings, error) {
	var s Settings
	s.Server.Listen = "127.0.0.1:8080"
	s.Metrics.IntervalSeconds = 5
	if err := decode(strings.NewReader(defaults.Defaults), &s); err != nil {
		return s, err
	}
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return s, err
		}
		defer f.Close()
		if err := decode(io.LimitReader(f, 1<<20), &s); err != nil {
			return s, fmt.Errorf("configuration: %w", err)
		}
	}
	for env, setting := range map[string]*string{
		"FETCHLANE_LISTEN": &s.Server.Listen, "FETCHLANE_ORIGIN": &s.Server.Origin,
		"FETCHLANE_DB_PATH": &s.Database.Path, "FETCHLANE_SSD_PATH": &s.Storage.SSD.Path,
		"FETCHLANE_PERSISTENT_PATH": &s.Storage.Persistent.Path,
	} {
		if value, ok := os.LookupEnv(env); ok {
			*setting = value
		}
	}
	for env, setting := range map[string]*int64{
		"FETCHLANE_SSD_BUDGET_BYTES": &s.Storage.SSD.Budget, "FETCHLANE_PERSISTENT_BUDGET_BYTES": &s.Storage.Persistent.Budget,
	} {
		if value, ok := os.LookupEnv(env); ok {
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return s, fmt.Errorf("invalid %s", env)
			}
			*setting = parsed
		}
	}
	return s, s.validate()
}

func decode(r io.Reader, s *Settings) error {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(s); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("expected one JSON object")
	}
	return nil
}

func (s Settings) validate() error {
	if s.Server.Listen == "" || s.Scheduler.MaxRunning < 1 || s.Scheduler.UserMaxRunning < 1 || s.Scheduler.UserMaxRunning > s.Scheduler.MaxRunning {
		return fmt.Errorf("invalid listen address or scheduler limits")
	}
	for _, cidr := range s.Server.TrustedProxies {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil || prefix.Bits() == 0 {
			return fmt.Errorf("trusted proxy entries require specific IP prefixes")
		}
	}
	if s.Server.Origin != "" {
		u, err := url.Parse(s.Server.Origin)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("server origin must contain only the HTTP(S) scheme and authority")
		}
	}
	if s.Storage.QuotaBytes <= 0 || s.Storage.FileTTL < 1 || s.Storage.ZIPTTL < 1 || s.Recovery.CheckpointSeconds < 1 || s.Recovery.CheckpointSeconds > 300 {
		return fmt.Errorf("invalid storage policy or checkpoint interval")
	}
	for _, v := range []Volume{s.Storage.SSD, s.Storage.Persistent} {
		if v.Budget < 0 || v.ResumeAt < 0 || v.StopAt < 0 || (v.StopAt != 0 && (v.ResumeAt >= v.StopAt || v.StopAt >= v.Budget)) || (v.StopAt == 0 && v.ResumeAt != 0) {
			return fmt.Errorf("invalid volume budget or watermarks")
		}
	}
	if s.Metrics.IntervalSeconds < 1 || s.Metrics.IntervalSeconds > 300 {
		return fmt.Errorf("invalid metrics sampling interval")
	}
	x := s.Downloaders.Xunlei
	if x.Enabled && (x.PanelBase == "" || x.RemoteRoot == "" || x.Slots < 1 || os.Getenv(x.UsernameEnv) == "" || os.Getenv(x.PasswordEnv) == "") {
		return fmt.Errorf("enabled Xunlei requires panel, remote root, slots and both credential references")
	}
	b := s.Downloaders.Baidu
	if b.Enabled && (b.AppRoot == "" || b.UserAgent == "" || b.Slots < 1 || os.Getenv(b.AccessTokenEnv) == "") {
		return fmt.Errorf("enabled Baidu requires app root, User-Agent, slots and OAuth credential reference")
	}
	a := s.Downloaders.Aria2
	if a.Enabled && (a.Endpoint == "" || a.RemoteRoot == "" || a.Slots < 1 || os.Getenv(a.SecretEnv) == "") {
		return fmt.Errorf("enabled aria2 requires RPC endpoint, remote root, slots and credential reference")
	}
	oidc := s.Identity.OIDC
	if s.Downloaders.Xunlei.Enabled || s.Downloaders.Aria2.Enabled {
		if len(s.Sources.AllowedHosts) == 0 {
			return fmt.Errorf("URL downloaders require an explicit sources.allowed_hosts list")
		}
	}
	for _, host := range s.Sources.AllowedHosts {
		if host == "" || host != strings.TrimSpace(host) || strings.ContainsAny(host, "/:?*\\ ") {
			return fmt.Errorf("source allowlist entries must be exact host names")
		}
	}
	if oidc.Issuer != "" || oidc.ClientID != "" || oidc.ClientSecretEnv != "" {
		u, err := url.Parse(oidc.Issuer)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || oidc.ClientID == "" || s.Server.Origin == "" || !strings.HasPrefix(s.Server.Origin, "https://") {
			return fmt.Errorf("OIDC requires HTTPS issuer and origin and a client ID")
		}
		if oidc.ClientSecretEnv != "" && os.Getenv(oidc.ClientSecretEnv) == "" {
			return fmt.Errorf("OIDC client secret is not available")
		}
	}
	return nil
}

func (s Settings) CheckStorage() error {
	if s.Database.Path == "" {
		return fmt.Errorf("database.path is required")
	}
	if err := writable(filepath.Dir(s.Database.Path)); err != nil {
		return fmt.Errorf("database directory: %w", err)
	}
	for name, v := range map[string]Volume{"ssd": s.Storage.SSD, "persistent": s.Storage.Persistent} {
		if v.Path == "" || v.Budget <= 0 {
			return fmt.Errorf("storage.%s requires a path and positive budget", name)
		}
		if v.MountPoint != "" {
			root, err := filepath.Abs(v.MountPoint)
			if err != nil {
				return err
			}
			folder, err := filepath.EvalSymlinks(v.Path)
			if err != nil {
				return err
			}
			folder, err = filepath.Abs(folder)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, folder)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("storage.%s escapes configured mount", name)
			}
			if err := mounted(root); err != nil {
				return fmt.Errorf("storage.%s: %w", name, err)
			}
		}
		if err := writable(v.Path); err != nil {
			return fmt.Errorf("storage.%s: %w", name, err)
		}
	}
	for name, item := range map[string]struct {
		enabled bool
		root    string
	}{"xunlei": {s.Downloaders.Xunlei.Enabled, s.Downloaders.Xunlei.LocalRoot}, "aria2": {s.Downloaders.Aria2.Enabled, s.Downloaders.Aria2.LocalRoot}} {
		if !item.enabled || item.root == "" {
			continue
		}
		root, err := filepath.EvalSymlinks(item.root)
		if err != nil {
			return fmt.Errorf("%s local root: %w", name, err)
		}
		if filepath.Base(root) == "." || filepath.Dir(root) == root {
			return fmt.Errorf("%s root must be a dedicated staging directory", name)
		}
		if err := writable(root); err != nil {
			return fmt.Errorf("%s local root: %w", name, err)
		}
	}
	return nil
}

func writable(folder string) error {
	f, err := os.CreateTemp(folder, ".fetchlane-check-")
	if err != nil {
		return err
	}
	closeErr := f.Close()
	removeErr := os.Remove(f.Name())
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}
