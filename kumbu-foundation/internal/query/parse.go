package query

import (
	"fmt"
	"strings"
	"unicode"
)

// ParseError carries a byte offset so a UI can point at the problem.
type ParseError struct {
	Msg string
	Pos int
}

func (e *ParseError) Error() string { return fmt.Sprintf("%s (at %d)", e.Msg, e.Pos) }

// Parse turns a kq string into a Query (selectors + line filters only; time
// range, order, limit and cursor are set by the caller). Rules:
//
//	{app="x", stream="stderr"} |= "foo" != "bar"   → selector + pipeline
//	|= "foo"                                        → pipeline only
//	connection refused                             → bare text → one contains
//	"connection refused"                           → quoted bare → phrase contains
//	(empty)                                        → match everything
func Parse(s string) (Query, error) {
	p := &parser{src: s}
	p.skipSpace()
	var q Query

	if p.eof() {
		return q, nil
	}

	switch {
	case p.peek() == '{':
		sel, err := p.selectors()
		if err != nil {
			return q, err
		}
		q.Selectors = sel
	case p.startsLineOp():
		// pipeline only; no selector
	default:
		// bare text: the entire remaining input is a contains phrase.
		rest := strings.TrimSpace(p.src[p.pos:])
		if u, ok := tryUnquote(rest); ok {
			rest = u
		}
		if rest != "" {
			q.Lines = []LineFilter{{Op: LineContains, Text: rest}}
		}
		return q, nil
	}

	if err := p.pipeline(&q); err != nil {
		return q, err
	}
	return q, nil
}

type parser struct {
	src string
	pos int
}

func (p *parser) eof() bool  { return p.pos >= len(p.src) }
func (p *parser) peek() byte { return p.src[p.pos] }

func (p *parser) skipSpace() {
	for !p.eof() && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t') {
		p.pos++
	}
}

func (p *parser) errf(pos int, f string, a ...any) error {
	return &ParseError{Msg: fmt.Sprintf(f, a...), Pos: pos}
}

// startsLineOp reports whether the cursor is at a pipeline stage: a line
// filter, or a bare '|' opening a field stage. '|' is reserved by the
// language, so bare text can never start with it.
func (p *parser) startsLineOp() bool {
	return p.hasPrefix("|") || p.hasPrefix("!=") || p.hasPrefix("!~")
}

func (p *parser) hasPrefix(s string) bool {
	return strings.HasPrefix(p.src[p.pos:], s)
}

// selectors parses `{ label op "value" (, ...)* }`.
func (p *parser) selectors() ([]Matcher, error) {
	if p.peek() != '{' {
		return nil, p.errf(p.pos, "expected '{'")
	}
	p.pos++ // consume {
	var ms []Matcher
	for {
		p.skipSpace()
		if p.eof() {
			return nil, p.errf(p.pos, "unterminated selector, missing '}'")
		}
		if p.peek() == '}' {
			p.pos++
			return ms, nil
		}
		m, err := p.matcher()
		if err != nil {
			return nil, err
		}
		ms = append(ms, m)
		p.skipSpace()
		if p.eof() {
			return nil, p.errf(p.pos, "unterminated selector, missing '}'")
		}
		switch p.peek() {
		case ',':
			p.pos++
		case '}':
			p.pos++
			return ms, nil
		default:
			return nil, p.errf(p.pos, "expected ',' or '}'")
		}
	}
}

func (p *parser) matcher() (Matcher, error) {
	start := p.pos
	name := p.ident()
	if name == "" {
		return Matcher{}, p.errf(start, "expected a label name")
	}
	lbl, ok := ParseLabel(name)
	if !ok {
		return Matcher{}, p.errf(start, "unknown label %q", name)
	}
	p.skipSpace()
	op, err := p.matchOp()
	if err != nil {
		return Matcher{}, err
	}
	p.skipSpace()
	val, err := p.quoted()
	if err != nil {
		return Matcher{}, err
	}
	return Matcher{Label: lbl, Op: op, Value: val}, nil
}

func (p *parser) matchOp() (MatchOp, error) {
	switch {
	case p.hasPrefix("=~"):
		p.pos += 2
		return OpRe, nil
	case p.hasPrefix("!~"):
		p.pos += 2
		return OpNre, nil
	case p.hasPrefix("!="):
		p.pos += 2
		return OpNeq, nil
	case p.hasPrefix("="):
		p.pos++
		return OpEq, nil
	}
	return 0, p.errf(p.pos, "expected one of = != =~ !~")
}

// pipeline parses line filters (`|= "x"`) and field stages (`| key op value`,
// `| json`) to end of input, appending onto q.
func (p *parser) pipeline(q *Query) error {
	for {
		p.skipSpace()
		if p.eof() {
			return nil
		}
		var op LineOp
		switch {
		case p.hasPrefix("|="):
			op = LineContains
		case p.hasPrefix("|~"):
			op = LineRegex
		case p.hasPrefix("!~"):
			op = LineNotRegex
		case p.hasPrefix("!="):
			op = LineNotContains
		case p.hasPrefix("|"): // bare pipe → structured field stage (v0.3)
			p.pos++
			if err := p.fieldStage(q); err != nil {
				return err
			}
			continue
		default:
			return p.errf(p.pos, "expected a line filter (|= != |~ !~) or field stage (| key op value)")
		}
		p.pos += 2
		p.skipSpace()
		val, err := p.quoted()
		if err != nil {
			return err
		}
		q.Lines = append(q.Lines, LineFilter{Op: op, Text: val})
	}
}

// fieldStage parses what follows a bare `|`:
//
//	json                    → no-op (fields are parsed at ingest; kept for
//	                          LogQL familiarity)
//	level="error"           → sugar for the indexed level LABEL
//	key="value" | key!=…    → string field filter
//	key>n >=n <n <=n        → numeric field filter
func (p *parser) fieldStage(q *Query) error {
	p.skipSpace()
	start := p.pos
	key := p.ident()
	if key == "" {
		return p.errf(start, "expected a field name after '|'")
	}
	p.skipSpace()
	if key == "json" && (p.eof() || p.peek() == '|' || p.peek() == '!') {
		return nil // parser stage marker; ingest already parsed the JSON
	}
	opStart := p.pos
	var op FieldOp
	switch {
	case p.hasPrefix(">="):
		op, p.pos = FieldGte, p.pos+2
	case p.hasPrefix("<="):
		op, p.pos = FieldLte, p.pos+2
	case p.hasPrefix("!="):
		op, p.pos = FieldNeq, p.pos+2
	case p.hasPrefix(">"):
		op, p.pos = FieldGt, p.pos+1
	case p.hasPrefix("<"):
		op, p.pos = FieldLt, p.pos+1
	case p.hasPrefix("="):
		op, p.pos = FieldEq, p.pos+1
	default:
		return p.errf(opStart, "expected one of = != > >= < <= after field %q", key)
	}
	p.skipSpace()

	// level is an indexed label; `| level="error"` is sugar for it.
	if key == "level" {
		if op != FieldEq && op != FieldNeq {
			return p.errf(opStart, "level supports only = and !=")
		}
		val, err := p.quoted()
		if err != nil {
			return err
		}
		mop := OpEq
		if op == FieldNeq {
			mop = OpNeq
		}
		q.Selectors = append(q.Selectors, Matcher{Label: LabelLevel, Op: mop, Value: val})
		return nil
	}

	f := FieldFilter{Key: key, Op: op}
	if !p.eof() && p.peek() == '"' {
		if op != FieldEq && op != FieldNeq {
			return p.errf(p.pos, "comparison operators need a number, not a string")
		}
		val, err := p.quoted()
		if err != nil {
			return err
		}
		f.Value = val
	} else {
		num, err := p.number()
		if err != nil {
			return err
		}
		f.Num, f.IsNum = num, true
	}
	q.Fields = append(q.Fields, f)
	return nil
}

// number reads a float literal (optional sign, digits, optional fraction).
func (p *parser) number() (float64, error) {
	start := p.pos
	if !p.eof() && (p.peek() == '-' || p.peek() == '+') {
		p.pos++
	}
	for !p.eof() {
		c := p.peek()
		if (c >= '0' && c <= '9') || c == '.' {
			p.pos++
			continue
		}
		break
	}
	if p.pos == start {
		return 0, p.errf(start, "expected a number or quoted string")
	}
	var f float64
	if _, err := fmt.Sscanf(p.src[start:p.pos], "%g", &f); err != nil {
		return 0, p.errf(start, "bad number %q", p.src[start:p.pos])
	}
	return f, nil
}

func (p *parser) ident() string {
	start := p.pos
	for !p.eof() {
		c := rune(p.src[p.pos])
		if unicode.IsLetter(c) || unicode.IsDigit(c) || c == '_' {
			p.pos++
			continue
		}
		break
	}
	return p.src[start:p.pos]
}

// quoted reads a double-quoted string with \" and \\ escapes.
func (p *parser) quoted() (string, error) {
	if p.eof() || p.peek() != '"' {
		return "", p.errf(p.pos, "expected a quoted \"value\"")
	}
	start := p.pos
	p.pos++ // opening quote
	var b strings.Builder
	for !p.eof() {
		c := p.src[p.pos]
		switch c {
		case '\\':
			if p.pos+1 >= len(p.src) {
				return "", p.errf(p.pos, "dangling escape in string")
			}
			b.WriteByte(p.src[p.pos+1])
			p.pos += 2
		case '"':
			p.pos++ // closing quote
			return b.String(), nil
		default:
			b.WriteByte(c)
			p.pos++
		}
	}
	return "", p.errf(start, "unterminated string")
}

// tryUnquote unwraps a fully double-quoted bare string.
func tryUnquote(s string) (string, bool) {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		inner := s[1 : len(s)-1]
		inner = strings.ReplaceAll(inner, `\"`, `"`)
		inner = strings.ReplaceAll(inner, `\\`, `\`)
		return inner, true
	}
	return "", false
}
