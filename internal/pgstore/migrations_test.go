package pgstore

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

func TestEmbeddedMigrationsAreWellFormed(t *testing.T) {
	all, err := Migrations()
	if err != nil {
		t.Fatalf("Migrations: %v", err)
	}
	if len(all) != 6 {
		t.Fatalf("got %d migrations, want 6 (0001 core, 0002 balances/guard, 0003 outbox, 0004 holds, 0005 reversals, 0006 webhooks)", len(all))
	}
	for i, m := range all {
		if m.Version != i+1 {
			t.Fatalf("migration %d has version %d; versions must be sequential from 1", i, m.Version)
		}
		if strings.TrimSpace(m.Up) == "" || strings.TrimSpace(m.Down) == "" {
			t.Fatalf("migration %04d_%s has an empty up or down", m.Version, m.Name)
		}
		if len(m.Checksum) != 64 {
			t.Fatalf("migration %04d checksum %q is not a sha256 hex string", m.Version, m.Checksum)
		}
	}
	// The schema's load-bearing pieces, pinned so a careless edit to
	// the SQL is caught in review rather than in production.
	joined := all[0].Up + all[1].Up + all[2].Up + all[3].Up + all[4].Up + all[5].Up
	for _, want := range []string{
		"CREATE TABLE accounts",
		"CREATE TABLE transactions",
		"CREATE TABLE entries",
		"idempotency_key TEXT NOT NULL UNIQUE",
		"amount_minor   BIGINT NOT NULL CHECK (amount_minor <> 0)",
		"CREATE TABLE account_balances",
		"CREATE CONSTRAINT TRIGGER entries_must_balance",
		"DEFERRABLE INITIALLY DEFERRED",
		"CREATE TABLE outbox_events",
		"dedupe_key       TEXT NOT NULL UNIQUE",
		"WHERE published_at IS NULL AND dead_lettered_at IS NULL",
		"CREATE TABLE holds",
		"state                  TEXT NOT NULL DEFAULT 'active'",
		"capture_idempotency_key TEXT UNIQUE",
		"captured_amount_minor <= amount_minor",
		"WHERE state = 'active'",
		"CREATE TABLE reversals",
		"transaction_id          TEXT NOT NULL UNIQUE",
		"amount_minor            BIGINT NOT NULL CHECK (amount_minor > 0)",
		"full_remaining          BOOLEAN NOT NULL DEFAULT false",
		"CHECK (original_transaction_id <> transaction_id)",
		"CREATE TRIGGER reversals_within_original",
		"BEFORE INSERT ON reversals",
		"already_refunded + NEW.amount_minor > original_amount",
		"CREATE TABLE webhook_endpoints",
		"secret_ref  TEXT CHECK (secret_ref IS NULL OR secret_ref <> '')",
		"event_types TEXT[] NOT NULL DEFAULT '{}'",
		"CREATE TABLE webhook_deliveries",
		"REFERENCES webhook_endpoints(id) ON DELETE RESTRICT",
		"REFERENCES outbox_events(id) ON DELETE RESTRICT",
		"CHECK (status IN ('pending', 'delivered', 'failed', 'dead'))",
		"UNIQUE (endpoint_id, event_id)",
		"CHECK ((status = 'delivered') = (delivered_at IS NOT NULL))",
		"WHERE status IN ('pending', 'failed')",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("embedded migrations missing %q", want)
		}
	}
	if !strings.Contains(all[1].Down, "DROP TABLE IF EXISTS account_balances") {
		t.Fatal("0002 down must drop account_balances")
	}
	if !strings.Contains(all[2].Down, "DROP TABLE IF EXISTS outbox_events") {
		t.Fatal("0003 down must drop outbox_events")
	}
	if !strings.Contains(all[3].Down, "DROP TABLE IF EXISTS holds") {
		t.Fatal("0004 down must drop holds")
	}
	if !strings.Contains(all[4].Down, "DROP TABLE IF EXISTS reversals") ||
		!strings.Contains(all[4].Down, "DROP TRIGGER IF EXISTS reversals_within_original") {
		t.Fatal("0005 down must drop the reversal guard and table")
	}
	if !strings.Contains(all[5].Down, "DROP TABLE IF EXISTS webhook_deliveries") ||
		!strings.Contains(all[5].Down, "DROP TABLE IF EXISTS webhook_endpoints") {
		t.Fatal("0006 down must drop the webhook delivery log and endpoints")
	}
}

func TestParseMigrationFilename(t *testing.T) {
	v, name, dir, err := parseMigrationFilename("0003_outbox.up.sql")
	if err != nil || v != 3 || name != "outbox" || dir != "up" {
		t.Fatalf("parse = %d %q %q %v", v, name, dir, err)
	}
	for _, bad := range []string{
		"outbox.up.sql", "0003_outbox.sql", "0003_Outbox.up.sql",
		"0003_outbox.sideways.sql", "3_outbox.up.sql",
	} {
		if _, _, _, err := parseMigrationFilename(bad); err == nil {
			t.Fatalf("parseMigrationFilename(%q) should fail", bad)
		}
	}
}

func TestLoadMigrationsRejectsUnpairedFiles(t *testing.T) {
	fsys := fstest.MapFS{
		"migrations/0001_core.up.sql": {Data: []byte("CREATE TABLE t (id INT);")},
		// no down file: rollback would be improvised, refuse to load
	}
	if _, err := loadMigrations(fsys); err == nil {
		t.Fatal("unpaired migration should be rejected")
	}
}

func TestPlanMigrations(t *testing.T) {
	all := []Migration{
		{Version: 1, Name: "core", Up: "u1", Down: "d1", Checksum: "aaa"},
		{Version: 2, Name: "balances", Up: "u2", Down: "d2", Checksum: "bbb"},
	}

	pending, err := PlanMigrations(all, nil)
	if err != nil || len(pending) != 2 {
		t.Fatalf("fresh database: pending=%v err=%v", pending, err)
	}

	pending, err = PlanMigrations(all, []AppliedMigration{{Version: 1, Name: "core", Checksum: "aaa"}})
	if err != nil || len(pending) != 1 || pending[0].Version != 2 {
		t.Fatalf("one applied: pending=%v err=%v", pending, err)
	}

	// Edited-after-applying migration: drift, refuse.
	if _, err := PlanMigrations(all, []AppliedMigration{{Version: 1, Name: "core", Checksum: "EDITED"}}); !errors.Is(err, ErrMigrationDrift) {
		t.Fatalf("checksum drift err = %v", err)
	}
	// Database newer than binary: drift, refuse.
	if _, err := PlanMigrations(all, []AppliedMigration{{Version: 99, Name: "future", Checksum: "x"}}); !errors.Is(err, ErrMigrationDrift) {
		t.Fatalf("unknown applied version err = %v", err)
	}
}

func TestPlanDown(t *testing.T) {
	all := []Migration{
		{Version: 1, Name: "core", Up: "u1", Down: "d1", Checksum: "aaa"},
		{Version: 2, Name: "balances", Up: "u2", Down: "d2", Checksum: "bbb"},
	}
	applied := []AppliedMigration{
		{Version: 1, Name: "core", Checksum: "aaa"},
		{Version: 2, Name: "balances", Checksum: "bbb"},
	}
	plan, err := PlanDown(all, applied, 0)
	if err != nil || len(plan) != 2 || plan[0].Version != 2 || plan[1].Version != 1 {
		t.Fatalf("PlanDown to 0 = %v, %v; want newest first", plan, err)
	}
	plan, err = PlanDown(all, applied, 1)
	if err != nil || len(plan) != 1 || plan[0].Version != 2 {
		t.Fatalf("PlanDown to 1 = %v, %v", plan, err)
	}
	plan, err = PlanDown(all, applied, 2)
	if err != nil || len(plan) != 0 {
		t.Fatalf("PlanDown to current = %v, %v; want empty", plan, err)
	}
}
