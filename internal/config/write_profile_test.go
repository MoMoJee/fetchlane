package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBaiduWriteProfile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(file, []byte(`{"downloaders":{"baidu":{"write_profile":"memory"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FETCHLANE_BAIDU_WRITE_PROFILE", "")
	if err := os.Unsetenv("FETCHLANE_BAIDU_WRITE_PROFILE"); err != nil {
		t.Fatal(err)
	}
	check := func(path, want string) {
		t.Helper()
		s, err := Load(path)
		if err != nil || s.Downloaders.Baidu.WriteProfile != want {
			t.Fatalf("got %q, %v; want %q", s.Downloaders.Baidu.WriteProfile, err, want)
		}
	}
	check("", "balanced")
	check(file, "memory")
	for _, mode := range []string{"throughput", "balanced", "memory"} {
		t.Setenv("FETCHLANE_BAIDU_WRITE_PROFILE", mode)
		check(file, mode)
	}
	t.Setenv("FETCHLANE_BAIDU_WRITE_PROFILE", "fastest")
	if _, err := Load(file); err == nil || !strings.Contains(err.Error(), "write_profile") {
		t.Fatalf("invalid setting: %v", err)
	}
}
