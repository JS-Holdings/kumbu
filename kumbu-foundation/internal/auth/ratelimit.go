package auth

import (
	"fmt"
	"sync"
	"time"
)

// limiter is the brute-force guard (AUTH.md section 11): after a handful of
// failures a key (account or IP) locks with exponential backoff. In-memory —
// a restart clears it, which is acceptable for a lockout, not a credential.
type limiter struct {
	mu    sync.Mutex
	fails map[string]*failState
	now   func() time.Time
}

type failState struct {
	n           int
	lockedUntil time.Time
	last        time.Time
}

const (
	limitFreeFails = 5                // failures before the first lockout
	limitBase      = 30 * time.Second // first lockout; doubles per failure after
	limitMax       = 15 * time.Minute
	limitStale     = time.Hour // idle entries forgotten
)

func newLimiter() *limiter { return &limiter{fails: map[string]*failState{}, now: time.Now} }

// check errors while key is locked out.
func (l *limiter) check(key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.fails[key]
	if f == nil {
		return nil
	}
	if l.now().Sub(f.last) > limitStale {
		delete(l.fails, key)
		return nil
	}
	if l.now().Before(f.lockedUntil) {
		return fmt.Errorf("too many failed attempts — locked for %s",
			f.lockedUntil.Sub(l.now()).Round(time.Second))
	}
	return nil
}

// fail records a failure, locking the key once past the free allowance.
func (l *limiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.fails[key]
	if f == nil || l.now().Sub(f.last) > limitStale {
		f = &failState{}
		l.fails[key] = f
	}
	f.n++
	f.last = l.now()
	if over := f.n - limitFreeFails; over >= 0 {
		d := limitBase << over
		if d > limitMax || d <= 0 {
			d = limitMax
		}
		f.lockedUntil = l.now().Add(d)
	}
	// Opportunistic prune so the map stays bounded.
	if len(l.fails) > 10000 {
		for k, s := range l.fails {
			if l.now().Sub(s.last) > limitStale {
				delete(l.fails, k)
			}
		}
	}
}

// ok clears a key after a successful login.
func (l *limiter) ok(key string) {
	l.mu.Lock()
	delete(l.fails, key)
	l.mu.Unlock()
}
