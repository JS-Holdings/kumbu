// Package level detects a log line's severity at ingest time: a JSON line's
// level/lvl/severity field when the line is structured, else the first
// severity keyword. Pure function, stamped once per line by the engine —
// searchable as the `level` label. Full structured-field filters stay v0.3;
// this is just the severity slice, pulled forward.
package level

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Levels is the closed set of normalized values, most severe first.
var Levels = []string{"fatal", "error", "warn", "info", "debug", "trace"}

// scanCap bounds the keyword scan; severity markers live at the front of a
// line, and message size is unbounded.
const scanCap = 256

var keyword = regexp.MustCompile(`(?i)\b(FATAL|CRIT(?:ICAL)?|PANIC|ERROR|ERR|WARN(?:ING)?|INFO|NOTICE|DEBUG|TRACE)\b`)

// Detect returns the normalized level of msg, or "" when none is found.
func Detect(msg string) string {
	s := strings.TrimSpace(msg)
	if strings.HasPrefix(s, "{") {
		if lvl := fromJSON(s); lvl != "" {
			return lvl
		}
	}
	if len(s) > scanCap {
		s = s[:scanCap]
	}
	return normalize(keyword.FindString(s))
}

func fromJSON(s string) string {
	var obj map[string]any
	if json.Unmarshal([]byte(s), &obj) != nil {
		return ""
	}
	for _, k := range []string{"level", "lvl", "severity"} {
		if v, ok := obj[k].(string); ok {
			return normalize(v)
		}
	}
	return ""
}

func normalize(s string) string {
	switch strings.ToLower(s) {
	case "fatal", "crit", "critical", "panic":
		return "fatal"
	case "error", "err":
		return "error"
	case "warn", "warning":
		return "warn"
	case "info", "notice":
		return "info"
	case "debug":
		return "debug"
	case "trace":
		return "trace"
	}
	return ""
}
