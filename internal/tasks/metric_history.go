package tasks

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

const historyRetention = 7 * 24 * time.Hour

var historyFields = map[string][]string{
	"host":    {"cpu_percent", "io_wait_percent", "memory_used_kib", "receive_bytes_per_second", "send_bytes_per_second"},
	"process": {"cpu_cores", "rss_kib", "process_threads"},
	"traffic": {"retrieved_bytes_per_second", "archive_bytes_per_second"},
	"disk":    {"disk_read_bytes_per_second", "disk_write_bytes_per_second", "disk_available_bytes", "disk_read_latency_ms", "disk_write_latency_ms"},
	"backend": {"cpu_cores", "memory_bytes", "pids", "receive_bytes_per_second", "send_bytes_per_second"},
}

type historySample struct {
	series, source string
	value          float64
}

func historySamples(host, process, traffic map[string]any, engines, disks map[string]map[string]any) []historySample {
	var result []historySample
	add := func(prefix, category string, values map[string]any) {
		source, _ := values["source"].(string)
		for _, field := range historyFields[category] {
			if value, ok := number(values[field]); ok {
				fieldSource := source
				if category == "backend" && (strings.HasPrefix(field, "receive_") || strings.HasPrefix(field, "send_")) {
					if network, ok := values["network_source"].(string); ok {
						fieldSource = network
					}
				}
				result = append(result, historySample{prefix + "." + field, fieldSource, value})
			}
		}
	}
	add("host", "host", host)
	add("process", "process", process)
	add("traffic", "traffic", traffic)
	for id, values := range engines {
		add("backend."+id, "backend", values)
	}
	for id, values := range disks {
		add("disk."+id, "disk", values)
	}
	return result
}

func (s Service) recordMetricMinute(ctx context.Context, minute int64, prune bool, samples []historySample) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if prune {
		if _, err := tx.ExecContext(ctx, `DELETE FROM metric_minutes WHERE minute<?`, minute-int64(historyRetention/time.Second)); err != nil {
			return err
		}
	}
	for _, sample := range samples {
		if _, err := tx.ExecContext(ctx, `INSERT INTO metric_minutes(minute,series,source,samples,total,peak) VALUES(?,?,?,1,?,?) ON CONFLICT(minute,series) DO UPDATE SET samples=samples+1,total=total+excluded.total,peak=max(peak,excluded.peak)`, minute, sample.series, sample.source, sample.value, sample.value); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s Service) adminHistory(w http.ResponseWriter, r *http.Request, _ identity.Principal) error {
	span := time.Hour
	switch r.URL.Query().Get("window") {
	case "", "1h":
	case "24h":
		span = 24 * time.Hour
	case "7d":
		span = historyRetention
	default:
		return httpapi.NewProblem(422, "metric_window", "Supported windows are 1h, 24h and 7d")
	}
	series := r.URL.Query().Get("series")
	if series == "" {
		series = "host.cpu_percent"
	}
	if len(series) > 120 || strings.ContainsAny(series, " \r\n") {
		return httpapi.NewProblem(422, "metric_series", "Invalid metric series")
	}
	now := time.Now().UTC().Truncate(time.Minute)
	from := now.Add(-span).Add(time.Minute)
	rows, err := s.DB.QueryContext(r.Context(), `SELECT minute,source,samples,total/samples,peak FROM metric_minutes WHERE series=? AND minute>=? AND minute<=? ORDER BY minute`, series, from.Unix(), now.Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	type point struct {
		Minute  int64   `json:"minute"`
		Source  string  `json:"source"`
		Samples int     `json:"samples"`
		Mean    float64 `json:"mean"`
		Peak    float64 `json:"peak"`
	}
	items := []point{}
	for rows.Next() {
		var p point
		if err := rows.Scan(&p.Minute, &p.Source, &p.Samples, &p.Mean, &p.Peak); err != nil {
			return err
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpapi.WriteJSON(w, 200, map[string]any{"series": series, "bucket_seconds": 60, "retention_days": 7, "from": from.Unix(), "to": now.Unix(), "items": items})
	return nil
}
