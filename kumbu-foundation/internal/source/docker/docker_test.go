package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/js-holdings/kumbu/internal/store"
)

// --- pure units ---

func frame(stream byte, payload string) []byte {
	var hdr [8]byte
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
	return append(hdr[:], payload...)
}

func TestDemuxSplitsStreamsAndPartialFrames(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(frame(1, "2026-07-12T10:00:00.000000001Z hel"))
	buf.Write(frame(2, "2026-07-12T10:00:00.000000002Z oops\n"))
	buf.Write(frame(1, "lo world\n2026-07-12T10:00:01Z second")) // completes line 1, starts an unterminated one

	type got struct {
		s store.Stream
		l string
	}
	var out []got
	if err := demux(&buf, func(s store.Stream, line []byte) {
		out = append(out, got{s, string(line)})
	}); err != nil {
		t.Fatal(err)
	}
	want := []got{
		{store.StreamStderr, "2026-07-12T10:00:00.000000002Z oops"},
		{store.StreamStdout, "2026-07-12T10:00:00.000000001Z hello world"},
		{store.StreamStdout, "2026-07-12T10:00:01Z second"}, // flushed at EOF
	}
	if len(out) != len(want) {
		t.Fatalf("lines: got %d want %d: %v", len(out), len(want), out)
	}
	for i := range want {
		if out[i] != want[i] {
			t.Errorf("line %d: got %+v want %+v", i, out[i], want[i])
		}
	}
}

func TestSplitLine(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	ts, msg := splitLine([]byte("2026-07-12T10:00:00.5Z payment declined\r"), now)
	if msg != "payment declined" {
		t.Fatalf("msg = %q", msg)
	}
	if ts != time.Date(2026, 7, 12, 10, 0, 0, 500000000, time.UTC) {
		t.Fatalf("ts = %v", ts)
	}
	ts, msg = splitLine([]byte("no timestamp here"), now)
	if msg != "no timestamp here" || !ts.Equal(now()) {
		t.Fatalf("fallback: ts=%v msg=%q", ts, msg)
	}
}

// --- fake daemon integration ---

type fakeDaemon struct {
	mu        sync.Mutex
	logs      map[string][]byte // container id → multiplexed stream content
	inspects  map[string]string // container id → container name
	listIDs   []string
	events    chan event
	logsSince map[string]string // records the since param per container
}

func (d *fakeDaemon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		w.WriteHeader(200)
		fl.Flush()
		enc := json.NewEncoder(w)
		for {
			select {
			case ev := <-d.events:
				enc.Encode(ev)
				fl.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		var out []containerSummary
		for _, id := range d.listIDs {
			out = append(out, containerSummary{ID: id, Names: []string{"/" + d.inspects[id]}})
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/containers/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/containers/"), "/")
		id := parts[0]
		switch parts[1] {
		case "json":
			d.mu.Lock()
			name := d.inspects[id]
			d.mu.Unlock()
			var ins containerInspect
			ins.ID = id
			ins.Name = "/" + name
			ins.Config.Image = "img:1"
			json.NewEncoder(w).Encode(ins)
		case "logs":
			d.mu.Lock()
			d.logsSince[id] = r.URL.Query().Get("since")
			content := d.logs[id]
			d.mu.Unlock()
			w.WriteHeader(200)
			w.Write(content)
			w.(http.Flusher).Flush()
			// keep the stream open (follow) until client goes away
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	})
	return mux
}

type cpMap map[string]time.Time

func (m cpMap) Since(host, instance string) (time.Time, bool) {
	t, ok := m[host+"/"+instance]
	return t, ok
}

func TestSourceStreamsResolvesAndReactsToStarts(t *testing.T) {
	d := &fakeDaemon{
		logs: map[string][]byte{
			"c1": append(
				frame(1, "2026-07-12T10:00:01Z listening on :8080\n"),
				frame(2, "2026-07-12T10:00:02Z payment declined\n")...),
			"c2": frame(1, "2026-07-12T10:00:03Z listening on :8080\n"),
		},
		inspects:  map[string]string{"c1": "shop-api-1", "c2": "shop-api-2"},
		listIDs:   []string{"c1"},
		events:    make(chan event, 1),
		logsSince: map[string]string{},
	}
	srv := httptest.NewServer(d.handler())
	defer srv.Close()

	s, err := New("web-1", "tcp://"+strings.TrimPrefix(srv.URL, "http://"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan store.LogEvent, 16)
	done := make(chan struct{})
	go func() { s.Run(ctx, cpMap{}, out); close(done) }()

	collect := func(n int) []store.LogEvent {
		t.Helper()
		var evs []store.LogEvent
		deadline := time.After(5 * time.Second)
		for len(evs) < n {
			select {
			case e := <-out:
				evs = append(evs, e)
			case <-deadline:
				t.Fatalf("timed out with %d/%d events: %v", len(evs), n, evs)
			}
		}
		return evs
	}

	evs := collect(2)
	for _, e := range evs {
		if e.App != "shop-api" || e.Host != "web-1" || e.Instance != "c1" {
			t.Fatalf("bad event: %+v", e)
		}
	}
	if evs[0].Message != "listening on :8080" || evs[0].Stream != store.StreamStdout {
		t.Fatalf("first event: %+v", evs[0])
	}
	if evs[1].Message != "payment declined" || evs[1].Stream != store.StreamStderr {
		t.Fatalf("second event: %+v", evs[1])
	}
	if !evs[0].Time.Equal(time.Date(2026, 7, 12, 10, 0, 1, 0, time.UTC)) {
		t.Fatalf("timestamp: %v", evs[0].Time)
	}

	// A container restart: new instance id via a start event → same app key.
	var ev event
	ev.Type, ev.Action = "container", "start"
	ev.Actor.ID = "c2"
	d.events <- ev
	evs = collect(1)
	if evs[0].Instance != "c2" || evs[0].App != "shop-api" {
		t.Fatalf("continuity across restart broken: %+v", evs[0])
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestSourceResumesFromCheckpoint(t *testing.T) {
	d := &fakeDaemon{
		logs:      map[string][]byte{"c1": frame(1, "2026-07-12T10:00:05Z after checkpoint\n")},
		inspects:  map[string]string{"c1": "api-1"},
		listIDs:   []string{"c1"},
		events:    make(chan event),
		logsSince: map[string]string{},
	}
	srv := httptest.NewServer(d.handler())
	defer srv.Close()

	s, err := New("web-1", "tcp://"+strings.TrimPrefix(srv.URL, "http://"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ck := time.Date(2026, 7, 12, 10, 0, 4, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan store.LogEvent, 4)
	go s.Run(ctx, cpMap{"web-1/c1": ck}, out)

	select {
	case <-out:
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	d.mu.Lock()
	since := d.logsSince["c1"]
	d.mu.Unlock()
	want := fmt.Sprintf("%d.%09d", ck.Unix(), ck.Nanosecond()+1)
	if since != want {
		t.Fatalf("since param = %q, want %q (checkpoint + 1ns)", since, want)
	}
}
