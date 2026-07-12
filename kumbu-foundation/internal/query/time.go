package query

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ParseTime parses a since/until value relative to now. Accepts:
//
//	relative:  "15m", "2h", "3d", "1w"  and Grafana "now", "now-1h", "now-30m"
//	absolute:  unix millis, RFC3339, "2006-01-02", "2006-01-02 15:04",
//	           and the HTML datetime-local shape "2006-01-02T15:04"
//
// An empty string returns the zero time (meaning "unbounded").
func ParseTime(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if s == "now" {
		return now, nil
	}
	if rest, ok := strings.CutPrefix(s, "now-"); ok {
		d, err := parseDur(rest)
		if err != nil {
			return time.Time{}, err
		}
		return now.Add(-d), nil
	}
	// Bare relative duration → now minus that duration.
	if d, err := parseDur(s); err == nil {
		return now.Add(-d), nil
	}
	// Absolute: all-digit → unix millis.
	if isAllDigits(s) {
		ms, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return time.Time{}, err
		}
		return time.UnixMilli(ms).UTC(), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02 15:04",
		"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q", s)
}

// ParseRange builds a TimeRange from since/until strings.
func ParseRange(since, until string, now time.Time) (TimeRange, error) {
	from, err := ParseTime(since, now)
	if err != nil {
		return TimeRange{}, fmt.Errorf("since: %w", err)
	}
	to, err := ParseTime(until, now)
	if err != nil {
		return TimeRange{}, fmt.Errorf("until: %w", err)
	}
	return TimeRange{From: from, To: to}, nil
}

// parseDur extends time.ParseDuration with day (d) and week (w) units.
func parseDur(s string) (time.Duration, error) {
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	last := s[len(s)-1]
	if last == 'd' || last == 'w' {
		n, err := strconv.ParseFloat(s[:len(s)-1], 64)
		if err != nil {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		unit := 24 * time.Hour
		if last == 'w' {
			unit = 7 * 24 * time.Hour
		}
		return time.Duration(n * float64(unit)), nil
	}
	return time.ParseDuration(s)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
