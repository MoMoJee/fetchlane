package tasks

import (
	"context"
	"log/slog"
	"maps"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const telemetryExpiry = 30 * time.Second

type transferMeters struct{ retrieved, archives atomic.Uint64 }

type metricSampler struct {
	mu             sync.RWMutex
	time           time.Time
	host, process  map[string]any
	engines, disks map[string]map[string]any
	traffic        map[string]any
}

var hostFields = []string{"cpu_percent", "io_wait_percent", "logical_cores_percent", "process_count", "host_threads", "MemTotal_kib", "MemAvailable_kib", "memory_used_kib", "SwapTotal_kib", "SwapFree_kib", "receive_bytes", "send_bytes", "receive_bytes_per_second", "send_bytes_per_second", "link_speed_mbps", "receive_link_percent", "send_link_percent", "receive_dropped", "send_dropped", "receive_errors", "send_errors"}
var engineFields = []string{"cpu_cores", "cpu_limit_cores", "cpu_throttled_usec", "cpu_throttled_periods", "memory_bytes", "memory_limit_bytes", "memory_low_bytes", "oom_events", "oom_kill_events", "pids", "pids_limit", "direct_process_count", "receive_bytes_per_second", "send_bytes_per_second"}
var diskFields = []string{"mounted", "disk_capacity_bytes", "disk_used_bytes", "disk_available_bytes", "disk_read_bytes_per_second", "disk_write_bytes_per_second", "disk_read_latency_ms", "disk_write_latency_ms"}
var trafficFields = []string{"retrieved_bytes", "archive_bytes", "retrieved_bytes_per_second", "archive_bytes_per_second", "source_bytes_per_second", "p2p_upload_bytes_per_second"}

func (s Service) sampleMetrics(ctx context.Context) {
	interval := s.MetricInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var pruneMinute int64 = -1
	for {
		now := time.Now().UTC()
		host, process := hostMetrics(s.MetricInterface), processMetrics()
		engines := map[string]map[string]any{}
		for _, engine := range s.Engines {
			item := backendMetrics(s.MetricCgroups[engine.ID])
			if rates, ok := engine.Adapter.(interface {
				GlobalRates(context.Context) (int64, int64, error)
			}); ok {
				bounded, cancel := context.WithTimeout(ctx, time.Second)
				in, out, err := rates.GlobalRates(bounded)
				cancel()
				if err == nil {
					item["receive_bytes_per_second"], item["send_bytes_per_second"], item["network_source"] = in, out, "aria2_rpc_daemon"
				} else {
					item["network_reason"] = "aria2_rpc_unavailable"
				}
			}
			engines[engine.ID] = item
		}
		disks := map[string]map[string]any{}
		for _, name := range []string{"root", "raid", "ssd"} {
			conf, ok := s.MetricDisks[name]
			if ok {
				disks[name] = diskMetrics(conf.MountPoint, conf.Device)
			} else if name == "root" {
				disks[name] = diskMetrics("/", "")
			} else {
				disks[name] = map[string]any{"reason": "disk_not_configured"}
			}
		}
		traffic := map[string]any{"source": "fetchlane_http", "retrieved_bytes": strconv.FormatUint(s.traffic.retrieved.Load(), 10), "archive_bytes": strconv.FormatUint(s.traffic.archives.Load(), 10)}
		s.metrics.mu.Lock()
		elapsed := now.Sub(s.metrics.time)
		if !s.metrics.time.IsZero() && elapsed > 0 && elapsed <= telemetryExpiry {
			seconds := elapsed.Seconds()
			for _, key := range []string{"receive_bytes", "send_bytes"} {
				delta(host, s.metrics.host, key, key+"_per_second", seconds)
			}
			cpuRates(host, s.metrics.host)
			delta(process, s.metrics.process, "cpu_usage_ns", "cpu_cores", seconds*1e9)
			for id, item := range engines {
				previous := s.metrics.engines[id]
				delta(item, previous, "cpu_usage_usec", "cpu_cores", seconds*1e6)
				if amount, ok := counterChange(item, previous, "oom_events"); ok && amount > 0 {
					item["recent_oom_at"] = now.Unix()
				} else if last, ok := number(previous["recent_oom_at"]); ok && now.Unix()-int64(last) < 300 {
					item["recent_oom_at"] = int64(last)
				}
			}
			for _, key := range []string{"retrieved_bytes", "archive_bytes"} {
				delta(traffic, s.metrics.traffic, key, key+"_per_second", seconds)
			}
			for id, disk := range disks {
				diskRates(disk, s.metrics.disks[id], seconds)
			}
		}
		if total, t := number(host["MemTotal_kib"]); t {
			if available, a := number(host["MemAvailable_kib"]); a && total >= available {
				host["memory_used_kib"] = total - available
			}
		}
		s.metrics.time, s.metrics.host, s.metrics.process, s.metrics.engines, s.metrics.disks, s.metrics.traffic = now, host, process, engines, disks, traffic
		s.metrics.mu.Unlock()
		minute := now.Unix() / 60 * 60
		if err := s.recordMetricMinute(ctx, minute, pruneMinute != minute, historySamples(host, process, traffic, engines, disks)); err != nil {
			if ctx.Err() == nil {
				slog.Warn("admin telemetry history write failed", "error", err)
			}
		} else {
			pruneMinute = minute
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func number(raw any) (float64, bool) {
	var value float64
	switch v := raw.(type) {
	case float64:
		value = v
	case int:
		value = float64(v)
	case int64:
		value = float64(v)
	case uint64:
		value = float64(v)
	case string:
		var err error
		value, err = strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return value, !math.IsNaN(value) && !math.IsInf(value, 0)
}

func counterChange(now, previous map[string]any, key string) (float64, bool) {
	x, xok := number(now[key])
	y, yok := number(previous[key])
	return x - y, xok && yok && x >= y
}
func delta(now, previous map[string]any, key, destination string, seconds float64) {
	if amount, ok := counterChange(now, previous, key); ok && seconds > 0 {
		now[destination] = amount / seconds
	}
}

func cpuRates(host, previous map[string]any) {
	rates := func(a, b []string) (float64, float64, bool) {
		current, old := parseTicks(a), parseTicks(b)
		if len(current) < 5 || len(old) < 5 {
			return 0, 0, false
		}
		x, y := sumTicks(current), sumTicks(old)
		if x <= y || current[3] < old[3] || current[4] < old[4] {
			return 0, 0, false
		}
		idle, wait := current[3]-old[3], current[4]-old[4]
		if idle+wait > x-y {
			return 0, 0, false
		}
		return 100 * (1 - float64(idle+wait)/float64(x-y)), 100 * float64(wait) / float64(x-y), true
	}
	a, _ := host["cpu_ticks"].([]string)
	b, _ := previous["cpu_ticks"].([]string)
	if usage, wait, ok := rates(a, b); ok {
		host["cpu_percent"], host["io_wait_percent"] = usage, wait
	}
	cores, _ := host["core_ticks"].(map[string][]string)
	old, _ := previous["core_ticks"].(map[string][]string)
	derived := map[string]float64{}
	for id, ticks := range cores {
		if usage, _, ok := rates(ticks, old[id]); ok {
			derived[id] = usage
		}
	}
	if len(derived) > 0 {
		host["logical_cores_percent"] = derived
	}
	if speed, ok := number(host["link_speed_mbps"]); ok && speed > 0 {
		for _, direction := range []string{"receive", "send"} {
			if rate, ok := number(host[direction+"_bytes_per_second"]); ok {
				host[direction+"_link_percent"] = rate * 8 * 100 / (speed * 1e6)
			}
		}
	}
}

func diskRates(now, previous map[string]any, elapsed float64) {
	for _, direction := range []string{"read", "write"} {
		if change, ok := counterChange(now, previous, direction+"_sectors"); ok {
			now["disk_"+direction+"_bytes_per_second"] = 512 * change / elapsed
		}
		ops, ok := counterChange(now, previous, direction+"_ops")
		duration, valid := counterChange(now, previous, direction+"_ms")
		if ok && valid && ops > 0 {
			now["disk_"+direction+"_latency_ms"] = duration / ops
		}
	}
}

func sumTicks(ticks []uint64) uint64 {
	var total uint64
	for _, t := range ticks[:min(len(ticks), 8)] {
		total += t
	}
	return total
}
func parseTicks(raw []string) []uint64 {
	fields := make([]uint64, 0, len(raw))
	for _, item := range raw {
		value, err := strconv.ParseUint(item, 10, 64)
		if err != nil {
			return nil
		}
		fields = append(fields, value)
	}
	return fields
}

func (s Service) readMetrics() (time.Time, map[string]any, map[string]any, map[string]map[string]any) {
	s.metrics.mu.RLock()
	defer s.metrics.mu.RUnlock()
	stamp := s.metrics.time
	expired := !stamp.IsZero() && time.Since(stamp) > telemetryExpiry
	engines := make(map[string]map[string]any, len(s.Engines))
	for _, engine := range s.Engines {
		engines[engine.ID] = metricView(maps.Clone(s.metrics.engines[engine.ID]), stamp, expired, engineFields)
	}
	host := metricView(maps.Clone(s.metrics.host), stamp, expired, hostFields)
	delete(host, "cpu_ticks")
	delete(host, "core_ticks")
	return stamp, host, metricView(maps.Clone(s.metrics.process), stamp, expired, []string{"process_threads", "cpu_cores", "rss_kib"}), engines
}

func (s Service) readStorageMetrics() (map[string]map[string]any, map[string]any) {
	s.metrics.mu.RLock()
	defer s.metrics.mu.RUnlock()
	stamp := s.metrics.time
	expired := !stamp.IsZero() && time.Since(stamp) > telemetryExpiry
	disks := map[string]map[string]any{}
	for _, name := range []string{"root", "raid", "ssd"} {
		view := metricView(maps.Clone(s.metrics.disks[name]), stamp, expired, diskFields)
		for _, key := range []string{"read_ops", "read_sectors", "read_ms", "write_ops", "write_sectors", "write_ms"} {
			delete(view, key)
		}
		disks[name] = view
	}
	return disks, metricView(maps.Clone(s.metrics.traffic), stamp, expired, trafficFields)
}

func metricView(data map[string]any, sampled time.Time, stale bool, fields []string) map[string]any {
	if data == nil {
		data = map[string]any{}
	}
	status := "missing"
	fieldStatus := map[string]string{}
	for _, field := range fields {
		value, present := data[field]
		state := "missing"
		if present && value != nil {
			state = "available"
			if stale {
				state = "stale"
			}
			status = state
		} else {
			data[field] = nil
		}
		fieldStatus[field] = state
	}
	data["status"], data["field_status"] = status, fieldStatus
	if !sampled.IsZero() {
		data["sampled_at"] = sampled
	}
	return data
}
