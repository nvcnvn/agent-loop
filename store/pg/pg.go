// Package pg implements store.Store on top of PostgreSQL using pgx v5.
//
// All methods enforce tenant isolation by including tenant_id in their
// predicates. Commit writes a change in one transaction, taking its locks in
// the order sessions, run, artifact names, event counters. The counters give
// events strictly increasing sequences under concurrent writers.
//
// Subscribe and WaitForApproval are pushed: Append and resolving approvals
// NOTIFY, and each Store LISTENs on one connection of its own, outside the
// pool, so the database must allow session-level LISTEN (not a
// transaction-mode pooler). They also look again every Store.Recheck.
package pg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// Store is the pgx-backed implementation of store.Store.
type Store struct {
	// Sealer, when set, encrypts the sensitive columns it names before they are written.
	Sealer *Sealer
	pool   *pgxpool.Pool
	notify *notifier
	// Recheck is how often Subscribe and WaitForApproval look again without a notification.
	Recheck time.Duration
}

// New connects to the given DSN and returns a Store. The caller must Close()
// it.
func New(ctx context.Context, dsn string) (*Store, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	return NewFromPool(pool), nil
}

// NewFromPool wraps an existing pool (useful in tests).
func NewFromPool(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, notify: newNotifier(pool), Recheck: 5 * time.Second}
}

// Ping checks that PostgreSQL answers.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Close releases the underlying pool.
func (s *Store) Close() {
	s.notify.close()
	s.pool.Close()
}

func uuidOrNew(id string) string {
	if id == "" {
		return core.NewID()
	}
	return id
}

// cleanText drops what a text column cannot hold: NUL characters and invalid UTF-8.
func cleanText(s string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "\uFFFD")
}

func orNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t
}

func nullableUUID(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505": // unique_violation
			return core.ErrConflict
		case "22021", "22P02", "22P05": // text that Postgres cannot hold, such as NUL, or that is no UUID or JSON
			return fmt.Errorf("%w: %w", core.ErrInvalid, err)
		}
	}
	return err
}

func encJSON(v any) []byte {
	if v == nil {
		return []byte(`{}`)
	}
	if raw, ok := v.(json.RawMessage); ok {
		if len(raw) == 0 {
			return []byte(`{}`)
		}
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

type rowScanner interface {
	Scan(dest ...any) error
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableJSON(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return []byte(b)
}

func nullableJSONOr(b json.RawMessage, def string) any {
	if len(b) == 0 {
		return []byte(def)
	}
	return []byte(b)
}

func nullableTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// Compile-time assertion: *Store satisfies store.Store.
var _ store.Store = (*Store)(nil)

// Placeholder so the unused import of fmt drops out cleanly when the file
// is gofmt'd without other changes.
var _ = fmt.Sprintf
