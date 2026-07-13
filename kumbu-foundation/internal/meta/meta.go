// Package meta is the control-plane store (AUTH.md section 3): users,
// invites, sessions, API tokens. Deliberately separate from the pluggable log
// backend — mutable, transactional rows don't belong in a columnar log store.
// SQLite (pure Go) is the default and only v0.4a driver; the audit log joins
// in v0.4b.
package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registered by the sqlite backend too; blank import keeps meta self-sufficient
)

// ErrNotFound is returned when a row doesn't exist.
var ErrNotFound = errors.New("meta: not found")

// User is one account.
type User struct {
	ID        int64
	Email     string
	Name      string
	PassHash  string // Argon2id PHC string; empty for invited-not-accepted
	Role      string // admin | editor | viewer
	Scope     string // kq selector, "" = unscoped (enforced in v0.5)
	Disabled  bool
	CreatedAt time.Time
}

// Invite is a single-use, expiring, role-carrying token (stored hashed).
type Invite struct {
	ID        int64
	TokenHash string
	Email     string // optional pin
	Role      string
	Scope     string
	ExpiresAt time.Time
	CreatedBy int64
	CreatedAt time.Time
	UsedAt    time.Time // zero = unused
	RevokedAt time.Time // zero = live
}

// Session is a web login (token stored hashed → server-side revocable).
type Session struct {
	ID        int64
	TokenHash string
	UserID    int64
	ExpiresAt time.Time
	CreatedAt time.Time
}

// Token is a personal API token (stored hashed).
type Token struct {
	ID        int64
	TokenHash string
	UserID    int64
	Name      string
	CreatedAt time.Time
	LastUsed  time.Time
	RevokedAt time.Time // zero = live
}

// Store is the SQLite-backed metadata store.
type Store struct{ db *sql.DB }

// Open opens (creating if needed) the metadata database at path.
func Open(ctx context.Context, path string) (*Store, error) {
	if !strings.HasPrefix(path, "file:") {
		path = "file:" + path
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	db, err := sql.Open("sqlite", path+sep+"_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("meta: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS users (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  email      TEXT NOT NULL UNIQUE COLLATE NOCASE,
  name       TEXT NOT NULL DEFAULT '',
  pass_hash  TEXT NOT NULL DEFAULT '',
  role       TEXT NOT NULL DEFAULT 'viewer',
  scope      TEXT NOT NULL DEFAULT '',
  disabled   INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS invites (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash TEXT NOT NULL UNIQUE,
  email      TEXT NOT NULL DEFAULT '',
  role       TEXT NOT NULL DEFAULT 'viewer',
  scope      TEXT NOT NULL DEFAULT '',
  expires_at INTEGER NOT NULL,
  created_by INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  used_at    INTEGER NOT NULL DEFAULT 0,
  revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sessions (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash TEXT NOT NULL UNIQUE,
  user_id    INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);
CREATE TABLE IF NOT EXISTS tokens (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash TEXT NOT NULL UNIQUE,
  user_id    INTEGER NOT NULL,
  name       TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  last_used  INTEGER NOT NULL DEFAULT 0,
  revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_tokens_user ON tokens(user_id);
CREATE TABLE IF NOT EXISTS audit (
  id     INTEGER PRIMARY KEY AUTOINCREMENT,
  ts     INTEGER NOT NULL,
  actor  TEXT NOT NULL DEFAULT '',
  action TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  ip     TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS alerts (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  name          TEXT NOT NULL,
  query         TEXT NOT NULL DEFAULT '',
  threshold     INTEGER NOT NULL DEFAULT 1,
  interval_secs INTEGER NOT NULL DEFAULT 300,
  webhook       TEXT NOT NULL DEFAULT '',
  enabled       INTEGER NOT NULL DEFAULT 1,
  last_fired    INTEGER NOT NULL DEFAULT 0,
  last_count    INTEGER NOT NULL DEFAULT 0,
  created_by    TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL
)`)
	if err != nil {
		return fmt.Errorf("meta: migrate: %w", err)
	}
	return nil
}

// AuditEntry is one control-plane event (kumbu logging its own access).
type AuditEntry struct {
	ID     int64
	Time   time.Time
	Actor  string // email, or "" for anonymous (failed logins)
	Action string // login, login_failed, invite_created, role_changed, …
	Detail string
	IP     string
}

func (s *Store) Audit(ctx context.Context, e AuditEntry) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit (ts, actor, action, detail, ip) VALUES (?, ?, ?, ?, ?)`,
		time.Now().UnixNano(), e.Actor, e.Action, e.Detail, e.IP)
	return err
}

func (s *Store) AuditList(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, ts, actor, action, detail, ip FROM audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var ts int64
		if err := rows.Scan(&e.ID, &ts, &e.Actor, &e.Action, &e.Detail, &e.IP); err != nil {
			return nil, err
		}
		e.Time = time.Unix(0, ts)
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- users ---

func (s *Store) CreateUser(ctx context.Context, u User) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
INSERT INTO users (email, name, pass_hash, role, scope, disabled, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		u.Email, u.Name, u.PassHash, u.Role, u.Scope, b2i(u.Disabled), time.Now().UnixNano())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, fmt.Errorf("meta: email %q already registered", u.Email)
		}
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) UserByEmail(ctx context.Context, email string) (User, error) {
	return s.oneUser(ctx, `SELECT `+userCols+` FROM users WHERE email = ?`, email)
}

func (s *Store) UserByID(ctx context.Context, id int64) (User, error) {
	return s.oneUser(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id)
}

const userCols = "id, email, name, pass_hash, role, scope, disabled, created_at"

func (s *Store) oneUser(ctx context.Context, q string, args ...any) (User, error) {
	var u User
	var dis int
	var created int64
	err := s.db.QueryRowContext(ctx, q, args...).
		Scan(&u.ID, &u.Email, &u.Name, &u.PassHash, &u.Role, &u.Scope, &dis, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.Disabled = dis != 0
	u.CreatedAt = time.Unix(0, created)
	return u, nil
}

func (s *Store) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var dis int
		var created int64
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.PassHash, &u.Role, &u.Scope, &dis, &created); err != nil {
			return nil, err
		}
		u.Disabled = dis != 0
		u.CreatedAt = time.Unix(0, created)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) CountAdmins(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE role = 'admin' AND disabled = 0`).Scan(&n)
	return n, err
}

// UpdateUser persists role/scope/disabled/name/pass_hash changes.
func (s *Store) UpdateUser(ctx context.Context, u User) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE users SET name = ?, pass_hash = ?, role = ?, scope = ?, disabled = ? WHERE id = ?`,
		u.Name, u.PassHash, u.Role, u.Scope, b2i(u.Disabled), u.ID)
	if err != nil {
		return err
	}
	return affected(res)
}

func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM tokens WHERE user_id = ?`, id)
	return affected(res)
}

// --- sessions ---

func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO sessions (token_hash, user_id, expires_at, created_at)
VALUES (?, ?, ?, ?)`,
		sess.TokenHash, sess.UserID, sess.ExpiresAt.UnixNano(), time.Now().UnixNano())
	return err
}

// SessionUser resolves a live session to its user; expired sessions are
// pruned opportunistically.
func (s *Store) SessionUser(ctx context.Context, tokenHash string) (User, error) {
	var userID int64
	var exp int64
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id, expires_at FROM sessions WHERE token_hash = ?`, tokenHash).
		Scan(&userID, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	if time.Now().UnixNano() > exp {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
		return User{}, ErrNotFound
	}
	return s.UserByID(ctx, userID)
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

func (s *Store) DeleteUserSessions(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// --- invites ---

func (s *Store) CreateInvite(ctx context.Context, in Invite) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
INSERT INTO invites (token_hash, email, role, scope, expires_at, created_by, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.TokenHash, in.Email, in.Role, in.Scope, in.ExpiresAt.UnixNano(), in.CreatedBy, time.Now().UnixNano())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) InviteByTokenHash(ctx context.Context, tokenHash string) (Invite, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+inviteCols+` FROM invites WHERE token_hash = ?`, tokenHash)
	if err != nil {
		return Invite{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return Invite{}, ErrNotFound
	}
	return scanInvite(rows)
}

const inviteCols = "id, token_hash, email, role, scope, expires_at, created_by, created_at, used_at, revoked_at"

func scanInvite(rows *sql.Rows) (Invite, error) {
	var in Invite
	var exp, created, used, revoked int64
	if err := rows.Scan(&in.ID, &in.TokenHash, &in.Email, &in.Role, &in.Scope,
		&exp, &in.CreatedBy, &created, &used, &revoked); err != nil {
		return Invite{}, err
	}
	in.ExpiresAt = time.Unix(0, exp)
	in.CreatedAt = time.Unix(0, created)
	if used > 0 {
		in.UsedAt = time.Unix(0, used)
	}
	if revoked > 0 {
		in.RevokedAt = time.Unix(0, revoked)
	}
	return in, nil
}

func (s *Store) Invites(ctx context.Context) ([]Invite, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+inviteCols+` FROM invites ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		in, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// UseInvite marks an invite consumed — atomically, so a token can never be
// accepted twice.
func (s *Store) UseInvite(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE invites SET used_at = ? WHERE id = ? AND used_at = 0 AND revoked_at = 0`,
		time.Now().UnixNano(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

func (s *Store) RevokeInvite(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE invites SET revoked_at = ? WHERE id = ? AND used_at = 0 AND revoked_at = 0`,
		time.Now().UnixNano(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// --- API tokens ---

func (s *Store) CreateToken(ctx context.Context, t Token) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
INSERT INTO tokens (token_hash, user_id, name, created_at)
VALUES (?, ?, ?, ?)`,
		t.TokenHash, t.UserID, t.Name, time.Now().UnixNano())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// TokenUser resolves a live API token to its user, touching last_used.
func (s *Store) TokenUser(ctx context.Context, tokenHash string) (User, error) {
	var userID int64
	var revoked int64
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id, revoked_at FROM tokens WHERE token_hash = ?`, tokenHash).
		Scan(&userID, &revoked)
	if errors.Is(err, sql.ErrNoRows) || revoked > 0 {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	_, _ = s.db.ExecContext(ctx,
		`UPDATE tokens SET last_used = ? WHERE token_hash = ?`, time.Now().UnixNano(), tokenHash)
	return s.UserByID(ctx, userID)
}

func (s *Store) Tokens(ctx context.Context, userID int64) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, token_hash, user_id, name, created_at, last_used, revoked_at
FROM tokens WHERE user_id = ? AND revoked_at = 0 ORDER BY id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Token
	for rows.Next() {
		var t Token
		var created, used, revoked int64
		if err := rows.Scan(&t.ID, &t.TokenHash, &t.UserID, &t.Name, &created, &used, &revoked); err != nil {
			return nil, err
		}
		t.CreatedAt = time.Unix(0, created)
		if used > 0 {
			t.LastUsed = time.Unix(0, used)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) RevokeToken(ctx context.Context, userID, id int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE tokens SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at = 0`,
		time.Now().UnixNano(), id, userID)
	if err != nil {
		return err
	}
	return affected(res)
}

// --- alerts (v0.5: saved query → webhook) ---

// Alert fires its webhook when query matches >= Threshold lines within each
// Interval window.
type Alert struct {
	ID        int64
	Name      string
	Query     string
	Threshold int
	Interval  time.Duration
	Webhook   string
	Enabled   bool
	LastFired time.Time
	LastCount int
	CreatedBy string
	CreatedAt time.Time
}

func (s *Store) CreateAlert(ctx context.Context, a Alert) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
INSERT INTO alerts (name, query, threshold, interval_secs, webhook, enabled, created_by, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		a.Name, a.Query, a.Threshold, int64(a.Interval.Seconds()), a.Webhook,
		b2i(a.Enabled), a.CreatedBy, time.Now().UnixNano())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) Alerts(ctx context.Context) ([]Alert, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, name, query, threshold, interval_secs, webhook, enabled, last_fired, last_count, created_by, created_at
FROM alerts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		var a Alert
		var secs, en, fired, created int64
		if err := rows.Scan(&a.ID, &a.Name, &a.Query, &a.Threshold, &secs, &a.Webhook,
			&en, &fired, &a.LastCount, &a.CreatedBy, &created); err != nil {
			return nil, err
		}
		a.Interval = time.Duration(secs) * time.Second
		a.Enabled = en != 0
		if fired > 0 {
			a.LastFired = time.Unix(0, fired)
		}
		a.CreatedAt = time.Unix(0, created)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAlert(ctx context.Context, a Alert) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE alerts SET name = ?, query = ?, threshold = ?, interval_secs = ?, webhook = ?, enabled = ?
WHERE id = ?`,
		a.Name, a.Query, a.Threshold, int64(a.Interval.Seconds()), a.Webhook, b2i(a.Enabled), a.ID)
	if err != nil {
		return err
	}
	return affected(res)
}

func (s *Store) DeleteAlert(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM alerts WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return affected(res)
}

// MarkFired records a firing so the runner can enforce cooldown across
// restarts.
func (s *Store) MarkFired(ctx context.Context, id int64, count int) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE alerts SET last_fired = ?, last_count = ? WHERE id = ?`,
		time.Now().UnixNano(), count, id)
	return err
}

// --- helpers ---

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func affected(res sql.Result) error {
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
