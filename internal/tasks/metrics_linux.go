package tasks

import (
	"os"
	"strconv"
	"strings"
)

func hostMetrics(network string) map[string]any {
	out := map[string]any{"source": "procfs", "network_status": "missing", "cpu_status": "missing", "memory_status": "missing", "threads_status": "missing"}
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
	if raw, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			key, val, ok := strings.Cut(line, ":")
			if ok && key == "Threads" {
				out["threads_status"] = "available"
				out["process_threads"], _ = strconv.Atoi(strings.TrimSpace(val))
			}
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
	return out
}
