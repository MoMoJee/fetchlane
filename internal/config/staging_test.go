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
