// Package ledger implements a double-entry payment ledger.
//
// Invariants:
//   - Every transaction's entries sum to zero (money is conserved).
//   - Amounts are integer minor units (cents); floats never touch money.
//   - Idempotency keys make retries safe: a key applies at most once.
//   - The journal is append-only; corrections are reversing entries.
package ledger

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	ErrUnbalanced      = errors.New("entries do not sum to zero")
	ErrUnknownAccount  = errors.New("unknown account")
	ErrAccountExists   = errors.New("account already exists")
	ErrCurrencyMismatch = errors.New("currency mismatch")
	ErrEmptyEntries    = errors.New("transaction has no entries")
	ErrZeroAmount      = errors.New("entry amount must be non-zero")
)

type Account struct {
	ID       string
	Currency string
}

type Entry struct {
	Account string `json:"account"`
	Amount  int64  `json:"amount"` // minor units; negative = debit out
}

type Transaction struct {
	ID             string
	IdempotencyKey string
	Currency       string
	Entries        []Entry
	CreatedAt      time.Time
}

type Ledger struct {
	mu       sync.Mutex
	accounts map[string]Account
	balances map[string]int64
	journal  []Transaction
	byKey    map[string]string // idempotency key -> transaction ID
	seq      int
}

func New() *Ledger {
	return &Ledger{
		accounts: map[string]Account{},
		balances: map[string]int64{},
		byKey:    map[string]string{},
	}
}

func (l *Ledger) OpenAccount(id, currency string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.accounts[id]; ok {
		return ErrAccountExists
	}
	l.accounts[id] = Account{ID: id, Currency: currency}
	return nil
}

// Post applies a balanced transaction exactly once per idempotency key.
// A duplicate key returns the original transaction ID with duplicate=true.
func (l *Ledger) Post(key, currency string, entries []Entry) (txID string, duplicate bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if id, ok := l.byKey[key]; ok {
		return id, true, nil
	}
	if len(entries) == 0 {
		return "", false, ErrEmptyEntries
	}
	var sum int64
	for _, e := range entries {
		if e.Amount == 0 {
			return "", false, ErrZeroAmount
		}
		acc, ok := l.accounts[e.Account]
		if !ok {
			return "", false, fmt.Errorf("%w: %s", ErrUnknownAccount, e.Account)
		}
		if acc.Currency != currency {
			return "", false, fmt.Errorf("%w: %s is %s", ErrCurrencyMismatch, e.Account, acc.Currency)
		}
		sum += e.Amount
	}
	if sum != 0 {
		return "", false, ErrUnbalanced
	}
	l.seq++
	tx := Transaction{
		ID:             fmt.Sprintf("tx_%06d", l.seq),
		IdempotencyKey: key,
		Currency:       currency,
		Entries:        append([]Entry(nil), entries...),
		CreatedAt:      time.Now().UTC(),
	}
	for _, e := range entries {
		l.balances[e.Account] += e.Amount
	}
	l.journal = append(l.journal, tx)
	l.byKey[key] = tx.ID
	return tx.ID, false, nil
}

func (l *Ledger) Balance(account string) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.accounts[account]; !ok {
		return 0, ErrUnknownAccount
	}
	return l.balances[account], nil
}

func (l *Ledger) JournalLen() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.journal)
}
