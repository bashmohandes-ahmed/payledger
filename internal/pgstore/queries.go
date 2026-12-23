package pgstore

import (
	"fmt"
	"strings"

	"github.com/bashmohandes-ahmed/payledger/internal/ledger"
)

// All SQL lives here as constants or small builders, so the exact
// statements the store runs can be reviewed (and unit-tested) in one
// place. Values are always bound parameters ($n), never interpolated:
// the only string building is placeholder numbering, which depends on
// counts, not on user data.

const (
	// Insert account; DO NOTHING lets the caller distinguish "created"
	// from "already existed" via rows affected, without a race-prone
	// SELECT-then-INSERT.
	queryInsertAccount = `
		INSERT INTO accounts (id, currency) VALUES ($1, $2)
		ON CONFLICT (id) DO NOTHING`

	queryInsertBalanceRow = `
		INSERT INTO account_balances (account_id, currency, balance_minor)
		VALUES ($1, $2, 0)
		ON CONFLICT (account_id) DO NOTHING`

	queryGetAccount = `
		SELECT id, currency FROM accounts WHERE id = $1`

	// The heart of exactly-once posting: if the idempotency key is
	// already present, no row is inserted and RETURNING yields
	// nothing; the caller then reads back the original transaction ID.
	queryInsertTransaction = `
		INSERT INTO transactions (id, idempotency_key, currency, created_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING id`

	queryTransactionIDByKey = `
		SELECT id FROM transactions WHERE idempotency_key = $1`

	// Maintained-balance update. The upsert form also self-heals an
	// account whose balance row is missing (e.g. created by hand):
	// it inserts the row with the delta as its starting balance.
	queryApplyBalanceDelta = `
		INSERT INTO account_balances (account_id, currency, balance_minor, updated_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (account_id) DO UPDATE
		SET balance_minor = account_balances.balance_minor + EXCLUDED.balance_minor,
		    updated_at = now()`

	// LEFT JOIN so "unknown account" (no row) is distinguishable from
	// "known account, zero balance" (row with 0). COALESCE covers an
	// account whose balance row is missing.
	queryBalance = `
		SELECT COALESCE(b.balance_minor, 0)
		FROM accounts a
		LEFT JOIN account_balances b ON b.account_id = a.id
		WHERE a.id = $1`

	// Recompute from entries, the source of truth. The EXISTS guard
	// keeps unknown accounts an error rather than a silent zero.
	queryRecomputedBalance = `
		SELECT COALESCE(SUM(e.amount_minor), 0)
		FROM entries e
		WHERE e.account_id = $1`

	queryAccountExists = `SELECT EXISTS (SELECT 1 FROM accounts WHERE id = $1)`

	queryAllBalances = `
		SELECT a.id, a.currency, COALESCE(b.balance_minor, 0)
		FROM accounts a
		LEFT JOIN account_balances b ON b.account_id = a.id
		ORDER BY a.id`
)

// placeholders returns "$start, $start+1, ..., $start+n-1".
func placeholders(start, n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = fmt.Sprintf("$%d", start+i)
	}
	return strings.Join(parts, ", ")
}

// lockAccountsQuery builds the SELECT ... FOR UPDATE that locks every
// account a posting touches, in ID order (see distinctAccounts for why
// the order matters). Args are the account IDs in the same order.
func lockAccountsQuery(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	q := fmt.Sprintf(
		`SELECT id, currency FROM accounts WHERE id IN (%s) ORDER BY id FOR UPDATE`,
		placeholders(1, len(ids)))
	return q, args
}

// insertEntriesQuery builds one multi-row INSERT for all entries of a
// transaction: one round trip, and either every entry lands or (with
// the surrounding transaction) none does.
func insertEntriesQuery(txID string, entries []ledger.Entry) (string, []any) {
	var sb strings.Builder
	sb.WriteString(`INSERT INTO entries (transaction_id, account_id, amount_minor, position) VALUES `)
	args := make([]any, 0, len(entries)*4)
	for i, e := range entries {
		if i > 0 {
			sb.WriteString(", ")
		}
		fmt.Fprintf(&sb, "(%s)", placeholders(i*4+1, 4))
		args = append(args, txID, e.Account, e.Amount, i)
	}
	return sb.String(), args
}
