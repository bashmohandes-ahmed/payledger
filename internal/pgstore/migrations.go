package pgstore

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Migration files are embedded in the binary: the schema a build
// expects travels with the build, so "which migrations does this
// version need?" never depends on files lying next to the executable.
//
//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrationLockKey serialises concurrent migrators (e.g. two instances
// starting at once) via a transaction-scoped advisory lock.
const migrationLockKey = 727_001

var migrationNameRE = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.(up|down)\.sql$`)

// Migration is one versioned schema change with its reverse.
type Migration struct {
	Version  int
	Name     string
	Up       string
	Down     string
	Checksum string // sha256 of Up, recorded when applied
}

// AppliedMigration is a row of schema_migrations.
type AppliedMigration struct {
	Version  int
	Name     string
	Checksum string
}

// Migrations returns the embedded migrations in version order.
func Migrations() ([]Migration, error) {
	return loadMigrations(migrationsFS)
}

// loadMigrations parses and pairs up/down files from fsys. Split from
// Migrations so tests can feed it synthetic filesystems.
func loadMigrations(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	byVersion := map[int]*Migration{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		version, name, direction, err := parseMigrationFilename(e.Name())
		if err != nil {
			return nil, err
		}
		body, err := fs.ReadFile(fsys, "migrations/"+e.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", e.Name(), err)
		}
		m, ok := byVersion[version]
		if !ok {
			m = &Migration{Version: version, Name: name}
			byVersion[version] = m
		}
		if m.Name != name {
			return nil, fmt.Errorf("migration %04d has mismatched names %q and %q", version, m.Name, name)
		}
		if direction == "up" {
			m.Up = string(body)
			sum := sha256.Sum256(body)
			m.Checksum = hex.EncodeToString(sum[:])
		} else {
			m.Down = string(body)
		}
	}

	versions := make([]int, 0, len(byVersion))
	for v := range byVersion {
		versions = append(versions, v)
	}
	sort.Ints(versions)

	out := make([]Migration, 0, len(versions))
	for _, v := range versions {
		m := byVersion[v]
		if strings.TrimSpace(m.Up) == "" || strings.TrimSpace(m.Down) == "" {
			return nil, fmt.Errorf("migration %04d_%s needs both a non-empty up and down file", m.Version, m.Name)
		}
		out = append(out, *m)
	}
	return out, nil
}

// parseMigrationFilename splits "0001_accounts.up.sql" into its parts.
func parseMigrationFilename(filename string) (version int, name, direction string, err error) {
	m := migrationNameRE.FindStringSubmatch(filename)
	if m == nil {
		return 0, "", "", fmt.Errorf("migration filename %q does not match NNNN_name.(up|down).sql", filename)
	}
	version, err = strconv.Atoi(m[1])
	if err != nil || version <= 0 {
		return 0, "", "", fmt.Errorf("migration filename %q has a bad version", filename)
	}
	return version, m[2], m[3], nil
}

// PlanMigrations returns the migrations still to apply, in order, given
// what the database says is applied. It refuses (ErrMigrationDrift) if
// an applied migration's checksum no longer matches the embedded file,
// or if the database has a version this binary does not know — both
// mean the binary and the database disagree about history, and
// guessing would corrupt the ledger's schema quietly.
func PlanMigrations(all []Migration, applied []AppliedMigration) ([]Migration, error) {
	appliedByVersion := make(map[int]AppliedMigration, len(applied))
	for _, a := range applied {
		appliedByVersion[a.Version] = a
	}
	known := make(map[int]bool, len(all))
	var pending []Migration
	for _, m := range all {
		known[m.Version] = true
		if a, ok := appliedByVersion[m.Version]; ok {
			if a.Checksum != m.Checksum {
				return nil, fmt.Errorf("%w: %04d_%s", ErrMigrationDrift, m.Version, m.Name)
			}
			continue
		}
		pending = append(pending, m)
	}
	for _, a := range applied {
		if !known[a.Version] {
			return nil, fmt.Errorf("%w: database has unknown migration %04d_%s (newer binary?)",
				ErrMigrationDrift, a.Version, a.Name)
		}
	}
	return pending, nil
}

// PlanDown returns applied migrations to roll back to reach
// targetVersion (0 = everything), newest first.
func PlanDown(all []Migration, applied []AppliedMigration, targetVersion int) ([]Migration, error) {
	byVersion := make(map[int]Migration, len(all))
	for _, m := range all {
		byVersion[m.Version] = m
	}
	var out []Migration
	for _, a := range applied {
		if a.Version <= targetVersion {
			continue
		}
		m, ok := byVersion[a.Version]
		if !ok {
			return nil, fmt.Errorf("%w: cannot roll back unknown migration %04d_%s",
				ErrMigrationDrift, a.Version, a.Name)
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version > out[j].Version })
	return out, nil
}

const queryCreateMigrationsTable = `
	CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INT PRIMARY KEY,
		name       TEXT NOT NULL,
		checksum   TEXT NOT NULL,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`

// MigrationStatus reports applied and pending migrations. A database
// with no schema_migrations table yet reports everything pending.
func (s *Store) MigrationStatus(ctx context.Context) (applied []AppliedMigration, pending []Migration, err error) {
	all, err := Migrations()
	if err != nil {
		return nil, nil, err
	}
	applied, err = s.appliedMigrations(ctx)
	if err != nil {
		return nil, nil, err
	}
	pending, err = PlanMigrations(all, applied)
	if err != nil {
		return nil, nil, err
	}
	return applied, pending, nil
}

// CheckMigrated fails if any migration is pending. The server calls
// this at startup instead of auto-migrating: schema changes are an
// operator action (payledger-migrate), not a side effect of a process
// starting.
func (s *Store) CheckMigrated(ctx context.Context) error {
	_, pending, err := s.MigrationStatus(ctx)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		names := make([]string, len(pending))
		for i, m := range pending {
			names[i] = fmt.Sprintf("%04d_%s", m.Version, m.Name)
		}
		return fmt.Errorf("%w: pending migrations %s", ErrSchemaMissing, strings.Join(names, ", "))
	}
	return nil
}

// Migrate applies every pending migration, each in its own transaction
// together with its schema_migrations row, and returns the versions
// applied by this call. Running it when up to date is a no-op.
func (s *Store) Migrate(ctx context.Context) ([]int, error) {
	_, pending, err := s.MigrationStatus(ctx)
	if err != nil {
		return nil, err
	}
	var done []int
	for _, m := range pending {
		if err := s.applyMigration(ctx, m, true); err != nil {
			return done, err
		}
		done = append(done, m.Version)
	}
	return done, nil
}

// MigrateDown rolls back applied migrations above targetVersion,
// newest first, each in its own transaction. Down migrations destroy
// data by design (see the .down.sql files); the CLI requires an
// explicit flag to reach this.
func (s *Store) MigrateDown(ctx context.Context, targetVersion int) ([]int, error) {
	all, err := Migrations()
	if err != nil {
		return nil, err
	}
	applied, err := s.appliedMigrations(ctx)
	if err != nil {
		return nil, err
	}
	plan, err := PlanDown(all, applied, targetVersion)
	if err != nil {
		return nil, err
	}
	var done []int
	for _, m := range plan {
		if err := s.applyMigration(ctx, m, false); err != nil {
			return done, err
		}
		done = append(done, m.Version)
	}
	return done, nil
}

func (s *Store) appliedMigrations(ctx context.Context) ([]AppliedMigration, error) {
	if _, err := s.db.ExecContext(ctx, queryCreateMigrationsTable); err != nil {
		return nil, fmt.Errorf("ensure schema_migrations table: %w", MapError(err))
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT version, name, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", MapError(err))
	}
	defer rows.Close()

	var out []AppliedMigration
	for rows.Next() {
		var a AppliedMigration
		if err := rows.Scan(&a.Version, &a.Name, &a.Checksum); err != nil {
			return nil, fmt.Errorf("scan schema_migrations: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", MapError(err))
	}
	return out, nil
}

// applyMigration runs one migration (up or down) atomically: advisory
// lock, the SQL itself, and the bookkeeping row commit together or
// not at all. Postgres DDL is transactional, so a failed migration
// leaves the previous schema intact.
func (s *Store) applyMigration(ctx context.Context, m Migration, up bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration %04d: %w", m.Version, MapError(err))
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockKey); err != nil {
		return fmt.Errorf("lock for migration %04d: %w", m.Version, MapError(err))
	}
	if _, err := tx.ExecContext(ctx, queryCreateMigrationsTable); err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", MapError(err))
	}

	body, verb := m.Up, "apply"
	if !up {
		body, verb = m.Down, "roll back"
	}
	// No bound parameters: the whole file goes as one statement batch,
	// which pgx and lib/pq both accept for parameter-free SQL.
	if _, err := tx.ExecContext(ctx, body); err != nil {
		return fmt.Errorf("%s migration %04d_%s: %w", verb, m.Version, m.Name, MapError(err))
	}
	if up {
		_, err = tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
			m.Version, m.Name, m.Checksum)
	} else {
		_, err = tx.ExecContext(ctx,
			`DELETE FROM schema_migrations WHERE version = $1`, m.Version)
	}
	if err != nil {
		return fmt.Errorf("record migration %04d: %w", m.Version, MapError(err))
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration %04d: %w", m.Version, MapError(err))
	}
	return nil
}
