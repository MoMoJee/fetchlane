package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestE10OptionalRAIDStorageConfiguration(t *testing.T) {
	settings, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	settings.Storage.SSD = Volume{Path: t.TempDir(), Budget: 1024}
	settings.Storage.Persistent = Volume{Path: t.TempDir(), Budget: 4096}
	settings.Database.Path = filepath.Join(settings.Storage.Persistent.Path, "db.sqlite")
	if err := settings.CheckStorage(); err != nil {
		t.Fatal("legacy one-volume staging config failed", err)
	}
	settings.Storage.RAID = Volume{Path: t.TempDir(), Budget: 2048}
	settings.Downloaders.Xunlei.Enabled = true
	settings.Downloaders.Xunlei.RemoteRoot = "/download/ssd"
	settings.Downloaders.Xunlei.RAID = StagingMapping{LocalRoot: filepath.Join(settings.Storage.RAID.Path, "xunlei"), RemoteRoot: "/download/raid"}
	settings.Downloaders.Aria2.Enabled = true
	settings.Downloaders.Aria2.RAID = StagingMapping{LocalRoot: filepath.Join(settings.Storage.RAID.Path, "aria2"), RemoteRoot: "/download/other-raid"}
	for _, mapping := range []StagingMapping{settings.Downloaders.Xunlei.RAID, settings.Downloaders.Aria2.RAID} {
		if err := os.Mkdir(mapping.LocalRoot, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := settings.CheckStorage(); err != nil {
		t.Fatal("valid separate mappings refused", err)
	}
	overlap := settings
	overlap.Downloaders.Aria2.RAID.LocalRoot = settings.Downloaders.Xunlei.RAID.LocalRoot
	if err := overlap.CheckStorage(); err == nil || !strings.Contains(err.Error(), "separate RAID staging directories") {
		t.Fatal("overlapping RAID roots accepted", err)
	}
	outside := settings
	outside.Downloaders.Aria2.RAID.LocalRoot = settings.Storage.SSD.Path
	if err := outside.CheckStorage(); err == nil || !strings.Contains(err.Error(), "dedicated child") {
		t.Fatal("RAID mapping escaped configured volume", err)
	}
	missing := settings
	missing.Storage.RAID.Path = filepath.Join(t.TempDir(), "missing")
	if err := missing.CheckStorageMounts(true); err == nil {
		t.Fatal("missing RAID mount passed guard")
	}
	if err := missing.CheckStorageMounts(false); err != nil {
		t.Fatal("missing RAID mount disabled the SSD guard", err)
	}
}

func TestSurgeRequiresPublicEgressAndDedicatedMappings(t *testing.T) {
	settings, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if settings.Downloaders.Surge.Enabled || settings.Downloaders.Surge.Slots != 2 {
		t.Fatal("unexpected Surge defaults")
	}
	settings.Storage.SSD = Volume{Path: t.TempDir(), Budget: 1024}
	settings.Storage.RAID = Volume{Path: t.TempDir(), Budget: 2048}
	settings.Storage.Persistent = Volume{Path: t.TempDir(), Budget: 4096}
	settings.Database.Path = filepath.Join(settings.Storage.Persistent.Path, "db.sqlite")
	ssd := filepath.Join(settings.Storage.SSD.Path, "surge")
	raid := filepath.Join(settings.Storage.RAID.Path, "surge")
	for _, path := range []string{ssd, raid} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FETCHLANE_TEST_SURGE_TOKEN", "fixture")
	settings.Downloaders.Surge = Surge{Enabled: true, Endpoint: "http://127.0.0.1:39001", ReadinessURL: "http://127.0.0.1:39002/readyz", TokenEnv: "FETCHLANE_TEST_SURGE_TOKEN", LocalRoot: ssd, RemoteRoot: "/staging/ssd", RAID: StagingMapping{LocalRoot: raid, RemoteRoot: "/staging/raid"}, Slots: 2, Workers: 4}
	if err := settings.validate(); err == nil || !strings.Contains(err.Error(), "enforced public egress") {
		t.Fatalf("unverified egress accepted: %v", err)
	}
	settings.Downloaders.Surge.PublicEgressEnforced = true
	settings.Downloaders.Surge.Slots = 10
	if err := settings.validate(); err != nil {
		t.Fatal(err)
	}
	if err := settings.CheckStorage(); err != nil {
		t.Fatal(err)
	}
	surge := &settings.Downloaders.Surge
	surge.ViewTurboEndpoint = "http://127.0.0.1:39002"
	surge.ViewTurboTokenEnv = "FETCHLANE_TEST_VIEW_READ"
	surge.ViewTurboWriteTokenEnv = "FETCHLANE_TEST_VIEW_WRITE"
	t.Setenv(surge.ViewTurboTokenEnv, "same")
	t.Setenv(surge.ViewTurboWriteTokenEnv, "same")
	if err := settings.validate(); err == nil || !strings.Contains(err.Error(), "separate from status reads") {
		t.Fatalf("shared read/write token accepted: %v", err)
	}
	t.Setenv(surge.ViewTurboWriteTokenEnv, "different")
	if err := settings.validate(); err != nil {
		t.Fatal(err)
	}
	settings.Downloaders.Surge.RAID.LocalRoot = ssd
	if err := settings.CheckStorage(); err == nil {
		t.Fatal("overlapping SSD and RAID mappings accepted")
	}
}
