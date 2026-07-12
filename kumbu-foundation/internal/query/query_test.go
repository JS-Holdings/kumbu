package query

import (
	"testing"
	"time"
)

func TestParseSelectorsAndPipeline(t *testing.T) {
	q, err := Parse(`{app="shop/api", stream="stderr"} |= "timeout" != "healthz"`)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Selectors) != 2 {
		t.Fatalf("want 2 selectors, got %d", len(q.Selectors))
	}
	if q.Selectors[0] != (Matcher{Label: LabelApp, Op: OpEq, Value: "shop/api"}) {
		t.Errorf("selector[0] = %+v", q.Selectors[0])
	}
	if q.Selectors[1] != (Matcher{Label: LabelStream, Op: OpEq, Value: "stderr"}) {
		t.Errorf("selector[1] = %+v", q.Selectors[1])
	}
	if len(q.Lines) != 2 ||
		q.Lines[0] != (LineFilter{Op: LineContains, Text: "timeout"}) ||
		q.Lines[1] != (LineFilter{Op: LineNotContains, Text: "healthz"}) {
		t.Errorf("lines = %+v", q.Lines)
	}
}

func TestParseRegexAndNeq(t *testing.T) {
	q, err := Parse(`{app=~"web.*", host!="kumbu"} |~ "5\\d\\d"`)
	if err != nil {
		t.Fatal(err)
	}
	if q.Selectors[0] != (Matcher{Label: LabelApp, Op: OpRe, Value: "web.*"}) {
		t.Errorf("selector[0] = %+v", q.Selectors[0])
	}
	if q.Selectors[1] != (Matcher{Label: LabelHost, Op: OpNeq, Value: "kumbu"}) {
		t.Errorf("selector[1] = %+v", q.Selectors[1])
	}
	if q.Lines[0] != (LineFilter{Op: LineRegex, Text: `5\d\d`}) {
		t.Errorf("line = %+v", q.Lines[0])
	}
}

func TestParseBareText(t *testing.T) {
	q, err := Parse(`connection refused`)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Selectors) != 0 || len(q.Lines) != 1 ||
		q.Lines[0] != (LineFilter{Op: LineContains, Text: "connection refused"}) {
		t.Errorf("bare parse = %+v", q)
	}
	q2, _ := Parse(`"connection refused"`)
	if q2.Lines[0].Text != "connection refused" {
		t.Errorf("quoted bare = %+v", q2.Lines[0])
	}
}

func TestParsePipelineOnlyAndEmpty(t *testing.T) {
	q, err := Parse(`|= "panic"`)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Selectors) != 0 || q.Lines[0] != (LineFilter{Op: LineContains, Text: "panic"}) {
		t.Errorf("pipeline-only = %+v", q)
	}
	e, err := Parse(``)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Selectors) != 0 || len(e.Lines) != 0 {
		t.Errorf("empty should match all, got %+v", e)
	}
}

func TestParseErrors(t *testing.T) {
	for _, s := range []string{`{app=}`, `{app="x"`, `{nope="x"}`, `{app "x"}`, `{app="x"} |= foo`} {
		if _, err := Parse(s); err == nil {
			t.Errorf("expected error for %q", s)
		}
	}
}

func TestParseTime(t *testing.T) {
	now := time.Date(2026, 7, 12, 12, 0, 0, 0, time.UTC)
	cases := map[string]time.Time{
		"15m":     now.Add(-15 * time.Minute),
		"2h":      now.Add(-2 * time.Hour),
		"3d":      now.Add(-72 * time.Hour),
		"1w":      now.Add(-7 * 24 * time.Hour),
		"now":     now,
		"now-30m": now.Add(-30 * time.Minute),
	}
	for in, want := range cases {
		got, err := ParseTime(in, now)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if !got.Equal(want) {
			t.Errorf("%q = %v, want %v", in, got, want)
		}
	}
	// absolute
	if got, err := ParseTime("2026-07-12", now); err != nil || got.Year() != 2026 {
		t.Errorf("absolute date failed: %v %v", got, err)
	}
	ms := now.UnixMilli()
	if got, _ := ParseTime(itoa(ms), now); !got.Equal(now) {
		t.Errorf("unix millis = %v, want %v", got, now)
	}
	// empty = zero
	if got, _ := ParseTime("", now); !got.IsZero() {
		t.Errorf("empty should be zero, got %v", got)
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
