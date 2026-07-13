package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
)

// columns is the closed label→column map; only these identifiers are ever
// interpolated, every value is a bound parameter.
var columns = map[query.Label]string{
	query.LabelApp:      "app",
	query.LabelHost:     "host",
	query.LabelInstance: "instance",
	query.LabelService:  "service",
	query.LabelStream:   "stream",
	query.LabelLevel:    "level",
}

// compiled is one query lowered to numbered-placeholder WHERE clauses. Same
// cost-ordered plan as the SQLite reference (QUERY.md section 5), with
// Postgres primitives: tsvector @@ phraseto_tsquery for contains, POSIX ~
// for regex, partition pruning + (app,ts) for the window.
type compiled struct {
	where []string
	args  []any
	fts   bool
	plan  []string
}

func (c *compiled) p(v any) string {
	c.args = append(c.args, v)
	return fmt.Sprintf("$%d", len(c.args))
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
			c.where = append(c.where, col+" = "+c.p(m.Value))
		case query.OpNeq:
			c.where = append(c.where, col+" <> "+c.p(m.Value))
		case query.OpRe:
			c.where = append(c.where, col+" ~ "+c.p(m.Value))
		case query.OpNre:
			c.where = append(c.where, col+" !~ "+c.p(m.Value))
		}
	}
	if len(q.Selectors) > 0 {
		c.plan = append(c.plan, "labels")
	}
	if !q.Range.From.IsZero() {
		c.where = append(c.where, "ts >= "+c.p(q.Range.From.UnixNano()))
	}
	if !q.Range.To.IsZero() {
		c.where = append(c.where, "ts < "+c.p(q.Range.To.UnixNano()))
	}
	if !q.Range.From.IsZero() || !q.Range.To.IsZero() {
		c.plan = append(c.plan, "ts")
	}
	for _, lf := range q.Lines {
		switch lf.Op {
		case query.LineContains:
			c.where = append(c.where, "tsv @@ phraseto_tsquery('simple', "+c.p(lf.Text)+")")
			c.fts = true
		case query.LineNotContains:
			c.where = append(c.where, "NOT (tsv @@ phraseto_tsquery('simple', "+c.p(lf.Text)+"))")
			c.fts = true
		case query.LineRegex:
			c.where = append(c.where, "message ~ "+c.p(lf.Text))
		case query.LineNotRegex:
			c.where = append(c.where, "message !~ "+c.p(lf.Text))
		}
	}
	if c.fts {
		c.plan = append(c.plan, "tsv")
	}
	// Structured field filters — jsonb_typeof guards keep semantics identical
	// to store.CompileMatcher: missing/wrong-typed fields never match.
	for _, ff := range q.Fields {
		if ff.IsNum {
			key1, key2, val := c.p(ff.Key), c.p(ff.Key), c.p(ff.Num)
			c.where = append(c.where, fmt.Sprintf(
				"(CASE WHEN jsonb_typeof(fields->%s) = 'number' THEN (fields->>%s)::numeric END) %s %s",
				key1, key2, fieldCmp(ff.Op), val))
		} else {
			key1, key2, val := c.p(ff.Key), c.p(ff.Key), c.p(ff.Value)
			c.where = append(c.where, fmt.Sprintf(
				"(CASE WHEN jsonb_typeof(fields->%s) = 'string' THEN fields->>%s END) %s %s",
				key1, key2, fieldCmp(ff.Op), val))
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

func (c *compiled) planTag() string {
	if len(c.plan) == 0 {
		return "latest"
	}
	return strings.Join(c.plan, "+")
}

const selectCols = "id, ts, host, app, service, instance, name, stream, level, COALESCE(fields::text, ''), message"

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
		c.where = append(c.where,
			fmt.Sprintf("(ts, id) %s (%s, %s)", cmp, c.p(q.Cursor.TS.UnixNano()), c.p(q.Cursor.ID)))
	}
	sqlText := "SELECT " + selectCols + " FROM logs"
	if len(c.where) > 0 {
		sqlText += " WHERE " + strings.Join(c.where, " AND ")
	}
	sqlText += fmt.Sprintf(" ORDER BY ts %s, id %s LIMIT %s", dir, dir, c.p(limit))

	rows, err := b.pool.Query(ctx, sqlText, c.args...)
	if err != nil {
		return store.Result{}, fmt.Errorf("postgres: search: %w", err)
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
	sqlText := "SELECT ts / " + c.p(int64(bucket)) + " AS b, COUNT(*) FROM logs"
	if len(c.where) > 0 {
		sqlText += " WHERE " + strings.Join(c.where, " AND ")
	}
	sqlText += " GROUP BY b ORDER BY b"

	rows, err := b.pool.Query(ctx, sqlText, c.args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: histogram: %w", err)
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
