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

	lines, err := p.pipeline()
	if err != nil {
		return q, err
	}
	q.Lines = append(q.Lines, lines...)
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

// startsLineOp reports whether the cursor is at a pipeline operator.
func (p *parser) startsLineOp() bool {
	return p.hasPrefix("|=") || p.hasPrefix("|~") || p.hasPrefix("!=") || p.hasPrefix("!~")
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

// pipeline parses zero or more `op "value"` line filters to end of input.
func (p *parser) pipeline() ([]LineFilter, error) {
	var lines []LineFilter
	for {
		p.skipSpace()
		if p.eof() {
			return lines, nil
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
		default:
			return nil, p.errf(p.pos, "expected a line filter (|= != |~ !~)")
		}
		p.pos += 2
		p.skipSpace()
		val, err := p.quoted()
		if err != nil {
			return nil, err
		}
		lines = append(lines, LineFilter{Op: op, Text: val})
	}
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
