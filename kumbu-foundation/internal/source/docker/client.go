package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// apiClient is a deliberately small Docker Engine API client: the four
// endpoints kumbu needs (_ping, events, containers/json, logs), over the local
// unix socket or plain tcp, pure stdlib. The official SDK (with ssh:// via
// connhelper and TLS) arrives with multi-host support in v0.2; v0.1 keeps the
// zero-dependency build (DESIGN.md section 5.1).
type apiClient struct {
	http *http.Client
}

const defaultSocket = "/var/run/docker.sock"

// newClient dials address: "" (local socket / $DOCKER_HOST), unix://path, or
// tcp://host:port (plaintext; for TLS or ssh use v0.2).
func newClient(address string) (*apiClient, error) {
	if address == "" {
		if env := os.Getenv("DOCKER_HOST"); env != "" {
			address = env
		} else {
			address = "unix://" + defaultSocket
		}
	}
	tr := &http.Transport{}
	switch {
	case strings.HasPrefix(address, "unix://"):
		path := strings.TrimPrefix(address, "unix://")
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
	case strings.HasPrefix(address, "tcp://"):
		host := strings.TrimPrefix(address, "tcp://")
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", host)
		}
	case strings.HasPrefix(address, "ssh://"):
		args, err := sshArgs(address)
		if err != nil {
			return nil, err
		}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return startExecConn(ctx, "ssh", args...)
		}
		// dial-stdio keeps one subprocess per connection; cap idle reuse so
		// stale ssh sessions don't pile up.
		tr.MaxIdleConnsPerHost = 2
	default:
		return nil, fmt.Errorf("docker: unsupported address %q (supported: \"\", unix://, tcp://, ssh://user@host[:port])", address)
	}
	// No overall client timeout: events and logs are intentionally endless
	// streams. Response header timeout catches a dead daemon.
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &apiClient{http: &http.Client{Transport: tr}}, nil
}

// get issues a GET and fails on non-2xx with the daemon's message.
func (c *apiClient) get(ctx context.Context, path string, q url.Values) (io.ReadCloser, error) {
	u := "http://docker" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		var e struct {
			Message string `json:"message"`
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = json.Unmarshal(body, &e)
		if e.Message == "" {
			e.Message = strings.TrimSpace(string(body))
		}
		return nil, fmt.Errorf("docker: %s: %s (%s)", path, e.Message, resp.Status)
	}
	return resp.Body, nil
}

func (c *apiClient) getJSON(ctx context.Context, path string, q url.Values, v any) error {
	body, err := c.get(ctx, path, q)
	if err != nil {
		return err
	}
	defer body.Close()
	return json.NewDecoder(body).Decode(v)
}

func (c *apiClient) ping(ctx context.Context) error {
	body, err := c.get(ctx, "/_ping", nil)
	if err != nil {
		return err
	}
	body.Close()
	return nil
}

// containerSummary is the slice of /containers/json kumbu reads.
type containerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	Labels map[string]string `json:"Labels"`
}

func (c *apiClient) listContainers(ctx context.Context) ([]containerSummary, error) {
	var out []containerSummary
	err := c.getJSON(ctx, "/containers/json", nil, &out)
	return out, err
}

// containerInspect is the slice of /containers/{id}/json kumbu reads.
type containerInspect struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Config struct {
		Tty    bool              `json:"Tty"`
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

func (c *apiClient) inspect(ctx context.Context, id string) (containerInspect, error) {
	var out containerInspect
	err := c.getJSON(ctx, "/containers/"+id+"/json", nil, &out)
	return out, err
}

// logs follows a container's output with timestamps, from since (zero = from
// the beginning). The stream is multiplexed unless the container has a TTY.
func (c *apiClient) logs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	q := url.Values{
		"follow":     {"1"},
		"stdout":     {"1"},
		"stderr":     {"1"},
		"timestamps": {"1"},
	}
	if !since.IsZero() {
		q.Set("since", fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()))
	}
	return c.get(ctx, "/containers/"+id+"/logs", q)
}

// statsJSON is the slice of /containers/{id}/stats kumbu reads. With
// stream=false the daemon samples twice (~1s apart) so precpu is populated
// and a CPU delta is computable from one call.
type statsJSON struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     int    `json:"online_cpus"`
	} `json:"cpu_stats"`
	PreCPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
	} `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64 `json:"usage"`
		Limit uint64 `json:"limit"`
		Stats struct {
			InactiveFile uint64 `json:"inactive_file"`
		} `json:"stats"`
	} `json:"memory_stats"`
}

func (c *apiClient) stats(ctx context.Context, id string) (statsJSON, error) {
	var out statsJSON
	err := c.getJSON(ctx, "/containers/"+id+"/stats", url.Values{"stream": {"false"}}, &out)
	return out, err
}

// cpuPercent is the `docker stats` formula: container delta over system delta,
// scaled by online CPUs.
func cpuPercent(s statsJSON) float64 {
	cpuDelta := float64(s.CPUStats.CPUUsage.TotalUsage) - float64(s.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(s.CPUStats.SystemCPUUsage) - float64(s.PreCPUStats.SystemCPUUsage)
	if cpuDelta <= 0 || sysDelta <= 0 {
		return 0
	}
	cpus := s.CPUStats.OnlineCPUs
	if cpus == 0 {
		cpus = 1
	}
	return cpuDelta / sysDelta * float64(cpus) * 100
}

// memUsage subtracts the page cache (inactive_file), matching `docker stats`.
func memUsage(s statsJSON) (used, limit uint64) {
	used = s.MemoryStats.Usage
	if s.MemoryStats.Stats.InactiveFile < used {
		used -= s.MemoryStats.Stats.InactiveFile
	}
	return used, s.MemoryStats.Limit
}

// event is the slice of /events kumbu reads.
type event struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID string `json:"ID"`
	} `json:"Actor"`
}

// events streams container start events. The returned closer aborts the
// stream.
func (c *apiClient) events(ctx context.Context) (io.ReadCloser, error) {
	filters, _ := json.Marshal(map[string][]string{
		"type":  {"container"},
		"event": {"start"},
	})
	return c.get(ctx, "/events", url.Values{"filters": {string(filters)}})
}
