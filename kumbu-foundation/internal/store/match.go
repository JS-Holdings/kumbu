package store

import (
	"regexp"
	"strings"

	"github.com/js-holdings/kumbu/internal/query"
)

// Matcher is a compiled in-memory predicate over one LogEvent. It is how the
// query AST is applied outside a database: the live-tail hub (QUERY.md
// section 10) and the memory backend both evaluate events with it. Time range,
// cursor and limit are intentionally not part of the predicate — they are
// paging/history concerns the caller owns.
type Matcher func(LogEvent) bool

// CompileMatcher lowers the selectors and line filters of q to a predicate.
// Label "level" is not evaluable here (needs structured parsing) and returns
// ErrUnsupported, mirroring backend capability honesty.
func CompileMatcher(q query.Query) (Matcher, error) {
	var preds []Matcher
	for _, m := range q.Selectors {
		field, err := fieldGetter(m.Label)
		if err != nil {
			return nil, err
		}
		switch m.Op {
		case query.OpEq:
			v := m.Value
			preds = append(preds, func(e LogEvent) bool { return field(e) == v })
		case query.OpNeq:
			v := m.Value
			preds = append(preds, func(e LogEvent) bool { return field(e) != v })
		case query.OpRe, query.OpNre:
			re, err := regexp.Compile(m.Value)
			if err != nil {
				return nil, err
			}
			neg := m.Op == query.OpNre
			preds = append(preds, func(e LogEvent) bool { return re.MatchString(field(e)) != neg })
		}
	}
	for _, lf := range q.Lines {
		switch lf.Op {
		case query.LineContains, query.LineNotContains:
			needle := strings.ToLower(lf.Text)
			neg := lf.Op == query.LineNotContains
			preds = append(preds, func(e LogEvent) bool {
				return strings.Contains(strings.ToLower(e.Message), needle) != neg
			})
		case query.LineRegex, query.LineNotRegex:
			re, err := regexp.Compile(lf.Text)
			if err != nil {
				return nil, err
			}
			neg := lf.Op == query.LineNotRegex
			preds = append(preds, func(e LogEvent) bool { return re.MatchString(e.Message) != neg })
		}
	}
	for _, ff := range q.Fields {
		ff := ff
		preds = append(preds, func(e LogEvent) bool { return matchField(e.Fields, ff) })
	}
	return func(e LogEvent) bool {
		for _, p := range preds {
			if !p(e) {
				return false
			}
		}
		return true
	}, nil
}

// matchField applies one structured filter. Semantics shared by every
// backend: a missing field never matches; numeric ops only match JSON
// numbers; string ops only match JSON strings.
func matchField(fields map[string]any, f query.FieldFilter) bool {
	v, ok := fields[f.Key]
	if !ok {
		return false
	}
	if f.IsNum {
		n, ok := v.(float64) // encoding/json numbers
		if !ok {
			return false
		}
		switch f.Op {
		case query.FieldEq:
			return n == f.Num
		case query.FieldNeq:
			return n != f.Num
		case query.FieldGt:
			return n > f.Num
		case query.FieldGte:
			return n >= f.Num
		case query.FieldLt:
			return n < f.Num
		case query.FieldLte:
			return n <= f.Num
		}
		return false
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	switch f.Op {
	case query.FieldEq:
		return s == f.Value
	case query.FieldNeq:
		return s != f.Value
	}
	return false
}

func fieldGetter(l query.Label) (func(LogEvent) string, error) {
	switch l {
	case query.LabelApp:
		return func(e LogEvent) string { return e.App }, nil
	case query.LabelHost:
		return func(e LogEvent) string { return e.Host }, nil
	case query.LabelInstance:
		return func(e LogEvent) string { return e.Instance }, nil
	case query.LabelService:
		return func(e LogEvent) string { return e.Service }, nil
	case query.LabelStream:
		return func(e LogEvent) string { return e.Stream.String() }, nil
	case query.LabelLevel:
		return func(e LogEvent) string { return e.Level }, nil
	default:
		return nil, ErrUnsupported
	}
}
