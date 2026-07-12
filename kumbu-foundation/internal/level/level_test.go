package level

import "testing"

func TestDetect(t *testing.T) {
	cases := map[string]string{
		"2026-07-12 18:54:14 UTC [73] FATAL:  terminating connection": "fatal",
		"ERROR: something broke":                     "error",
		"[err] dial tcp refused":                     "error",
		"WARNING: deprecated flag":                   "warn",
		"level=warn msg=slow query":                  "warn",
		"INFO  starting server":                      "info",
		"LOG:  checkpoint complete":                  "",
		"just a plain line":                          "",
		`{"level":"error","msg":"boom"}`:             "error",
		`{"severity":"WARNING","msg":"x"}`:           "warn",
		`{"lvl":"debug"}`:                            "debug",
		`{"msg":"no level field but ERROR keyword"}`: "error", // falls through to scan
		"errors were encountered":                    "",      // no word boundary match on ERRORS? see below
	}
	for msg, want := range cases {
		if got := Detect(msg); got != want {
			t.Errorf("Detect(%q) = %q, want %q", msg, got, want)
		}
	}
}
