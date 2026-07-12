package resources

import (
	"testing"
	"time"
)

func TestAggregateByAppAndHost(t *testing.T) {
	s := NewStore()
	base := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return base }
	s.Set(Sample{Host: "web-1", App: "shop", Instance: "a", CPUPercent: 10, MemBytes: 100, MemLimit: 1000})
	s.Set(Sample{Host: "web-1", App: "shop", Instance: "b", CPUPercent: 5, MemBytes: 50, MemLimit: 1000})
	s.Set(Sample{Host: "db-1", App: "pg", Instance: "c", CPUPercent: 2, MemBytes: 200, MemLimit: 2000})

	apps := s.ByApp()
	if len(apps) != 2 {
		t.Fatalf("apps: %v", apps)
	}
	if apps[1].Key != "shop" || apps[1].CPUPercent != 15 || apps[1].MemBytes != 150 || apps[1].Instances != 2 {
		t.Fatalf("shop aggregate wrong: %+v", apps[1])
	}
	hosts := s.ByHost()
	if len(hosts) != 2 || hosts[1].Key != "web-1" || hosts[1].Instances != 2 {
		t.Fatalf("hosts aggregate wrong: %v", hosts)
	}
}

func TestSetReplacesAndStalePrunes(t *testing.T) {
	s := NewStore()
	base := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
	now := base
	s.now = func() time.Time { return now }

	s.Set(Sample{Host: "h", App: "a", Instance: "i", CPUPercent: 10})
	s.Set(Sample{Host: "h", App: "a", Instance: "i", CPUPercent: 20}) // replace, not add
	if apps := s.ByApp(); len(apps) != 1 || apps[0].CPUPercent != 20 || apps[0].Instances != 1 {
		t.Fatalf("replace failed: %v", apps)
	}

	now = base.Add(MaxAge + time.Second)
	if apps := s.ByApp(); len(apps) != 0 {
		t.Fatalf("stale sample not pruned: %v", apps)
	}
}
