// Package identity resolves raw container metadata to a stable application key
// — the continuity feature (DESIGN.md section 4). Resolution is a pure function
// of the metadata: no I/O, deterministic, exhaustively unit-testable. It runs
// once per instance (on container start/inspect), never per line.
package identity

import (
	"strings"
)

// Meta is the raw instance metadata a source observes.
type Meta struct {
	Name   string // container name (may carry a leading '/')
	Image  string // image ref, possibly with registry/port/tag/digest
	Labels map[string]string
}

// Resolver maps instance metadata to (app, service).
type Resolver interface {
	Resolve(m Meta) (app, service string)
}

// DefaultLabel is the explicit-override label key unless configured otherwise.
const DefaultLabel = "kumbu.app"

const (
	composeProject = "com.docker.compose.project"
	composeService = "com.docker.compose.service"
	swarmService   = "com.docker.swarm.service.name"
	testcontainers = "org.testcontainers"
)

// Default is the rule-chain resolver: explicit label → compose → swarm →
// name (replica index stripped) → image basename. First match wins.
type Default struct {
	Label string // override label key; "" means DefaultLabel
}

func (d Default) Resolve(m Meta) (app, service string) {
	key := d.Label
	if key == "" {
		key = DefaultLabel
	}
	service = m.Labels[composeService]
	if v := m.Labels[key]; v != "" {
		return v, service
	}
	if p := m.Labels[composeProject]; p != "" && service != "" {
		return p + "/" + service, service
	}
	if v := m.Labels[swarmService]; v != "" {
		return v, ""
	}
	// Testcontainers spawns hundreds of randomly-named one-shot containers
	// (incl. its ryuk reaper); grouped they are one logical app, ungrouped
	// they bury the real ones. Service = image basename for drill-down.
	if m.Labels[testcontainers] == "true" {
		return "testcontainers", ImageBase(m.Image)
	}
	if n := strings.TrimPrefix(m.Name, "/"); n != "" {
		return StripReplica(n), ""
	}
	if b := ImageBase(m.Image); b != "" {
		return b, ""
	}
	return "unknown", ""
}

// StripReplica removes a trailing replica index: -N, _N or .N.
func StripReplica(name string) string {
	i := strings.LastIndexAny(name, "-_.")
	if i <= 0 || i == len(name)-1 {
		return name
	}
	for _, c := range name[i+1:] {
		if c < '0' || c > '9' {
			return name
		}
	}
	return name[:i]
}

// ImageBase reduces an image ref to its basename: registry (with port), path,
// tag and digest are stripped. "reg:5000/team/worker:3.1@sha256:…" → "worker".
func ImageBase(ref string) string {
	if i := strings.LastIndexByte(ref, '/'); i >= 0 {
		ref = ref[i+1:]
	}
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.IndexByte(ref, ':'); i >= 0 {
		ref = ref[:i]
	}
	return ref
}
