package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/js-holdings/kumbu/internal/api"
	"github.com/js-holdings/kumbu/internal/config"
	"github.com/js-holdings/kumbu/internal/engine"
	"github.com/js-holdings/kumbu/internal/identity"
	"github.com/js-holdings/kumbu/internal/resources"
	"github.com/js-holdings/kumbu/internal/source"
	"github.com/js-holdings/kumbu/internal/source/docker"
)

// hostsFile persists dashboard-added hosts across restarts, next to the
// working directory's kumbu.db. Config-file hosts stay in the config file;
// this holds only what the UI added.
const hostsFile = "kumbu-hosts.json"

type hostEntry struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	static  bool   // from the config file → not removable via the API
	src     *docker.Source
}

// hostManager implements api.HostManager over the engine: it owns the
// name→source map, starts/stops sources at runtime, and persists
// dashboard-added hosts.
type hostManager struct {
	mu       sync.Mutex
	eng      *engine.Engine
	res      *resources.Store
	resolver identity.Resolver
	entries  []*hostEntry
}

var _ api.HostManager = (*hostManager)(nil)

// newHostManager builds sources for the config hosts plus any persisted
// dashboard-added ones. Call before engine.New so the initial sources ride
// along with Run.
func newHostManager(cfg config.Config, resolver identity.Resolver, res *resources.Store) (*hostManager, []source.Source, error) {
	m := &hostManager{res: res, resolver: resolver}
	for _, h := range cfg.Hosts {
		if err := m.append(h.Name, h.Address, true); err != nil {
			return nil, nil, err
		}
	}
	if raw, err := os.ReadFile(hostsFile); err == nil {
		var saved []hostEntry
		if err := json.Unmarshal(raw, &saved); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", hostsFile, err)
		}
		for _, h := range saved {
			if m.find(h.Name) != nil {
				continue // config file wins on name collisions
			}
			if err := m.append(h.Name, h.Address, false); err != nil {
				return nil, nil, fmt.Errorf("%s: host %q: %w", hostsFile, h.Name, err)
			}
		}
	}
	srcs := make([]source.Source, 0, len(m.entries))
	for _, e := range m.entries {
		srcs = append(srcs, e.src)
	}
	return m, srcs, nil
}

// SetEngine wires the running engine in (the manager is built first, so the
// initial sources can be handed to engine.New).
func (m *hostManager) SetEngine(e *engine.Engine) { m.eng = e }

func (m *hostManager) find(name string) *hostEntry {
	for _, e := range m.entries {
		if e.Name == name {
			return e
		}
	}
	return nil
}

func (m *hostManager) append(name, address string, static bool) error {
	s, err := docker.New(name, address, m.resolver)
	if err != nil {
		return err
	}
	s.SampleResources(m.res)
	m.entries = append(m.entries, &hostEntry{Name: name, Address: address, static: static, src: s})
	return nil
}

func (m *hostManager) List() []api.HostInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]api.HostInfo, 0, len(m.entries))
	for _, e := range m.entries {
		hi := api.HostInfo{Name: e.Name, Address: e.Address, Removable: !e.static}
		st := e.src.State()
		hi.Connected, hi.Streams, hi.LastError = st.Connected, st.Streams, st.LastError
		out = append(out, hi)
	}
	return out
}

func (m *hostManager) Add(name, address string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("host name is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.find(name) != nil {
		return fmt.Errorf("host %q already exists", name)
	}
	if err := m.append(name, address, false); err != nil {
		return err
	}
	e := m.entries[len(m.entries)-1]
	// Run may still be starting; give it a moment rather than failing the UI.
	var err error
	for i := 0; i < 20; i++ {
		if err = m.eng.AddSource(e.src); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		m.entries = m.entries[:len(m.entries)-1]
		return err
	}
	return m.saveLocked()
}

func (m *hostManager) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.find(name)
	if e == nil {
		return fmt.Errorf("no host %q", name)
	}
	if e.static {
		return fmt.Errorf("host %q is defined in the config file — remove it there", name)
	}
	if err := m.eng.RemoveSource(name); err != nil {
		return err
	}
	for i, x := range m.entries {
		if x == e {
			m.entries = append(m.entries[:i], m.entries[i+1:]...)
			break
		}
	}
	return m.saveLocked()
}

// saveLocked persists the dashboard-added hosts; m.mu held.
func (m *hostManager) saveLocked() error {
	var dyn []hostEntry
	for _, e := range m.entries {
		if !e.static {
			dyn = append(dyn, hostEntry{Name: e.Name, Address: e.Address})
		}
	}
	if len(dyn) == 0 {
		_ = os.Remove(hostsFile)
		return nil
	}
	raw, err := json.MarshalIndent(dyn, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(hostsFile, raw, 0o600)
}
