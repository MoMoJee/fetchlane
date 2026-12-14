//go:build !linux

package tasks

func availableSpace(string) (int64, error) { return 1 << 62, nil }
func hostMetrics(string) map[string]any {
	return map[string]any{"status": "missing", "reason": "host procfs collectors require Linux"}
}

func backendMetrics(string) map[string]any {
	return map[string]any{"status": "missing", "reason": "cgroup collectors require Linux"}
}

func processMetrics() map[string]any { return nil }

func diskMetrics(string, string) map[string]any {
	return map[string]any{"reason": "disk collectors require Linux"}
}
