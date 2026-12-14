package tasks

import (
	"bufio"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func availableSpace(path string) (int64, error) {
	var st unix.Statfs_t
	err := unix.Statfs(path, &st)
	return int64(st.Bavail) * st.Bsize, err
}
func hostMetrics(network string) map[string]any {
	out := map[string]any{"source": "procfs", "network_status": "missing", "cpu_status": "missing", "memory_status": "missing"}
	if raw, err := os.ReadFile("/proc/stat"); err == nil {
		cores := map[string][]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 6 || !strings.HasPrefix(fields[0], "cpu") {
				break
			}
			if fields[0] == "cpu" {
				out["cpu_status"], out["cpu_ticks"] = "available", fields[1:]
			} else {
				cores[fields[0]] = fields[1:]
			}
		}
		out["core_ticks"] = cores
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if fields[0] == "MemTotal:" || fields[0] == "MemAvailable:" || fields[0] == "SwapTotal:" || fields[0] == "SwapFree:" {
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
			if len(values) >= 16 {
				out["network_status"] = "available"
				out["receive_bytes"] = values[0]
				out["send_bytes"] = values[8]
				out["receive_errors"], out["receive_dropped"] = values[2], values[3]
				out["send_errors"], out["send_dropped"] = values[10], values[11]
				out["network_interface"] = network
				if speed := readNumber(filepath.Join("/sys/class/net", network, "speed")); speed != "" {
					if value, _ := strconv.ParseUint(speed, 10, 64); value > 0 {
						out["link_speed_mbps"] = speed
					}
				}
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

func readNumber(filename string) string {
	raw, err := os.ReadFile(filename)
	if err != nil {
		return ""
	}
	value := strings.TrimSpace(string(raw))
	if _, err := strconv.ParseUint(value, 10, 64); err != nil {
		return ""
	}
	return value
}

func processMetrics() map[string]any {
	out := map[string]any{"source": "procfs"}
	if raw, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			key, value, _ := strings.Cut(line, ":")
			fields := strings.Fields(value)
			if len(fields) == 0 {
				continue
			}
			switch key {
			case "Threads":
				out["process_threads"] = fields[0]
			case "VmRSS":
				out["rss_kib"] = fields[0]
			}
		}
	}
	var usage unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err == nil {
		out["cpu_usage_ns"] = strconv.FormatInt(usage.Utime.Nano()+usage.Stime.Nano(), 10)
	}
	return out
}

func backendMetrics(root string) map[string]any {
	info := map[string]any{"source": "cgroup_v2"}
	if root == "" {
		info["reason"] = "cgroup_not_configured"
		return info
	}
	if !filepath.IsAbs(root) {
		info["reason"] = "invalid_cgroup_path"
		return info
	}
	readPairs := func(filename string, values map[string]string) {
		if raw, err := os.ReadFile(filepath.Join(root, filename)); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				fields := strings.Fields(line)
				if len(fields) == 2 && values[fields[0]] != "" {
					info[values[fields[0]]] = fields[1]
				}
			}
		}
	}
	readPairs("cpu.stat", map[string]string{"usage_usec": "cpu_usage_usec", "throttled_usec": "cpu_throttled_usec", "nr_throttled": "cpu_throttled_periods"})
	readPairs("memory.events", map[string]string{"oom": "oom_events", "oom_kill": "oom_kill_events"})
	for key, name := range map[string]string{"memory_bytes": "memory.current", "memory_limit_bytes": "memory.max", "memory_low_bytes": "memory.low", "pids": "pids.current", "pids_limit": "pids.max"} {
		if raw, err := os.ReadFile(filepath.Join(root, name)); err == nil {
			info[key] = strings.TrimSpace(string(raw))
		}
	}
	if raw, err := os.ReadFile(filepath.Join(root, "cpu.max")); err == nil {
		if parts := strings.Fields(string(raw)); len(parts) == 2 {
			quota, qerr := strconv.ParseFloat(parts[0], 64)
			period, perr := strconv.ParseFloat(parts[1], 64)
			if parts[0] == "max" {
				info["cpu_limit_cores"] = "max"
			} else if qerr == nil && perr == nil && period > 0 {
				info["cpu_limit_cores"] = quota / period
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(root, "cgroup.procs")); err == nil {
		info["direct_process_count"] = len(strings.Fields(string(raw)))
	}
	if len(info) == 1 {
		info["reason"] = "cgroup_unreadable"
	}
	return info
}

func diskMetrics(mount, device string) map[string]any {
	out := map[string]any{"source": "mountinfo/statfs/diskstats"}
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		out["reason"] = "mountinfo_unreadable"
		return out
	}
	defer file.Close()
	found := false
	scan := bufio.NewScanner(file)
	for scan.Scan() {
		f := strings.Fields(scan.Text())
		if len(f) > 4 && strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, `\`).Replace(f[4]) == mount {
			found = true
			break
		}
	}
	if err := scan.Err(); err != nil {
		return out
	}
	out["mounted"] = found
	if !found {
		return out
	}
	var stat unix.Statfs_t
	if unix.Statfs(mount, &stat) == nil && stat.Bsize > 0 {
		unit := uint64(stat.Bsize)
		out["disk_capacity_bytes"] = stat.Blocks * unit
		out["disk_used_bytes"] = (stat.Blocks - stat.Bfree) * unit
		out["disk_available_bytes"] = stat.Bavail * unit
	}
	if device == "" {
		return out
	}
	raw, err := os.ReadFile("/proc/diskstats")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 14 || f[2] != device {
			continue
		}
		for key, index := range map[string]int{"read_ops": 3, "read_sectors": 5, "read_ms": 6, "write_ops": 7, "write_sectors": 9, "write_ms": 10} {
			out[key] = f[index]
		}
		break
	}
	return out
}
