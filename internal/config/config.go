package config

import (
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	defaults "github.com/MoMoJee/fetchlane/config"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

type Settings struct {
	Server struct {
		DownloaderHealthTokenEnv string   `json:"downloader_health_token_env"`
		Listen                   string   `json:"listen"`
		Origin                   string   `json:"origin"`
		TrustedProxies           []string `json:"trusted_proxies"`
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
		RAID       Volume `json:"raid_staging"`
		Persistent Volume `json:"persistent"`
		QuotaBytes int64  `json:"default_user_quota_bytes"`
		FileTTL    int64  `json:"file_retention_seconds"`
		ZIPTTL     int64  `json:"zip_retention_seconds"`
	} `json:"storage"`
	Downloaders struct {
		Xunlei Xunlei `json:"xunlei"`
		Baidu  Baidu  `json:"baidu"`
		Aria2  Aria2  `json:"aria2"`
		Surge  Surge  `json:"surge"`
	} `json:"downloaders"`
	Sources struct {
		AllowedHosts []string `json:"allowed_hosts"`
	} `json:"sources"`
	Metrics struct {
		Interface       string                `json:"interface"`
		Cgroups         map[string]string     `json:"downloader_cgroups"`
		Disks           map[string]MetricDisk `json:"disks"`
		RAIDLowBytes    int64                 `json:"raid_low_available_bytes"`
		IntervalSeconds int                   `json:"interval_seconds"`
	} `json:"metrics"`
	Recovery struct {
		CheckpointSeconds int `json:"max_checkpoint_interval_seconds"`
	} `json:"recovery"`
}

type MetricDisk struct {
	MountPoint string `json:"mount_point"`
	Device     string `json:"device"`
}

type StagingMapping struct {
	LocalRoot  string `json:"local_root"`
	RemoteRoot string `json:"remote_root"`
}

type Surge struct {
	Enabled                bool           `json:"enabled"`
	Endpoint               string         `json:"endpoint"`
	TokenEnv               string         `json:"token_env"`
	ReadinessURL           string         `json:"readiness_url"`
	ViewTurboEndpoint      string         `json:"viewturbo_endpoint"`
	ViewTurboTokenEnv      string         `json:"viewturbo_token_env"`
	ViewTurboWriteTokenEnv string         `json:"viewturbo_operation_token_env"`
	PublicEgressEnforced   bool           `json:"public_egress_enforced"`
	LocalRoot              string         `json:"local_root"`
	RemoteRoot             string         `json:"remote_root"`
	RAID                   StagingMapping `json:"raid_staging"`
	Slots                  int            `json:"slots"`
	Workers                int            `json:"workers"`
	ReplayHosts            []string       `json:"replay_hosts"`
	ProxyRules             string         `json:"proxy_rules_file"`
	DirectRules            string         `json:"direct_rules_file"`
	GFWRules               string         `json:"gfw_rules_file"`
	ProxyNetworks          []string       `json:"proxy_networks"`
	DirectNetworks         []string       `json:"direct_networks"`
}

type Xunlei struct {
	RAID        StagingMapping `json:"raid_staging"`
	LocalRoot   string         `json:"local_root"`
	Enabled     bool           `json:"enabled"`
	PanelBase   string         `json:"panel_base"`
	UsernameEnv string         `json:"username_env"`
	PasswordEnv string         `json:"password_env"`
	RemoteRoot  string         `json:"remote_root"`
	Slots       int            `json:"slots"`
}

type Baidu struct {
	WriteProfile        string `json:"write_profile"`
	SequentialStorage   bool   `json:"sequential_storage"`
	DynamicScheduler    bool   `json:"dynamic_scheduler"`
	ParallelDownload    bool   `json:"parallel_download"`
	SelfShareRoot       string `json:"self_share_root"`
	OAuthTokenFile      string `json:"oauth_token_file"`
	CLIDownloadFallback bool   `json:"cli_download_fallback"`
	CLIPath             string `json:"cli_path"`
	CLIConfig           string `json:"cli_config"`
	CLICleanup          bool   `json:"cli_cleanup"`
	ShareBroker         string `json:"share_broker"`
	ShareBrokerTokenEnv string `json:"share_broker_token_env"`
	Enabled             bool   `json:"enabled"`
	AccessTokenEnv      string `json:"access_token_env"`
	AppRoot             string `json:"app_root"`
	UserAgent           string `json:"user_agent"`
	Slots               int    `json:"slots"`
}

type Aria2 struct {
	RAID       StagingMapping `json:"raid_staging"`
	LocalRoot  string         `json:"local_root"`
	Enabled    bool           `json:"enabled"`
	Endpoint   string         `json:"endpoint"`
	SecretEnv  string         `json:"secret_env"`
	RemoteRoot string         `json:"remote_root"`
	Slots      int            `json:"slots"`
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
	s.Metrics.RAIDLowBytes = 200 << 30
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
		"FETCHLANE_BAIDU_WRITE_PROFILE": &s.Downloaders.Baidu.WriteProfile,
		"FETCHLANE_PERSISTENT_PATH":     &s.Storage.Persistent.Path,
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
	if env := s.Server.DownloaderHealthTokenEnv; env != "" {
		token := os.Getenv(env)
		if len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
			return fmt.Errorf("downloader health credential must have at least 32 bytes and no whitespace")
		}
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
	if s.Metrics.RAIDLowBytes < 0 {
		return fmt.Errorf("metrics RAID free-space threshold must be non-negative")
	}
	for name, disk := range s.Metrics.Disks {
		if (name != "root" && name != "raid" && name != "ssd") || !filepath.IsAbs(disk.MountPoint) || strings.ContainsAny(disk.Device, "/\\ \t\r\n") {
			return fmt.Errorf("invalid metrics disk mapping")
		}
	}
	x := s.Downloaders.Xunlei
	if x.Enabled && (x.PanelBase == "" || x.RemoteRoot == "" || x.Slots < 1 || os.Getenv(x.UsernameEnv) == "" || os.Getenv(x.PasswordEnv) == "") {
		return fmt.Errorf("enabled Xunlei requires panel, remote root, slots and both credential references")
	}
	b := s.Downloaders.Baidu
	switch b.WriteProfile {
	case "", "balanced", "memory", "throughput":
	default:
		return fmt.Errorf("invalid Baidu write_profile (FETCHLANE_BAIDU_WRITE_PROFILE): expected balanced, memory or throughput")
	}
	if b.SequentialStorage && !b.ParallelDownload {
		return fmt.Errorf("Baidu sequential storage requires parallel download")
	}
	if b.DynamicScheduler && (!b.ParallelDownload || b.Slots < 1 || b.Slots > 3) {
		return fmt.Errorf("Baidu dynamic scheduler requires parallel download and one to three slots")
	}
	if b.CLIPath != "" || b.CLIConfig != "" {
		if !filepath.IsAbs(b.CLIPath) || !filepath.IsAbs(b.CLIConfig) || !validBaiduCLIRoot(b.AppRoot, b.ParallelDownload) || b.ShareBroker != "" {
			return fmt.Errorf("Baidu CLI requires absolute executable and config paths, the FetchLane inbox, and no share broker")
		}
	}
	if b.Enabled && b.Slots < 1 {
		return fmt.Errorf("enabled Baidu requires at least one slot")
	}
	if b.OAuthTokenFile != "" && (!filepath.IsAbs(b.OAuthTokenFile) || b.AccessTokenEnv != "") {
		return fmt.Errorf("Baidu OAuth file must be absolute and exclusive with access_token_env")
	}
	if b.CLIDownloadFallback && (!b.ParallelDownload || b.CLIPath == "") {
		return fmt.Errorf("Baidu CLI fallback requires parallel download and CLI configuration")
	}
	if b.SelfShareRoot != "" && (!b.ParallelDownload || b.CLIPath == "" || !validBaiduSelfShareRoot(b.AppRoot, b.SelfShareRoot)) {
		return fmt.Errorf("Baidu self-share root requires parallel download and CLI, and must be the existing FetchLane directory within app_root directly above the transfer inbox")
	}
	if b.ParallelDownload && b.ShareBroker != "" {
		return fmt.Errorf("Baidu parallel share requires bdpan CLI")
	}
	if b.Enabled && (b.CLIPath == "" || b.ParallelDownload) && (b.AppRoot == "" || b.UserAgent == "" || (b.OAuthTokenFile == "" && os.Getenv(b.AccessTokenEnv) == "")) {
		return fmt.Errorf("enabled Baidu official API requires app root, User-Agent and OAuth credential reference")
	}

	a := s.Downloaders.Aria2
	if a.Enabled && (a.Endpoint == "" || a.RemoteRoot == "" || a.Slots < 1 || os.Getenv(a.SecretEnv) == "") {
		return fmt.Errorf("enabled aria2 requires RPC endpoint, remote root, slots and credential reference")
	}
	sg := s.Downloaders.Surge
	if sg.Enabled && (!sg.PublicEgressEnforced || !surge.ManagementURL(sg.Endpoint) || !surge.ManagementURL(sg.ReadinessURL) ||
		os.Getenv(sg.TokenEnv) == "" || !filepath.IsAbs(sg.LocalRoot) || !path.IsAbs(sg.RemoteRoot) ||
		path.Clean(sg.RemoteRoot) == "/" || sg.Slots < 1 || sg.Workers < 1 || sg.Workers > 64) {
		return fmt.Errorf("enabled Surge requires enforced public egress, control and readiness endpoints, a token reference, staging roots, slots and 1–64 workers")
	}
	if sg.ViewTurboEndpoint != "" || sg.ViewTurboTokenEnv != "" || sg.ViewTurboWriteTokenEnv != "" {
		if !sg.Enabled || !surge.ManagementURL(sg.ViewTurboEndpoint) || os.Getenv(sg.ViewTurboTokenEnv) == "" || (sg.ViewTurboWriteTokenEnv != "" && os.Getenv(sg.ViewTurboWriteTokenEnv) == "") {
			return fmt.Errorf("ViewTurbo health requires enabled Surge, a management endpoint and configured credential references")
		}
		if sg.ViewTurboWriteTokenEnv != "" && os.Getenv(sg.ViewTurboWriteTokenEnv) == os.Getenv(sg.ViewTurboTokenEnv) {
			return fmt.Errorf("ViewTurbo operations require a credential separate from status reads")
		}
	}
	health := os.Getenv(s.Server.DownloaderHealthTokenEnv)
	if health != "" && (health == os.Getenv(sg.ViewTurboTokenEnv) || health == os.Getenv(sg.ViewTurboWriteTokenEnv) || health == os.Getenv(sg.TokenEnv)) {
		return fmt.Errorf("downloader health requires a separate credential")
	}
	raid := s.Storage.RAID
	if raid != (Volume{}) && (raid.Path == "" || raid.Budget <= 0 || raid.StopAt != 0 || raid.ResumeAt != 0) {
		return fmt.Errorf("storage.raid_staging requires a path and positive budget")
	}
	for _, m := range []struct {
		name      string
		raid      StagingMapping
		ssdRemote string
	}{{"xunlei", x.RAID, x.RemoteRoot}, {"aria2", a.RAID, a.RemoteRoot}, {"surge", sg.RAID, sg.RemoteRoot}} {
		if m.raid == (StagingMapping{}) {
			continue
		}
		if raid == (Volume{}) || !filepath.IsAbs(m.raid.LocalRoot) || !path.IsAbs(m.raid.RemoteRoot) || path.Clean(m.raid.RemoteRoot) == "/" || pathOverlap(m.raid.RemoteRoot, m.ssdRemote) {
			return fmt.Errorf("%s RAID mapping requires distinct absolute roots and storage.raid_staging", m.name)
		}
	}
	oidc := s.Identity.OIDC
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
	volumes := map[string]Volume{"ssd": s.Storage.SSD, "persistent": s.Storage.Persistent}
	if s.Storage.RAID.Path != "" {
		volumes["raid_staging"] = s.Storage.RAID
	}
	for name, v := range volumes {
		if v.Path == "" || v.Budget <= 0 {
			return fmt.Errorf("storage.%s requires a path and positive budget", name)
		}
		if err := checkVolumeMount(v); err != nil {
			return fmt.Errorf("storage.%s: %w", name, err)
		}
		if err := writable(v.Path); err != nil {
			return fmt.Errorf("storage.%s: %w", name, err)
		}
	}
	if s.Downloaders.Surge.Enabled {
		ssd, err := canonicalFolder(s.Storage.SSD.Path)
		if err != nil {
			return err
		}
		root, err := canonicalFolder(s.Downloaders.Surge.LocalRoot)
		if err != nil {
			return err
		}
		if rel, within := localRel(ssd, root); !within || rel == "." {
			return fmt.Errorf("Surge SSD mapping must be a dedicated child of storage.ssd")
		}
		for _, other := range []string{s.Downloaders.Aria2.LocalRoot, s.Downloaders.Xunlei.LocalRoot} {
			if other == "" {
				continue
			}
			resolved, err := canonicalFolder(other)
			if err == nil && resolved != ssd {
				_, within := localRel(resolved, root)
				_, contains := localRel(root, resolved)
				if within || contains {
					return fmt.Errorf("Surge requires a separate SSD staging directory")
				}
			}
		}
	}
	if s.Storage.RAID.Path != "" {
		if err := s.checkRAIDMappings(); err != nil {
			return err
		}
	}
	for name, item := range map[string]struct {
		enabled bool
		root    string
	}{"xunlei": {s.Downloaders.Xunlei.Enabled, s.Downloaders.Xunlei.LocalRoot}, "aria2": {s.Downloaders.Aria2.Enabled, s.Downloaders.Aria2.LocalRoot}, "surge": {s.Downloaders.Surge.Enabled, s.Downloaders.Surge.LocalRoot}} {
		if item.enabled && item.root != "" {
			if _, err := canonicalFolder(item.root); err != nil {
				return fmt.Errorf("%s local root: %w", name, err)
			}
			if err := writable(item.root); err != nil {
				return fmt.Errorf("%s local root: %w", name, err)
			}
		}
	}
	return nil
}

// CheckStorageMounts guards operations on a running instance without creating
// probe files. A full volume must still allow cancellation and reclamation.
func (s Settings) CheckStorageMounts(raid bool) error {
	stage := s.Storage.SSD
	if raid {
		stage = s.Storage.RAID
	}
	if err := checkVolumeMount(stage); err != nil {
		return fmt.Errorf("staging mount: %w", err)
	}
	if err := checkVolumeMount(s.Storage.Persistent); err != nil {
		return fmt.Errorf("persistent mount: %w", err)
	}
	return nil
}

func checkVolumeMount(v Volume) error {
	if v.Path == "" {
		return fmt.Errorf("volume path is required")
	}
	if v.MountPoint == "" {
		entry, err := os.Stat(v.Path)
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			return fmt.Errorf("volume path must be a directory")
		}
		return nil
	}
	folder, err := canonicalFolder(v.Path)
	if err != nil {
		return err
	}
	root, err := filepath.Abs(v.MountPoint)
	if err != nil {
		return err
	}
	if _, within := localRel(root, folder); !within {
		return fmt.Errorf("volume escapes configured mount")
	}
	return mounted(root)
}

func pathOverlap(a, b string) bool {
	a, b = path.Clean(a), path.Clean(b)
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") || a == "/" || b == "/"
}

func localRel(root, target string) (string, bool) {
	rel, err := filepath.Rel(root, target)
	return rel, err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func canonicalFolder(folder string) (string, error) {
	folder, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return "", err
	}
	folder, err = filepath.Abs(folder)
	if err != nil {
		return "", err
	}
	if filepath.Dir(folder) == folder {
		return "", fmt.Errorf("staging needs a dedicated directory")
	}
	return folder, nil
}

func (s Settings) checkRAIDMappings() error {
	raid, err := canonicalFolder(s.Storage.RAID.Path)
	if err != nil {
		return fmt.Errorf("RAID staging: %w", err)
	}
	for _, base := range []string{s.Storage.SSD.Path, s.Storage.Persistent.Path} {
		other, err := canonicalFolder(base)
		if err != nil {
			return err
		}
		_, insideOther := localRel(other, raid)
		_, containsOther := localRel(raid, other)
		if insideOther || containsOther {
			return fmt.Errorf("RAID staging must be disjoint from SSD and persistent directories")
		}
	}
	ssd, err := canonicalFolder(s.Storage.SSD.Path)
	if err != nil {
		return err
	}
	var raidRoots []string
	for _, m := range []struct {
		name, ssd string
		enabled   bool
		raid      StagingMapping
	}{{"xunlei", s.Downloaders.Xunlei.LocalRoot, s.Downloaders.Xunlei.Enabled, s.Downloaders.Xunlei.RAID}, {"aria2", s.Downloaders.Aria2.LocalRoot, s.Downloaders.Aria2.Enabled, s.Downloaders.Aria2.RAID}, {"surge", s.Downloaders.Surge.LocalRoot, s.Downloaders.Surge.Enabled, s.Downloaders.Surge.RAID}} {
		if !m.enabled {
			continue
		}
		if m.ssd != "" {
			primary, err := canonicalFolder(m.ssd)
			if err != nil {
				return fmt.Errorf("%s SSD staging: %w", m.name, err)
			}
			if _, within := localRel(ssd, primary); !within {
				return fmt.Errorf("%s SSD mapping must be within storage.ssd", m.name)
			}
		}
		if m.raid == (StagingMapping{}) {
			continue
		}
		root, err := canonicalFolder(m.raid.LocalRoot)
		if err != nil {
			return fmt.Errorf("%s RAID staging: %w", m.name, err)
		}
		if rel, within := localRel(raid, root); !within || rel == "." {
			return fmt.Errorf("%s RAID mapping must be a dedicated child of storage.raid_staging", m.name)
		}
		for _, other := range raidRoots {
			_, within := localRel(other, root)
			_, contains := localRel(root, other)
			if within || contains {
				return fmt.Errorf("downloaders need separate RAID staging directories")
			}
		}
		raidRoots = append(raidRoots, root)
		if err := writable(root); err != nil {
			return fmt.Errorf("%s RAID staging: %w", m.name, err)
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

const baiduCLIInbox = "/apps/bdpan/FetchLane/inbox"

func validBaiduSelfShareRoot(appRoot, root string) bool {
	return root == path.Dir(baiduCLIInbox) && (root == appRoot || strings.HasPrefix(root, appRoot+"/"))
}

func validBaiduCLIRoot(root string, parallel bool) bool {
	return root == baiduCLIInbox || parallel && (root == "/apps/bdpan" || root == path.Dir(baiduCLIInbox))
}
