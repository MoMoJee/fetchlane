package tasks

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func hostMetrics(network string) map[string]any {
	out := map[string]any{"source": "procfs", "network_status": "missing", "cpu_status": "missing", "memory_status": "missing"}
	if raw, err := os.ReadFile("/proc/stat"); err == nil {
		line, _, _ := strings.Cut(string(raw), "\n")
		fields := strings.Fields(line)
		if len(fields) > 4 && fields[0] == "cpu" {
			out["cpu_status"] = "available"
			out["cpu_ticks"] = fields[1:]
		}
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if fields[0] == "MemTotal:" || fields[0] == "MemAvailable:" {
				out["memory_status"] = "available"
				out[strings.TrimSuffix(fields[0], ":")+"_kib"] = fields[1]
			}
		}
	}
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		if count, ok := loadavgThreadCount(string(raw)); ok {
			out["host_threads"] = count
		}
	}
	if raw, err := os.ReadFile("/proc/net/dev"); err == nil && network != "" {
		for _, line := range strings.Split(string(raw), "\n") {
			name, rawCounters, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(name) != network {
				continue
			}
			values := strings.Fields(rawCounters)
			if len(values) > 8 {
				out["network_status"] = "available"
				out["receive_bytes"] = values[0]
				out["send_bytes"] = values[8]
			}
		}
	}
	if entries, err := os.ReadDir("/proc"); err == nil {
		var count int
		for _, entry := range entries {
			if _, err := strconv.Atoi(entry.Name()); err == nil && entry.IsDir() {
				count++
			}
		}
		out["process_count"] = count
	}
	return out
}

func loadavgThreadCount(raw string) (uint64, bool) {
	fields := strings.Fields(raw)
	if len(fields) < 5 {
		return 0, false
	}
	running, total, ok := strings.Cut(fields[3], "/")
	if !ok {
		return 0, false
	}
	if _, err := strconv.ParseUint(running, 10, 64); err != nil {
		return 0, false
	}
	count, err := strconv.ParseUint(total, 10, 64)
	return count, err == nil
}

func processMetrics() map[string]any {
	out := map[string]any{"source": "procfs"}
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok && key == "Threads" {
			if count, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
				out["process_threads"] = count
			}
			break
		}
	}
	return out
}

func backendMetrics(path string) map[string]any {
	info := map[string]any{"source": "cgroup_v2", "status": "missing"}
	if path == "" {
		return info
	}
	if !filepath.IsAbs(path) {
		info["reason"] = "invalid cgroup path"
		return info
	}
	if raw, err := os.ReadFile(filepath.Join(path, "cpu.stat")); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "usage_usec" {
				info["cpu_usage_usec"] = fields[1]
			}
		}
	}
	for key, name := range map[string]string{"memory_bytes": "memory.current", "pids": "pids.current"} {
		if raw, err := os.ReadFile(filepath.Join(path, name)); err == nil {
			info[key] = strings.TrimSpace(string(raw))
		}
	}
	if len(info) > 2 {
		info["status"] = "available"
	}
	return info
}
