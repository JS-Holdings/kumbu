package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/js-holdings/kumbu/internal/query"
	"github.com/js-holdings/kumbu/internal/store"
)

// columns is the closed label→column map. Only these names are ever
// interpolated into SQL; every value is a bound parameter (QUERY.md
// section 11).
var columns = map[query.Label]string{
	query.LabelApp:      "app",
	query.LabelHost:     "host",
	query.LabelInstance: "instance",
	query.LabelService:  "service",
	query.LabelStream:   "stream",
	query.LabelLevel:    "level",
}

// compiled is one query lowered to WHERE clauses + args, per the cost-ordered
// plan of QUERY.md section 5: indexed labels, time range, one FTS scan (or
// LIKE fallback), regex over the survivors.
type compiled struct {
	where []string
	args  []any
	fts   bool
	plan  []string
}

func (b *Backend) compile(q query.Query) (*compiled, error) {
	c := &compiled{}

	// (1) label matchers — indexed columns.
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
			c.where = append(c.where, "regexp(?, "+col+")")
		case query.OpNre:
			c.where = append(c.where, "NOT regexp(?, "+col+")")
		}
		c.args = append(c.args, m.Value)
	}
	if len(q.Selectors) > 0 {
		c.plan = append(c.plan, "labels")
	}

	// (2) time range — served by the (app,ts)/(ts,id) indexes.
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

	// (3) contains/not-contains — one FTS5 MATCH, or LIKE fallback.
	// (4) regex line filters — only over the narrowed set.
	var pos, neg []string
	for _, lf := range q.Lines {
		switch lf.Op {
		case query.LineContains:
			pos = append(pos, lf.Text)
		case query.LineNotContains:
			neg = append(neg, lf.Text)
		case query.LineRegex:
			c.where = append(c.where, "regexp(?, message)")
			c.args = append(c.args, lf.Text)
		case query.LineNotRegex:
			c.where = append(c.where, "NOT regexp(?, message)")
			c.args = append(c.args, lf.Text)
		}
	}
	switch {
	case b.fts && len(pos) > 0:
		// All positive and negative terms collapse into ONE index-backed scan:
		// MATCH '"a" AND "b" NOT "c"'.
		expr := make([]string, 0, len(pos))
		for _, p := range pos {
			expr = append(expr, ftsPhrase(p))
		}
		match := strings.Join(expr, " AND ")
		for _, n := range neg {
			match += " NOT " + ftsPhrase(n)
		}
		c.where = append(c.where, "id IN (SELECT rowid FROM logs_fts WHERE logs_fts MATCH ?)")
		c.args = append(c.args, match)
		c.fts = true
	case b.fts && len(neg) > 0:
		// Pure negation can't be a MATCH; anti-join each term.
		for _, n := range neg {
			c.where = append(c.where, "id NOT IN (SELECT rowid FROM logs_fts WHERE logs_fts MATCH ?)")
			c.args = append(c.args, ftsPhrase(n))
		}
		c.fts = true
	default:
		for _, p := range pos {
			c.where = append(c.where, `message LIKE ? ESCAPE '\'`)
			c.args = append(c.args, likePattern(p))
		}
		for _, n := range neg {
			c.where = append(c.where, `message NOT LIKE ? ESCAPE '\'`)
			c.args = append(c.args, likePattern(n))
		}
	}
	if c.fts {
		c.plan = append(c.plan, "fts")
	} else if len(pos)+len(neg) > 0 {
		c.plan = append(c.plan, "like-fallback")
	}

	// (5) structured field filters — json_extract guarded by json_valid and
	// json_type so unstructured rows and wrong-typed fields never match
	// (matching store.CompileMatcher semantics exactly).
	for _, ff := range q.Fields {
		path := fieldPath(ff.Key)
		if ff.IsNum {
			expr := "(CASE WHEN json_valid(fields) AND json_type(fields, ?) IN ('integer','real') THEN json_extract(fields, ?) END)"
			c.where = append(c.where, expr+" "+fieldCmp(ff.Op)+" ?")
			c.args = append(c.args, path, path, ff.Num)
		} else {
			expr := "(CASE WHEN json_valid(fields) AND json_type(fields, ?) = 'text' THEN json_extract(fields, ?) END)"
			c.where = append(c.where, expr+" "+fieldCmp(ff.Op)+" ?")
			c.args = append(c.args, path, path, ff.Value)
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

// fieldPath builds the JSON path for a key, quoted so keys with dots or
// special characters stay literal. Bound as a parameter, never interpolated.
func fieldPath(key string) string {
	key = strings.ReplaceAll(key, `\`, `\\`)
	key = strings.ReplaceAll(key, `"`, `\"`)
	return `$."` + key + `"`
}

// fieldCmp maps a FieldOp to its SQL comparator.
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

// ftsPhrase quotes user text as one FTS5 phrase (internal quotes doubled), so
// input can never smuggle MATCH operators.
func ftsPhrase(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// likePattern escapes %, _ and \ then wraps in %…% for a substring match.
func likePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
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

	where, args := c.where, c.args
	dir := "DESC"
	if q.Order == query.Asc {
		dir = "ASC"
	}
	if q.Cursor != nil { // (5) keyset — never OFFSET
		cmp := "<"
		if q.Order == query.Asc {
			cmp = ">"
		}
		where = append(where, "(ts, id) "+cmp+" (?, ?)")
		args = append(args, q.Cursor.TS.UnixNano(), q.Cursor.ID)
	}

	sqlText := "SELECT " + selectCols + " FROM logs"
	if len(where) > 0 {
		sqlText += " WHERE " + strings.Join(where, " AND ")
	}
	sqlText += fmt.Sprintf(" ORDER BY ts %s, id %s LIMIT ?", dir, dir)
	args = append(args, limit)

	rows, err := b.db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return store.Result{}, fmt.Errorf("sqlite: search: %w", err)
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
	if len(logs) == limit { // full page → more may exist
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
	sqlText := "SELECT ts / ? AS b, COUNT(*) FROM logs"
	args := append([]any{int64(bucket)}, c.args...)
	if len(c.where) > 0 {
		sqlText += " WHERE " + strings.Join(c.where, " AND ")
	}
	sqlText += " GROUP BY b ORDER BY b"

	rows, err := b.db.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: histogram: %w", err)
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
