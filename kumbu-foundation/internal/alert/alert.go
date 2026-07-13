// Package alert evaluates saved queries on their interval and fires webhooks
// (DESIGN.md v0.5). Each rule is a tumbling window: every Interval, count the
// lines matching Query in the last Interval; at or above Threshold, POST the
// webhook. The store's persisted last_fired doubles as restart-safe cooldown.
// Alert queries run unscoped — rules are defined by editors/admins and
// evaluated server-side.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/js-holdings/kumbu/internal/meta"
	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
)

// tick is the evaluation heartbeat; rules with shorter intervals are clamped
// up to it.
const tick = 30 * time.Second

// Payload is what the webhook receives.
type Payload struct {
	Alert     string        `json:"alert"`
	Query     string        `json:"query"`
	Count     int           `json:"count"`    // matching lines in the window (capped at sample size)
	AtLeast   bool          `json:"at_least"` // true when Count hit the sampling cap
	Threshold int           `json:"threshold"`
	WindowSec int           `json:"window_seconds"`
	FiredAt   time.Time     `json:"fired_at"`
	Lines     []PayloadLine `json:"lines"` // up to 5 examples, newest first
}

type PayloadLine struct {
	TS      int64  `json:"ts"` // unix millis
	App     string `json:"app"`
	Host    string `json:"host"`
	Level   string `json:"level,omitempty"`
	Message string `json:"message"`
}

// Runner drives the evaluation loop.
type Runner struct {
	m   *meta.Store
	be  store.Backend
	c   *http.Client
	now func() time.Time
}

func NewRunner(m *meta.Store, be store.Backend) *Runner {
	return &Runner{m: m, be: be, c: &http.Client{Timeout: 10 * time.Second}, now: time.Now}
}

// Run blocks until ctx is cancelled.
func (r *Runner) Run(ctx context.Context) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Sweep(ctx)
		}
	}
}

// Sweep evaluates every rule that is due. Exported for tests and for a
// future manual "test this alert" button.
func (r *Runner) Sweep(ctx context.Context) {
	rules, err := r.m.Alerts(ctx)
	if err != nil {
		log.Printf("kumbu: alerts: %v", err)
		return
	}
	for _, a := range rules {
		if !a.Enabled || a.Threshold <= 0 {
			continue
		}
		interval := a.Interval
		if interval < tick {
			interval = tick
		}
		// Cooldown: at most one firing per window, surviving restarts.
		if r.now().Sub(a.LastFired) < interval {
			continue
		}
		r.evaluate(ctx, a, interval)
	}
}

// sampleCap bounds how many rows an evaluation pulls; Count saturates here.
const sampleCap = 1000

func (r *Runner) evaluate(ctx context.Context, a meta.Alert, interval time.Duration) {
	q, err := query.Parse(a.Query)
	if err != nil {
		log.Printf("kumbu: alert %q: bad query: %v", a.Name, err)
		return
	}
	q.Range = query.TimeRange{From: r.now().Add(-interval)}
	q.Limit = sampleCap
	res, err := r.be.Search(ctx, q)
	if err != nil {
		log.Printf("kumbu: alert %q: search: %v", a.Name, err)
		return
	}
	count := len(res.Logs)
	if count < a.Threshold {
		return
	}
	p := Payload{
		Alert: a.Name, Query: a.Query, Count: count, AtLeast: count == sampleCap,
		Threshold: a.Threshold, WindowSec: int(interval.Seconds()), FiredAt: r.now().UTC(),
	}
	for i, e := range res.Logs {
		if i == 5 {
			break
		}
		p.Lines = append(p.Lines, PayloadLine{
			TS: e.Time.UnixMilli(), App: e.App, Host: e.Host, Level: e.Level, Message: e.Message,
		})
	}
	if err := r.m.MarkFired(ctx, a.ID, count); err != nil {
		log.Printf("kumbu: alert %q: mark fired: %v", a.Name, err)
	}
	log.Printf("kumbu: ALERT %q fired: %d lines (threshold %d) in %s", a.Name, count, a.Threshold, interval)
	if a.Webhook == "" {
		return
	}
	body, _ := json.Marshal(p)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.Webhook, bytes.NewReader(body))
	if err != nil {
		log.Printf("kumbu: alert %q: webhook: %v", a.Name, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.c.Do(req)
	if err != nil {
		log.Printf("kumbu: alert %q: webhook: %v", a.Name, err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Printf("kumbu: alert %q: webhook returned %s", a.Name, resp.Status)
	}
}
