# kumbu — Query Design

> Fast, familiar log querying. A LogQL-shaped language that compiles to indexed
> SQLite + FTS5, with a plain-text search box for people who don't want a
> language, and a proper time-range filter for everyone.

Extends `DESIGN.md` §6 (storage), §8 (API), §19 (roadmap). This document owns
the query language grammar, the compiler, and the fast-path plan.

---

## 1. Goals

1. **Fast.** Latest-N and app-scoped-window queries return in milliseconds
   regardless of table size, by leaning on indexes + FTS5 and never using
   `OFFSET`.
2. **Familiar.** Anyone who has used **LogQL** (Loki) or **KQL/Lucene**
   (Kibana) should be productive in minutes. We borrow LogQL's shape because it
   maps cleanly onto our data (logs are already labelled streams).
3. **Progressive.** Typing bare words in the box just works (full-text). The
   language is opt-in power, not a tax on casual use.
4. **Safe.** All values are bound parameters. Regex is RE2 (linear-time, no
   ReDoS). FTS input is sanitised.
5. **One AST.** UI controls, the query string, and raw API params all lower to a
   single portable AST; each storage backend compiles that AST its own way
   (`STORAGE.md` §7), so the language is written once and runs everywhere.

Non-goal: **metric queries.** No `rate()`, `count_over_time()` as a language,
no `sum by (...)`. That is Loki's observability territory and a kumbu non-goal.
The one aggregate we expose is a fixed volume **histogram** endpoint for the UI
time-brush (§9) — not a user-writable metric expression.

---

## 2. Architecture: three inputs, one AST, per-backend compilers

```
 UI controls  ─┐                                 ┌─▶ sqlite compiler  ─▶ FTS5
 (dropdowns,   │                                 │
  time picker) │                                 ├─▶ postgres compiler ─▶ tsvector/GIN
               ├──▶  query.Query (portable AST) ─┤
 kq string ────┤        ▲                        └─▶ clickhouse compiler ─▶ skip-index
 (search bar)  │        │ parser
               │        │
 API params ───┘  (app=, q=, since= … are sugar that build the AST directly)
```

Everything becomes a `query.Query` (the AST). The AST is the **backend-agnostic
contract**: the store never sees the language, and each backend compiles the
same AST to its own dialect and index strategy (see `STORAGE.md` §7). This keeps
the language, every backend, and the UI independently testable, and means adding
a new front-end (a CLI) or a new backend is a self-contained change.

The SQL shown in this document is the **SQLite** compiler — the reference and
default. Where a step is SQLite-specific (FTS5, the `regexp()` scalar) it is
flagged; the equivalent for Postgres/ClickHouse is in `STORAGE.md` §7.

```go
type Query struct {
    Selectors []Matcher     // label matchers → indexed columns
    Lines     []LineFilter  // pipeline text filters (FTS / regex)
    Fields    []FieldFilter // v0.3 structured (level, json fields)
    Range     TimeRange     // separate from the language (Grafana-style)
    Order     Order         // Desc (default) | Asc
    Limit     int           // default 500
    Cursor    *Cursor       // keyset pagination
}

type Matcher struct {
    Label Label   // App | Host | Instance | Service | Stream | Level
    Op    MatchOp // Eq | Neq | Re | Nre
    Value string
}
type LineFilter struct {
    Op   LineOp // Contains | NotContains | Regex | NotRegex
    Text string
}
type TimeRange struct{ From, To time.Time } // zero = unbounded on that side
type Cursor  struct{ TS time.Time; ID int64 }
```

---

## 3. The query language (`kq`)

Two parts, either optional:

```
query   := selector? line_filter*        // plus field_filter* in v0.3
         | bare_text                      // no braces, no pipes → full-text search
```

### 3.1 Stream selector — `{ … }`

Comma-separated label matchers. Labels are the indexed columns:
`app`, `host`, `instance`, `service`, `stream`, `level` (v0.3).

| Op | Meaning | Compiles to |
|----|---------|-------------|
| `=`  | equals | `col = ?` |
| `!=` | not equals | `col <> ?` |
| `=~` | regex match | `regexp(?, col)` |
| `!~` | regex not-match | `NOT regexp(?, col)` |

```
{app="shop/api"}
{app=~"shop/.+", stream="stderr"}
{host="web-1", app!="kumbu"}
```

### 3.2 Line filters — the pipeline

Applied to the log message, left to right:

| Op | Meaning | Fast path |
|----|---------|-----------|
| `\|=` | message contains | **FTS5 MATCH** (phrase) |
| `!=` | message does not contain | FTS5 `NOT` (or `NOT LIKE` fallback) |
| `\|~` | message matches regex | `regexp()` over narrowed set |
| `!~` | message does not match regex | `NOT regexp()` over narrowed set |

```
{app="shop/api"} |= "timeout"
{app="shop/api"} |= "payment" |= "declined" != "test-card"
{app=~"web.*"} |~ "HTTP/1\\.[01]\" 5\\d\\d"
```

### 3.3 Bare text (the "normal search" box)

No braces and no pipes → treat the whole string as an FTS query over all logs
in the current time range:

```
connection refused
"connection refused"          # phrase (quoted)
```

This is what the search box does by default; users graduate to `{…}|=…` only
when they want to scope or combine.

> **Pulled forward:** the `level` label ships in v0.1 as an indexed column —
> severity is detected at ingest (a structured line's `level`/`lvl`/`severity`
> field, else a keyword scan) and normalized to
> `fatal|error|warn|info|debug|trace`, so `{level="error"}` works everywhere.
> The general field filters below remain v0.3.

### 3.4 Field filters (structured logs — shipped)

JSON log lines are parsed into `level` + `fields` at ingest:

```
{app="api"} | level="error"
{app="api"} | json | status>=500 | latency_ms>250
{app="api"} | region="eu" | route!="/healthz"
```

`level` is promoted to an indexed column (`| level=…` is sugar for the label);
arbitrary fields compile per backend — `json_extract` (SQLite), `jsonb`
operators with `jsonb_typeof` guards (Postgres), `JSONExtract*` with
`JSONType` guards (ClickHouse) — all sharing one strict semantic: a missing
or wrong-typed field never matches, `!=` included. `| json` is accepted as a
no-op for LogQL familiarity. String values are quoted; numbers are bare and
only match JSON numbers. Expression indexes for hot keys remain future
tuning.

### 3.5 Familiarity map

| Intent | kumbu `kq` | LogQL | Kibana KQL |
|--------|-----------|-------|------------|
| app + contains | `{app="shop/api"} \|= "timeout"` | identical | `app:"shop/api" and message:timeout` |
| regex on message | `{app="api"} \|~ "5\\d\\d"` | identical | `message:/5\d\d/` |
| exclude | `{app="api"} != "healthcheck"` | identical | `app:api and not message:healthcheck` |
| label regex | `{app=~"shop/.+"}` | identical | `app:shop\/*` |
| level (v0.3) | `{app="api"} \| level="error"` | `… \| json \| level="error"` | `level:error` |
| plain search | `connection refused` | `{} \|= "connection refused"` | `connection refused` |

The selector/pipeline split is deliberately LogQL — it's the closest existing
language to how kumbu already models logs, so the learning transfer is near-total.

---

## 4. Time range (separate from the language)

Following Loki/Grafana, **time is not embedded in the query string** — it's a
first-class parameter and a UI picker. This keeps the language clean and makes
the time-brush obvious.

`since` / `until` accept:

- **Relative:** `15m`, `2h`, `3d`, `1w`, and Grafana-style `now-1h`, `now`.
- **Absolute:** unix millis, RFC3339 (`2026-07-12T14:30:00Z`), or
  `2026-07-12` / `2026-07-12 14:30`.

Defaults: the **API** leaves range unbounded and relies on `ORDER BY ts DESC
LIMIT n` for a fast "latest N" (the UI renders that window terminal-style —
oldest up, newest down, following live); the **UI** defaults the picker with
presets (5m / 15m / 1h / 6h / 24h / 7d / custom). An unbounded latest-N query is
still fast because it's a descending index scan that stops at `limit` (§6).

---

## 5. Compilation — the fast-path plan (SQLite reference)

Each backend has its own compiler (`STORAGE.md` §7); this section walks the
**SQLite** one, which is the default and the clearest illustration. The *shape*
of the plan — narrow by indexed labels + time, then a single text-index scan,
then regex over the survivors, then keyset+limit — is what every backend
follows; only the primitives differ (FTS5 here, `tsvector` on Postgres,
skip-indexes on ClickHouse).

The compiler orders predicates by cost so cheap, index/FTS-backed filters gate
the expensive ones. A query lowers to **one** SQL statement of this shape:

```sql
SELECT id, ts, host, app, service, instance, name, stream, message
FROM logs
WHERE app = ?                         -- (1) label matchers: indexed equality
  AND stream = ?
  AND ts >= ? AND ts < ?              -- (2) time range: uses (app, ts) index
  AND id IN (                         -- (3) contains/not-contains: single FTS5 scan
        SELECT rowid FROM logs_fts
        WHERE logs_fts MATCH ?
      )
  AND regexp(?, message)             -- (4) regex: only over the narrowed set
  AND (ts, id) < (?, ?)              -- (5) keyset cursor (pagination)
ORDER BY ts DESC, id DESC
LIMIT ?;
```

Ordering rationale:

1. **Label matchers** → equality/regex on indexed columns. `app`/`host`/
   `instance`/`stream` are the strongest, cheapest narrowing.
2. **Time range** → range predicate served by the composite `(app, ts)` (or
   `(ts, id)` when no app) index.
3. **Line contains/not-contains** → **collapsed into a single FTS5 MATCH**.
   Multiple `|=`/`!=` combine into one match expression:
   `|= "connection refused" |= error != healthcheck`
   → `MATCH '"connection refused" AND "error" NOT "healthcheck"'`.
   One index-backed scan for all text predicates. Each value is tokenised and
   phrase-quoted (`"…"`, internal quotes doubled) so user text can never inject
   FTS operators.
4. **Regex** (`|~`, `!~`, and label `=~`/`!~`) → the registered `regexp()`
   scalar, applied *after* (1)-(3) have shrunk the candidate rows to a handful.
   RE2 is linear-time, so even a pathological pattern can't blow up.
5. **Keyset cursor + ORDER + LIMIT** → O(limit) pagination at any depth.

When FTS5 is unavailable, contains lowers to `message LIKE '%'||?||'%'` (with
`%`/`_` escaped) — correct but slower; the compiler flips automatically on the
`ftsEnabled` flag and reports it in query stats.

Every value is a **bound parameter**; the compiler emits `(sql, args)` and never
string-concatenates user input.

**Capability-aware compilation.** The same AST is compiled by whichever backend
is configured, and backends declare what they support via `Caps()` (`STORAGE.md`
§4). If a query uses a feature the active backend lacks — e.g. regex on a
backend without it — the compiler returns HTTP 422 with a precise message, or
degrades to a documented weaker form (substring instead of tokenized). The UI
reads `Caps` from `/api/health` and hides affordances the backend can't serve,
so a query never silently returns a wrong answer on a given backend.

---

## 6. Indexing

| Index | Serves |
|-------|--------|
| `(app, ts)` | The dominant pattern: one app over a window, newest-first. |
| `(host, ts)` | Host-scoped queries. |
| `(instance, ts)` | Drill into a single container instance. |
| `(ts, id)` | Global latest-N and the keyset cursor. |
| `logs_fts(message)` | FTS5 external-content, keyed to `logs.id`. |
| `expr(json_extract(fields,'$.level'))` (v0.3) | Hot structured fields. |

`EXPLAIN QUERY PLAN` assertions live in the store tests to catch regressions
where a change silently drops to a full scan.

---

## 7. Pagination & the "fast" guarantee

- **Keyset only.** `WHERE (ts,id) < (:ts,:id) ORDER BY ts DESC, id DESC LIMIT n`.
  `OFFSET` is banned (it re-scans skipped rows). "Load older" passes the last
  row's `(ts,id)` as the cursor.
- **No `COUNT(*)` on the hot path.** We fetch `limit+1` rows; the extra row
  signals "more available" without counting the whole result set. Total counts
  are only computed for the histogram (§9), which is itself bucketed and bounded.

---

## 8. Query stats

Every `/api/logs` response carries a `stats` object, Loki-style, so "fast" is
observable and debuggable:

```json
{
  "logs": [ … ],
  "stats": { "rows": 500, "elapsed_ms": 24, "fts": true, "plan": "app+ts+fts" },
  "cursor": { "ts": 1752345600123, "id": 998123 }
}
```

`plan` is a short tag of which path ran (e.g. `latest`, `app+ts`, `app+ts+fts`,
`fts+regex`, `like-fallback`) — cheap to compute, invaluable when a query is
unexpectedly slow.

---

## 9. Live editor: validation, autocomplete, histogram

- `GET /api/query/validate?query=…` → `{ok, ast}` or `{ok:false, error, pos}`
  (byte offset), for inline red-squiggle validation as the user types.
- `GET /api/query/labels` → the selectable labels.
- `GET /api/query/values?label=app&q=sh` → distinct values, prefix-filtered,
  read cheaply from the `apps`/`instances` tables (not a `logs` scan).
- `GET /api/logs/histogram?query=&since=&until=&buckets=N` (v0.3) →
  `SELECT ts/:bucket AS b, count(*) … GROUP BY b` → volume per bucket for the UI
  bar, which doubles as a drag-to-zoom time-brush. This is the *only* aggregate
  and is a fixed endpoint, not a user-writable metric expression.

---

## 10. Applying queries to the live tail

The same AST drives `/api/stream`. Selectors and line filters evaluate
**in-memory** against each published `LogEvent` (no SQL): label equality/regex
and message contains/regex are trivial in Go. Time range is ignored for live
(it's "now"); the histogram and keyset don't apply. One language, both history
and live — the user writes a query once and can flip between "search" and
"follow".

---

## 11. Safety summary

- **SQL injection:** impossible on values — all bound parameters; only fixed
  column names are ever interpolated, and only from a closed enum of labels.
- **FTS injection:** user text is tokenised and phrase-quoted before entering a
  MATCH expression; users cannot smuggle FTS boolean operators.
- **ReDoS:** regex uses Go `regexp` (RE2) → linear-time by construction; a small
  compiled-pattern LRU cache avoids recompilation. Optional pattern-length cap.
- **Resource bounds:** mandatory `LIMIT` (default 500, hard max e.g. 5000);
  regex runs only post-narrowing; histogram buckets capped.

---

## 12. UI

- **One query bar** accepting `kq`, with autocomplete (labels then values) and
  inline validation from the endpoints in §9.
- **Time-range picker** with relative presets + custom absolute, always visible.
- **Filter chips** (app / host / stream / level) that are sugar — selecting one
  writes the matching `{…}` selector into the bar, so the UI and the language
  never diverge.
- **Stats footer:** `500 lines · 24 ms · fts` so speed is felt and trusted.
- **Histogram strip** (v0.3) above the log viewport: volume over the range,
  drag to zoom the time window.

---

## 13. Scope by version

| Version | Query capability |
|---------|------------------|
| **v0.1** | AST + compiler; label selectors `{…}` (`=`,`!=`,`=~`,`!~`); line filters (`\|=`,`!=`,`\|~`,`!~`); bare-text FTS; time range (relative+absolute); keyset paging; query stats; `regexp()` fn; LIKE fallback. |
| **v0.2** | Editor UX: `validate`, `labels`, `values` autocomplete; time-range picker + presets; applying the language to live tail. |
| **v0.3** | Structured field filters (`\| level=…`, `\| json`, `field>value`); expression indexes; histogram endpoint + time-brush. |
| **later** | Saved queries (named, shareable via URL); export a query's results (ndjson/csv). |
| **never** | Metric/aggregation query language (`rate`, `count_over_time`, `sum by`). Explicit non-goal. |

---

## 14. Worked examples (string → AST → SQL)

**A. "shop/api errors in the last 15 minutes, newest first"**

```
kq   : {app="shop/api"} |= "error"
since: 15m
```
```sql
SELECT … FROM logs
WHERE app = 'shop/api'
  AND ts >= :from            -- now-15m
  AND id IN (SELECT rowid FROM logs_fts WHERE logs_fts MATCH '"error"')
ORDER BY ts DESC, id DESC LIMIT 500;      -- plan: app+ts+fts
```

**B. "5xx responses across all web services, excluding health checks"**

```
kq: {app=~"web.*"} |~ "\" 5\\d\\d " != "healthz"
```
```sql
SELECT … FROM logs
WHERE regexp('web.*', app)
  AND id NOT IN (SELECT rowid FROM logs_fts WHERE logs_fts MATCH '"healthz"')
  AND regexp('" 5\d\d ', message)
ORDER BY ts DESC, id DESC LIMIT 500;      -- plan: fts+regex
```
(Label regex on `app` and the message regex both run only after the FTS
`NOT healthz` and time bounds have narrowed the set.)

**C. plain box search, load older page**

```
kq    : connection refused
cursor: {ts: …, id: …}
```
```sql
SELECT … FROM logs
WHERE id IN (SELECT rowid FROM logs_fts WHERE logs_fts MATCH '"connection refused"')
  AND (ts, id) < (:cts, :cid)
ORDER BY ts DESC, id DESC LIMIT 500;      -- plan: fts (keyset)
```
