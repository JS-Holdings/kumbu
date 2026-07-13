package clickhouse

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
)

var columns = map[query.Label]string{
	query.LabelApp:      "app",
	query.LabelHost:     "host",
	query.LabelInstance: "instance",
	query.LabelService:  "service",
	query.LabelStream:   "stream",
	query.LabelLevel:    "level",
}

// isToken reports whether s is a single bloom-index token (alnum/underscore)
// so contains can use hasTokenCaseInsensitive; anything else falls back to a
// case-insensitive substring scan — same results, no index assist.
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_':
		default:
			return false
		}
	}
	return true
}

func fieldCmp(op query.FieldOp) string {
	switch op {
	case query.FieldNeq:
		return "<>"
	case query.FieldGt:
		return ">"
	case query.FieldGte:
		return ">="
	case query.FieldLt:
		return "<"
	case query.FieldLte:
		return "<="
	default:
		return "="
	}
}

type compiled struct {
	where []string
	args  []any
	fts   bool
	plan  []string
}

func (b *Backend) compile(q query.Query) (*compiled, error) {
	c := &compiled{}
	for _, m := range q.Selectors {
		col, ok := columns[m.Label]
		if !ok {
			return nil, store.ErrUnsupported
		}
		switch m.Op {
		case query.OpEq:
			c.where = append(c.where, col+" = ?")
		case query.OpNeq:
			c.where = append(c.where, col+" <> ?")
		case query.OpRe:
			c.where = append(c.where, "match("+col+", ?)")
		case query.OpNre:
			c.where = append(c.where, "NOT match("+col+", ?)")
		}
		c.args = append(c.args, m.Value)
	}
	if len(q.Selectors) > 0 {
		c.plan = append(c.plan, "labels")
	}
	if !q.Range.From.IsZero() {
		c.where = append(c.where, "ts >= ?")
		c.args = append(c.args, q.Range.From.UnixNano())
	}
	if !q.Range.To.IsZero() {
		c.where = append(c.where, "ts < ?")
		c.args = append(c.args, q.Range.To.UnixNano())
	}
	if !q.Range.From.IsZero() || !q.Range.To.IsZero() {
		c.plan = append(c.plan, "ts")
	}
	for _, lf := range q.Lines {
		switch lf.Op {
		case query.LineContains, query.LineNotContains:
			expr := "positionCaseInsensitive(message, ?) > 0"
			if isToken(lf.Text) {
				expr = "hasTokenCaseInsensitive(message, ?)"
			}
			if lf.Op == query.LineNotContains {
				expr = "NOT " + expr
			}
			c.where = append(c.where, expr)
			c.args = append(c.args, lf.Text)
			c.fts = true
		case query.LineRegex:
			c.where = append(c.where, "match(message, ?)")
			c.args = append(c.args, lf.Text)
		case query.LineNotRegex:
			c.where = append(c.where, "NOT match(message, ?)")
			c.args = append(c.args, lf.Text)
		}
	}
	if c.fts {
		c.plan = append(c.plan, "token")
	}
	// Structured field filters — JSONType guards keep semantics identical to
	// store.CompileMatcher: missing/wrong-typed fields never match.
	for _, ff := range q.Fields {
		if ff.IsNum {
			c.where = append(c.where,
				"(JSONType(fields, ?) IN ('Int64','UInt64','Double') AND JSONExtractFloat(fields, ?) "+fieldCmp(ff.Op)+" ?)")
			c.args = append(c.args, ff.Key, ff.Key, ff.Num)
		} else {
			c.where = append(c.where,
				"(JSONType(fields, ?) = 'String' AND JSONExtractString(fields, ?) "+fieldCmp(ff.Op)+" ?)")
			c.args = append(c.args, ff.Key, ff.Key, ff.Value)
		}
	}
	if len(q.Fields) > 0 {
		c.plan = append(c.plan, "fields")
	}
	for _, lf := range q.Lines {
		if lf.Op == query.LineRegex || lf.Op == query.LineNotRegex {
			c.plan = append(c.plan, "regex")
			break
		}
	}
	return c, nil
}

func (c *compiled) planTag() string {
	if len(c.plan) == 0 {
		return "latest"
	}
	return strings.Join(c.plan, "+")
}

const selectCols = "id, ts, host, app, service, instance, name, stream, level, fields, message"

func (b *Backend) Search(ctx context.Context, q query.Query) (store.Result, error) {
	start := time.Now()
	c, err := b.compile(q)
	if err != nil {
		return store.Result{}, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = query.DefaultLimit
	}
	dir := "DESC"
	if q.Order == query.Asc {
		dir = "ASC"
	}
	if q.Cursor != nil { // keyset — never OFFSET
		cmp := "<"
		if q.Order == query.Asc {
			cmp = ">"
		}
		c.where = append(c.where, "(ts, id) "+cmp+" (?, ?)")
		c.args = append(c.args, q.Cursor.TS.UnixNano(), q.Cursor.ID)
	}
	sqlText := "SELECT " + selectCols + " FROM logs"
	if len(c.where) > 0 {
		sqlText += " WHERE " + strings.Join(c.where, " AND ")
	}
	sqlText += fmt.Sprintf(" ORDER BY ts %s, id %s LIMIT %d", dir, dir, limit)

	rows, err := b.conn.Query(ctx, sqlText, c.args...)
	if err != nil {
		return store.Result{}, fmt.Errorf("clickhouse: search: %w", err)
	}
	defer rows.Close()

	logs := make([]store.LogEvent, 0, limit)
	for rows.Next() {
		var e store.LogEvent
		var ns int64
		var stream, fields string
		if err := rows.Scan(&e.ID, &ns, &e.Host, &e.App, &e.Service, &e.Instance, &e.Name, &stream, &e.Level, &fields, &e.Message); err != nil {
			return store.Result{}, err
		}
		e.Fields = store.UnmarshalFields(fields)
		e.Time = time.Unix(0, ns).UTC()
		if stream == "stderr" {
			e.Stream = store.StreamStderr
		}
		logs = append(logs, e)
	}
	if err := rows.Err(); err != nil {
		return store.Result{}, err
	}

	res := store.Result{
		Logs: logs,
		Stats: store.Stats{
			Rows:    len(logs),
			Elapsed: time.Since(start),
			FTS:     c.fts,
			Plan:    c.planTag(),
		},
	}
	if len(logs) == limit {
		last := logs[len(logs)-1]
		res.Cursor = &query.Cursor{TS: last.Time, ID: last.ID}
	}
	return res, nil
}

func (b *Backend) Histogram(ctx context.Context, q query.Query, bucket time.Duration) ([]store.Bucket, error) {
	if bucket <= 0 {
		bucket = time.Minute
	}
	c, err := b.compile(q)
	if err != nil {
		return nil, err
	}
	sqlText := "SELECT intDiv(ts, ?) AS b, toInt64(count()) FROM logs"
	args := append([]any{int64(bucket)}, c.args...)
	if len(c.where) > 0 {
		sqlText += " WHERE " + strings.Join(c.where, " AND ")
	}
	sqlText += " GROUP BY b ORDER BY b"

	rows, err := b.conn.Query(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: histogram: %w", err)
	}
	defer rows.Close()
	var out []store.Bucket
	for rows.Next() {
		var k, n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out = append(out, store.Bucket{Start: time.Unix(0, k*int64(bucket)).UTC(), Count: n})
	}
	return out, rows.Err()
}
