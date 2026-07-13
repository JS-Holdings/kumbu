// Package query defines the kumbu query language (kq): a LogQL-shaped, backend
// -agnostic AST plus a parser. The AST is the portable contract every storage
// backend compiles to its own dialect (see STORAGE.md §7). This package imports
// nothing outside the standard library.
package query

import "time"

// Label is an indexed dimension usable in a stream selector {label=...}.
type Label uint8

const (
	LabelApp Label = iota
	LabelHost
	LabelInstance
	LabelService
	LabelStream
	LabelLevel
)

var labelNames = [...]string{"app", "host", "instance", "service", "stream", "level"}

func (l Label) String() string { return labelNames[l] }

// ParseLabel resolves a label name; ok is false for unknown labels.
func ParseLabel(s string) (Label, bool) {
	for i, n := range labelNames {
		if n == s {
			return Label(i), true
		}
	}
	return 0, false
}

// MatchOp is a label matcher operator.
type MatchOp uint8

const (
	OpEq  MatchOp = iota // =
	OpNeq                // !=
	OpRe                 // =~ (regex)
	OpNre                // !~ (regex, negated)
)

// Matcher is one label constraint inside a selector.
type Matcher struct {
	Label Label
	Op    MatchOp
	Value string
}

// LineOp is a pipeline line-filter operator applied to the message.
type LineOp uint8

const (
	LineContains    LineOp = iota // |=
	LineNotContains               // != (in pipeline position)
	LineRegex                     // |~
	LineNotRegex                  // !~
)

// LineFilter is one pipeline stage.
type LineFilter struct {
	Op   LineOp
	Text string
}

// FieldOp is a structured-field filter operator (v0.3 pipeline stages).
type FieldOp uint8

const (
	FieldEq  FieldOp = iota // | key="value"
	FieldNeq                // | key!="value"
	FieldGt                 // | key>n
	FieldGte                // | key>=n
	FieldLt                 // | key<n
	FieldLte                // | key<=n
)

// FieldFilter matches a parsed JSON field. String ops compare Value; numeric
// ops compare Num and only match fields that are JSON numbers. A missing
// field never matches — != included (strict, so results can't silently
// include unstructured lines).
type FieldFilter struct {
	Key   string
	Op    FieldOp
	Value string
	Num   float64
	IsNum bool
}

// Order controls result direction. Desc (newest first) is the default.
type Order uint8

const (
	Desc Order = iota
	Asc
)

// Cursor is a keyset pagination position. Rows strictly beyond (TS,ID) in the
// query's Order are returned. Never OFFSET.
type Cursor struct {
	TS time.Time
	ID int64
}

// TimeRange bounds results. A zero From or To means unbounded on that side.
// From is inclusive, To is exclusive.
type TimeRange struct {
	From, To time.Time
}

// Query is the parsed, backend-agnostic representation of a kq string plus the
// out-of-language controls (time range, order, limit, cursor).
type Query struct {
	Selectors []Matcher
	Lines     []LineFilter
	Fields    []FieldFilter
	Range     TimeRange
	Order     Order
	Limit     int
	Cursor    *Cursor
}

// DefaultLimit is applied by backends when Limit <= 0.
const DefaultLimit = 500
