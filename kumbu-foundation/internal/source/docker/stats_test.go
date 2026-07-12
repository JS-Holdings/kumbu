package docker

import (
	"encoding/json"
	"testing"
)

func TestStatsMath(t *testing.T) {
	raw := `{
	  "cpu_stats":  {"cpu_usage": {"total_usage": 400000000}, "system_cpu_usage": 10000000000, "online_cpus": 8},
	  "precpu_stats": {"cpu_usage": {"total_usage": 200000000}, "system_cpu_usage": 9000000000},
	  "memory_stats": {"usage": 104857600, "limit": 2147483648, "stats": {"inactive_file": 4857600}}
	}`
	var s statsJSON
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	// (200e6 / 1e9) * 8 cpus * 100 = 160% — the `docker stats` convention
	// where each core is 100%.
	if got := cpuPercent(s); got < 159.9 || got > 160.1 {
		t.Fatalf("cpuPercent = %v, want ~160", got)
	}
	used, limit := memUsage(s)
	if used != 100000000 || limit != 2147483648 {
		t.Fatalf("memUsage = %d/%d", used, limit)
	}
}

func TestStatsMathDegenerate(t *testing.T) {
	var s statsJSON // all zero (one-shot / first sample): no delta, no panic
	if got := cpuPercent(s); got != 0 {
		t.Fatalf("zero stats should give 0%%, got %v", got)
	}
}
