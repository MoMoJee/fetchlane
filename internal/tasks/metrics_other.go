//go:build !linux

package tasks

func hostMetrics(string) map[string]any {
	return map[string]any{"status": "missing", "reason": "host procfs collectors require Linux"}
}
