// Package pgstore is the Postgres-backed ledger store: accounts,
// transactions and entries in real tables, posted in a single database
// transaction, with the idempotency key enforced by a UNIQUE constraint
// rather than by an in-process map.
//
// It is deliberately driver-agnostic: it takes a *sql.DB and speaks
// Postgres SQL ($n placeholders, ON CONFLICT, RETURNING, advisory locks)
// through database/sql. The driver itself (pgx's database/sql adapter is
// the intended one) is registered by the binary, not imported here, so
// this package builds and unit-tests with the standard library alone.
// See docs/postgres.md for how to compile the driver in and
// docs/adr/0002-postgres-store.md for why the store is shaped this way.
//
// Entries are the source of truth. account_balances is a maintained
// cache updated in the same transaction as the entries it summarises.
package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Store is a Postgres-backed ledger. Safe for concurrent use: all state
// lives in the database and every posting is one transaction.
type Store struct {
	db *sql.DB
}

// New wraps an already-open *sql.DB. The caller owns the pool's
// lifecycle (and its sizing); Store never closes it.
func New(db *sql.DB) *Store {
	return &Store{db: db}
}

// DB exposes the underlying pool for operational checks (ping, stats).
// Application code should use the Store methods, not raw SQL, so the
// ledger invariants stay in one place.
func (s *Store) DB() *sql.DB { return s.db }

// Ping verifies the database is reachable.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", MapError(err))
	}
	return nil
}

// OpenDB opens a database/sql pool for driverName (e.g. "pgx") and DSN,
// and pings it so configuration mistakes fail at startup, not on the
// first payment. If the driver is not compiled into the binary, the
// error says exactly how to fix that instead of surfacing database/sql's
// bare "unknown driver".
func OpenDB(driverName, dsn string) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("postgres DSN is empty (set PAYLEDGER_DATABASE_URL)")
	}
	if driverName == "" {
		driverName = "pgx"
	}
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		if strings.Contains(err.Error(), "unknown driver") {
			return nil, fmt.Errorf(
				"postgres driver %q is not compiled into this binary: "+
					"add the driver (go get github.com/jackc/pgx/v5) and rebuild with -tags pgxdriver; "+
					"see docs/postgres.md (original error: %w)", driverName, err)
		}
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	// A ledger pool should be bounded and recycle connections: an
	// unbounded pool turns a traffic spike into a database outage, and
	// very old connections outlive failovers and credential rotations.
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to postgres: %w", MapError(err))
	}
	return db, nil
}
