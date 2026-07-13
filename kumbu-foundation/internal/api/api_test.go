package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/js-holdings/kumbu/internal/hub"
	"github.com/js-holdings/kumbu/internal/store"
	"github.com/js-holdings/kumbu/internal/store/memory"
)

func seed(t *testing.T, be store.Backend) {
	t.Helper()
	base := time.Date(2026, 7, 12, 10, 0, 0, 0, time.UTC)
	err := be.WriteBatch(context.Background(), []store.LogEvent{
		{Time: base, Host: "web-1", App: "shop-api", Instance: "aaa", Name: "shop-api-1", Message: "listening"},
		{Time: base.Add(time.Second), Host: "web-1", App: "shop-api", Instance: "bbb", Name: "shop-api-2", Stream: store.StreamStderr, Message: "boom"},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func getJSON(t *testing.T, srv *httptest.Server, path string) map[string]any {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %s", path, resp.Status)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestHealthHostsLabelsValues(t *testing.T) {
	be := memory.New()
	seed(t, be)
	h := hub.New()
	srv := httptest.NewServer(New(be, WithHub(h), WithHosts([]HostInfo{{Name: "local"}}), WithVersion("test")))
	defer srv.Close()

	health := getJSON(t, srv, "/api/health")
	if health["ok"] != true || health["version"] != "test" {
		t.Fatalf("health: %v", health)
	}
	if _, ok := health["sources"]; !ok {
		t.Fatalf("health should list sources: %v", health)
	}

	hosts := getJSON(t, srv, "/api/hosts")
	if len(hosts["hosts"].([]any)) != 1 {
		t.Fatalf("hosts: %v", hosts)
	}

	labels := getJSON(t, srv, "/api/query/labels")
	if !strings.Contains(strings.Join(toStrings(labels["labels"]), ","), "app") {
		t.Fatalf("labels: %v", labels)
	}

	vals := getJSON(t, srv, "/api/query/values?label=app&q=shop")
	if got := toStrings(vals["values"]); len(got) != 1 || got[0] != "shop-api" {
		t.Fatalf("values: %v", vals)
	}
	vals = getJSON(t, srv, "/api/query/values?label=app&q=zzz")
	if got := toStrings(vals["values"]); len(got) != 0 {
		t.Fatalf("prefix filter failed: %v", got)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestStreamSSE(t *testing.T) {
	be := memory.New()
	h := hub.New()
	srv := httptest.NewServer(New(be, WithHub(h)))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL + `/api/stream?query=` + `%7Bapp%3D%22shop-api%22%7D`) // {app="shop-api"}
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}

	// Publish once the subscriber is registered.
	deadline := time.After(5 * time.Second)
	for h.Subscribers() == 0 {
		select {
		case <-deadline:
			t.Fatal("subscriber never registered")
		case <-time.After(5 * time.Millisecond):
		}
	}
	h.Publish(store.LogEvent{Time: time.Now(), App: "other", Message: "filtered out"})
	h.Publish(store.LogEvent{Time: time.Now(), App: "shop-api", Instance: "aaa", Message: "live line"})

	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatal(err)
		}
		if ev["message"] != "live line" || ev["app"] != "shop-api" {
			t.Fatalf("wrong event (filter leak?): %v", ev)
		}
		return // got the one matching event
	}
	t.Fatal("no SSE event received")
}

func TestStreamRejectsBadQueryAndMissingHub(t *testing.T) {
	be := memory.New()
	srvNoHub := httptest.NewServer(New(be))
	defer srvNoHub.Close()
	resp, _ := srvNoHub.Client().Get(srvNoHub.URL + "/api/stream")
	if resp.StatusCode != 501 {
		t.Fatalf("no hub: want 501, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	srv := httptest.NewServer(New(be, WithHub(hub.New())))
	defer srv.Close()
	resp, _ = srv.Client().Get(srv.URL + `/api/stream?query=%7Bapp%3D`) // {app=
	if resp.StatusCode != 422 {
		t.Fatalf("bad query: want 422, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestHistogramEndpoint(t *testing.T) {
	be := memory.New()
	seed(t, be)
	srv := httptest.NewServer(New(be))
	defer srv.Close()

	d := getJSON(t, srv, "/api/logs/histogram?buckets=24&since=2026-07-01&until=2026-07-13")
	var total float64
	for _, b := range d["buckets"].([]any) {
		total += b.(map[string]any)["count"].(float64)
	}
	if total != 2 {
		t.Fatalf("histogram total want 2, got %v (%v)", total, d)
	}
	if d["bucket_ms"].(float64) <= 0 {
		t.Fatalf("bucket_ms missing: %v", d)
	}
}

func TestDatetimeLocalRange(t *testing.T) {
	be := memory.New()
	seed(t, be)
	srv := httptest.NewServer(New(be))
	defer srv.Close()
	// the HTML datetime-local shape must be accepted by since/until;
	// until is exclusive, so the 10:00:01 row falls out.
	d := getJSON(t, srv, "/api/logs?since=2026-07-12T09%3A00&until=2026-07-12T10%3A00%3A01&limit=10")
	if logs := d["logs"].([]any); len(logs) != 1 {
		t.Fatalf("datetime-local range want 1 row, got %d", len(logs))
	}
}
