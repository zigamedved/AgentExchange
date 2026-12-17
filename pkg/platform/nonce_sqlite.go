package platform

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// sqliteNonceBusyTimeout is how long a nonce writer waits for another
// connection to release the database file. The auth and registry stores do
// not set a busy timeout; they serialize with an in-process mutex. This
// cache cannot, because another process opens its own connection. Five
// seconds covers a short nonce transaction. When the wait runs out, Use
// returns the SQLite error and the platform does not bill the call.
const sqliteNonceBusyTimeout = 5 * time.Second

// SQLiteNonceCache is a NonceCache stored in a SQLite file.
//
// Use records (from, nonce) until ttl has elapsed. replay is true when that
// pair is already recorded and has not expired. ttl <= 0 uses
// DefaultSignatureFreshness. Expired rows are deleted, and that pair can be
// accepted again. A storage error is returned; the pair is not treated as
// accepted.
//
// The cache survives a process restart when the new process opens the same
// file. It is shared only by processes that open that file. It does not apply
// DefaultNonceCacheLimit. Expiry is the bound.
//
// sender and nonce are separate columns, so pairs that would collide if
// joined into one string stay distinct. The used_nonces table is created when
// missing. Other tables in the file are left alone, so the file may also hold
// the auth or registry store. Close releases the connection. The caller owns
// the cache and must Close it.
type SQLiteNonceCache struct {
	db  *sql.DB
	now func() time.Time
}

// NewSQLiteNonceCache opens path and creates used_nonces if it is missing.
// path is a filesystem path. An empty path is rejected. ":memory:" does not
// survive a process restart.
func NewSQLiteNonceCache(path string) (*SQLiteNonceCache, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("sqlite nonce cache: path is required")
	}
	db, err := sql.Open("sqlite", sqliteNonceDSN(path))
	if err != nil {
		return nil, fmt.Errorf("sqlite nonce cache: open: %w", err)
	}
	// One connection in this process. Other processes, and a second cache
	// opened on the same file, have their own connections. BEGIN IMMEDIATE
	// and busy_timeout serialize those writers.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := migrateNonceCache(db); err != nil {
		db.Close()
		return nil, err
	}
	return &SQLiteNonceCache{db: db}, nil
}

// sqliteNonceDSN sets the busy timeout, WAL, and immediate transactions on
// every connection. A PRAGMA run once through database/sql applies only to
// the connection the pool happens to hand out.
func sqliteNonceDSN(path string) string {
	ms := sqliteNonceBusyTimeout / time.Millisecond
	params := fmt.Sprintf("_busy_timeout=%d&_journal_mode=WAL&_txlock=immediate", ms)
	if strings.Contains(path, "?") {
		return path + "&" + params
	}
	return path + "?" + params
}

func migrateNonceCache(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS used_nonces (
			sender     TEXT    NOT NULL,
			nonce      TEXT    NOT NULL,
			expires_at INTEGER NOT NULL,
			PRIMARY KEY (sender, nonce)
		)
	`)
	if err != nil {
		return fmt.Errorf("sqlite nonce cache: migrate: %w", err)
	}
	_, err = db.Exec(`
		CREATE INDEX IF NOT EXISTS used_nonces_expires_at
		ON used_nonces (expires_at)
	`)
	if err != nil {
		return fmt.Errorf("sqlite nonce cache: migrate: %w", err)
	}
	return nil
}

// Use records (from, nonce) until ttl has elapsed.
// expires_at is Unix nanoseconds. The insert runs in one immediate
// transaction, so two callers of the same pair cannot both observe a fresh use.
func (c *SQLiteNonceCache) Use(from, nonce string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = DefaultSignatureFreshness
	}
	now := time.Now()
	if c.now != nil {
		now = c.now()
	}
	nowNano := now.UnixNano()
	expiresAt := now.Add(ttl).UnixNano()

	tx, err := c.db.BeginTx(context.Background(), nil)
	if err != nil {
		return false, fmt.Errorf("sqlite nonce cache: begin: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(context.Background(),
		`DELETE FROM used_nonces WHERE expires_at <= ?`, nowNano); err != nil {
		return false, fmt.Errorf("sqlite nonce cache: expire: %w", err)
	}
	res, err := tx.ExecContext(context.Background(), `
		INSERT INTO used_nonces (sender, nonce, expires_at)
		VALUES (?, ?, ?)
		ON CONFLICT(sender, nonce) DO NOTHING
	`, from, nonce, expiresAt)
	if err != nil {
		return false, fmt.Errorf("sqlite nonce cache: insert: %w", err)
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlite nonce cache: insert: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("sqlite nonce cache: commit: %w", err)
	}
	// inserted == 0 means the primary key was already present and unexpired.
	return inserted == 0, nil
}

// Close closes the database connection.
func (c *SQLiteNonceCache) Close() error {
	if c == nil || c.db == nil {
		return nil
	}
	return c.db.Close()
}
