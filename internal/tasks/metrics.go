package tasks

import (
	"context"
	"maps"
	"strconv"
	"sync"
	"time"
)

type metricSampler struct {
	mu      sync.RWMutex
	time    time.Time
	host    map[string]any
	process map[string]any
	engines map[string]map[string]any
}

func (s Service) sampleMetrics(ctx context.Context) {
	interval := s.MetricInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		now := time.Now().UTC()
		host := hostMetrics(s.MetricInterface)
		process := processMetrics()
		engines := map[string]map[string]any{}
		for _, engine := range s.Engines {
			engines[engine.ID] = backendMetrics(s.MetricCgroups[engine.ID])
		}
		s.metrics.mu.Lock()
		elapsed := now.Sub(s.metrics.time).Seconds()
		if !s.metrics.time.IsZero() && elapsed > 0 {
			delta(host, s.metrics.host, "receive_bytes", "receive_bytes_per_second", elapsed)
			delta(host, s.metrics.host, "send_bytes", "send_bytes_per_second", elapsed)
			if newCPU, oldCPU := cpuFields(host), cpuFields(s.metrics.host); len(newCPU) >= 5 && len(oldCPU) >= 5 {
				totalOld, totalNew := sumTicks(oldCPU), sumTicks(newCPU)
				if totalNew > totalOld && newCPU[3]+newCPU[4] >= oldCPU[3]+oldCPU[4] {
					idle := (newCPU[3] + newCPU[4]) - (oldCPU[3] + oldCPU[4])
					if idle <= totalNew-totalOld {
						host["cpu_percent"] = 100 * (1 - float64(idle)/float64(totalNew-totalOld))
					}
				}
			}
			for id, engine := range engines {
				delta(engine, s.metrics.engines[id], "cpu_usage_usec", "cpu_cores", elapsed*1e6)
			}
		}
		s.metrics.time, s.metrics.host, s.metrics.process, s.metrics.engines = now, host, process, engines
		s.metrics.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func delta(now, previous map[string]any, key, destination string, seconds float64) {
	a, aOK := now[key].(string)
	b, bOK := previous[key].(string)
	if !aOK || !bOK {
		return
	}
	x, errA := strconv.ParseUint(a, 10, 64)
	y, errB := strconv.ParseUint(b, 10, 64)
	if errA == nil && errB == nil && x >= y {
		now[destination] = float64(x-y) / seconds
	}
}

func sumTicks(ticks []uint64) uint64 {
	var total uint64
	for _, t := range ticks[:min(len(ticks), 8)] {
		total += t
	}
	return total
}
func cpuFields(sample map[string]any) []uint64 {
	raw, _ := sample["cpu_ticks"].([]string)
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
	host := maps.Clone(s.metrics.host)
	engines := make(map[string]map[string]any, len(s.metrics.engines))
	for key, value := range s.metrics.engines {
		engines[key] = maps.Clone(value)
	}
	interval := s.MetricInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	expired := !s.metrics.time.IsZero() && time.Since(s.metrics.time) > interval*3
	host = metricView(host, s.metrics.time, expired, []string{"cpu_percent", "process_count", "host_threads", "MemTotal_kib", "MemAvailable_kib", "receive_bytes_per_second", "send_bytes_per_second"})
	for _, engine := range s.Engines {
		engines[engine.ID] = metricView(engines[engine.ID], s.metrics.time, expired, []string{"cpu_cores", "memory_bytes", "pids", "receive_bytes_per_second", "send_bytes_per_second"})
	}
	process := metricView(maps.Clone(s.metrics.process), s.metrics.time, expired, []string{"process_threads"})
	return s.metrics.time, host, process, engines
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
	data["status"] = status
	data["field_status"] = fieldStatus
	if !sampled.IsZero() {
		data["sampled_at"] = sampled
	}
	return data
}
