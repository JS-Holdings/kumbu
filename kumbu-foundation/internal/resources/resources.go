// Package resources holds the latest CPU/memory sample per container
// instance, aggregated per application and per host for the UI. It is a live
// snapshot only — nothing here is persisted, so the log store stays logs-only
// (DESIGN.md section 1.2 still holds: kumbu is not a metrics system; this is
// context next to the logs, not time series).
package resources

import (
	"sort"
	"sync"
	"time"
)

// MaxAge is how long a sample stays visible without a refresh; instances that
// stop being polled (stopped containers, lost hosts) age out.
const MaxAge = 30 * time.Second

// Sample is one container's latest resource reading.
type Sample struct {
	Host       string
	App        string
	Instance   string
	Name       string
	CPUPercent float64
	MemBytes   uint64
	MemLimit   uint64
	At         time.Time
}

// Usage is an aggregate over instances sharing a key (app or host).
type Usage struct {
	Key        string  `json:"key"`
	CPUPercent float64 `json:"cpu"`
	MemBytes   uint64  `json:"mem_bytes"`
	MemLimit   uint64  `json:"mem_limit"`
	Instances  int     `json:"instances"`
}

// Store is the concurrent sample registry sources write and the API reads.
type Store struct {
	mu  sync.RWMutex
	m   map[[2]string]Sample // (host, instance) → latest
	now func() time.Time
}

func NewStore() *Store { return &Store{m: map[[2]string]Sample{}, now: time.Now} }

// Set records the latest sample for its (host, instance).
func (s *Store) Set(smp Sample) {
	if smp.At.IsZero() {
		smp.At = s.now()
	}
	s.mu.Lock()
	s.m[[2]string{smp.Host, smp.Instance}] = smp
	s.mu.Unlock()
}

// fresh returns non-stale samples, pruning what has aged out.
func (s *Store) fresh() []Sample {
	cutoff := s.now().Add(-MaxAge)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Sample, 0, len(s.m))
	for k, smp := range s.m {
		if smp.At.Before(cutoff) {
			delete(s.m, k)
			continue
		}
		out = append(out, smp)
	}
	return out
}

// ByApp aggregates fresh samples per application key.
func (s *Store) ByApp() []Usage { return aggregate(s.fresh(), func(x Sample) string { return x.App }) }

// ByHost aggregates fresh samples per host.
func (s *Store) ByHost() []Usage {
	return aggregate(s.fresh(), func(x Sample) string { return x.Host })
}

func aggregate(samples []Sample, key func(Sample) string) []Usage {
	m := map[string]*Usage{}
	for _, smp := range samples {
		k := key(smp)
		u := m[k]
		if u == nil {
			u = &Usage{Key: k}
			m[k] = u
		}
		u.CPUPercent += smp.CPUPercent
		u.MemBytes += smp.MemBytes
		u.MemLimit += smp.MemLimit
		u.Instances++
	}
	out := make([]Usage, 0, len(m))
	for _, u := range m {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
