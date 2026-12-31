package ledger

// FX conversion (Day 10): converting between currencies as two
// balanced single-currency legs through FX clearing accounts,
// never as one mixed-currency transaction and never as a hidden
// adjustment to an amount.
//
// The shape, for converting A minor of EUR into B minor of USD:
//
//	EUR leg:  payer            -A
//	          fx clearing EUR  +A
//	USD leg:  fx clearing USD  -B
//	          payee            +B
//
// Why clearing accounts: every transaction in this ledger is
// single-currency and sums to zero (Day 1 invariant), and FX must
// not break that. The clearing pair is where the platform's FX
// position accumulates — the EUR clearing balance is what the
// platform took in, the USD clearing balance (negative) is what it
// paid out — so the spread/position is a visible balance someone
// can reconcile, not a number implied by two unrelated postings.
// The alternative shape (payer -A EUR, payee +B USD in one
// transaction) cannot sum to zero in any currency and would make
// conservation uncheckable; it is refused by construction here.
//
// Both legs move atomically or not at all: one journal record
// (transaction_with_fx) carries the quote snapshot, both amounts
// and both legs' entries, fsynced before any balance moves, and
// recovery recomputes B from the recorded rate and A — a tampered
// converted amount or a leg that does not match the quote is
// rejected instead of replayed. The quote's expiry is checked
// live, at conversion time; recovery does not re-litigate expiry
// (the quote was usable when it was used, and replay reproduces
// history), but it does re-check the quote's shape and validity
// window.
//
// Idempotency mirrors fees/reversals: the client key identifies
// one conversion. A retry with the same key and parameters
// returns the original conversion with duplicate=true and moves
// no money — including after the quote has expired, because the
// retry is asking about a conversion that already happened, not
// requesting a new one at a stale rate. The same key with
// different parameters is ErrFXKeyReused. The legs' transaction
// keys are namespaced ("fx:<key>:from" / "fx:<key>:to").
//
// The four accounts must be distinct. Clearing-from equal to the
// payer would net the debit away inside one account; clearing-to
// equal to the payee would blur the platform's FX position into
// the payee's receipts. Both are the hidden-adjustment failure
// this design exists to prevent (same reasoning as Day 9 fees).
//
// What is NOT wired yet is stated in docs/fx.md: no HTTP endpoint,
// no Postgres implementation, no rate feed (quotes are supplied
// by the caller), and no spread/markup model — the rate on the
// quote is the rate applied, exactly.
import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/fx"
	"github.com/bashmohandes-ahmed/payledger/internal/store"
)

var (
	// ErrFXSameAccount: payer, payee and the two clearing
	// accounts must be four distinct accounts.
	ErrFXSameAccount = errors.New("payer, payee and FX clearing accounts must be distinct")
	// ErrFXKeyReused: the idempotency key already identifies an
	// FX conversion with different parameters (or a transaction
	// is squatting in the FX key namespace).
	ErrFXKeyReused = errors.New("FX idempotency key already used with different parameters")
	// ErrUnknownFXConversion: no conversion with that ID here.
	ErrUnknownFXConversion = errors.New("unknown FX conversion")
)

// FXConversion is one applied conversion: the quote snapshot it
// was priced under, both amounts, and the two balanced legs that
// moved the money. FromEntries sum to zero in FromCurrency;
// ToEntries sum to zero in ToCurrency.
type FXConversion struct {
	ID              string
	FromTxID        string
	ToTxID          string
	IdempotencyKey  string // client FX key
	FromAccountID   string // payer, debited FromAmountMinor
	ToAccountID     string // payee, credited ToAmountMinor
	ClearingFromID  string // credited FromAmountMinor (from currency)
	ClearingToID    string // debited ToAmountMinor (to currency)
	Quote           fx.Quote
	FromAmountMinor int64
	ToAmountMinor   int64
	Rounding        fx.RoundingMode // resolved, never ""
	FromEntries     []Entry
	ToEntries       []Entry
	CreatedAt       time.Time
}

// ConvertFXRequest is one conversion. The quote carries the
// currency pair and rate; accounts must match those currencies,
// so a request can never disagree with itself about what moved.
type ConvertFXRequest struct {
	IdempotencyKey string
	FromAccountID  string
	ToAccountID    string
	ClearingFromID string
	ClearingToID   string
	AmountMinor    int64 // minor units of quote.FromCurrency, > 0
	Quote          fx.Quote
	Rounding       fx.RoundingMode
}

// FXTxKeys namespaces the two legs' transaction idempotency keys
// by the client's FX key.
func FXTxKeys(clientKey string) (fromKey, toKey string) {
	return "fx:" + clientKey + ":from", "fx:" + clientKey + ":to"
}

func fxEntriesFor(fromAccount, clearingFrom, clearingTo, toAccount string, fromAmount, toAmount int64) (fromEntries, toEntries []Entry) {
	fromEntries = []Entry{
		{Account: fromAccount, Amount: -fromAmount},
		{Account: clearingFrom, Amount: fromAmount},
	}
	toEntries = []Entry{
		{Account: clearingTo, Amount: -toAmount},
		{Account: toAccount, Amount: toAmount},
	}
	return fromEntries, toEntries
}

func sameFXRequest(c FXConversion, req ConvertFXRequest) bool {
	return c.FromAccountID == req.FromAccountID &&
		c.ToAccountID == req.ToAccountID &&
		c.ClearingFromID == req.ClearingFromID &&
		c.ClearingToID == req.ClearingToID &&
		c.FromAmountMinor == req.AmountMinor &&
		c.Rounding == normalizedRounding(req.Rounding) &&
		c.Quote.ID == req.Quote.ID &&
		c.Quote.FromCurrency == req.Quote.FromCurrency &&
		c.Quote.ToCurrency == req.Quote.ToCurrency &&
		c.Quote.Rate.Equal(req.Quote.Rate) &&
		c.Quote.Source == req.Quote.Source &&
		c.Quote.IssuedAt.Equal(req.Quote.IssuedAt) &&
		c.Quote.ExpiresAt.Equal(req.Quote.ExpiresAt)
}

func normalizedRounding(m fx.RoundingMode) fx.RoundingMode {
	if m == "" {
		return fx.RoundingHalfUp
	}
	return m
}

// ConvertFX prices req.AmountMinor under req.Quote at the
// ledger's clock and posts both legs atomically. A retry with
// the same key and parameters returns the original conversion
// with duplicate=true. The held-funds guard applies to the
// payer's debit exactly as in Post; the payer may otherwise go
// negative (Day 1 semantics — limits are Day 11).
func (l *Ledger) ConvertFX(req ConvertFXRequest) (FXConversion, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if req.IdempotencyKey == "" {
		return FXConversion{}, false, ErrEmptyIdempotencyKey
	}
	if id, ok := l.fxByKey[req.IdempotencyKey]; ok {
		c := l.fxConversions[id]
		if !sameFXRequest(*c, req) {
			return FXConversion{}, false, fmt.Errorf("%w: %s", ErrFXKeyReused, c.ID)
		}
		return *c, true, nil
	}
	fromKey, toKey := FXTxKeys(req.IdempotencyKey)
	if _, taken := l.byKey[fromKey]; taken {
		return FXConversion{}, false, fmt.Errorf("%w: key namespace collision", ErrFXKeyReused)
	}
	if _, taken := l.byKey[toKey]; taken {
		return FXConversion{}, false, fmt.Errorf("%w: key namespace collision", ErrFXKeyReused)
	}
	accounts := []string{req.FromAccountID, req.ToAccountID, req.ClearingFromID, req.ClearingToID}
	seen := map[string]bool{}
	for _, account := range accounts {
		if seen[account] {
			return FXConversion{}, false, fmt.Errorf(
				"%w: payer %q, payee %q, clearing-from %q, clearing-to %q",
				ErrFXSameAccount, req.FromAccountID, req.ToAccountID,
				req.ClearingFromID, req.ClearingToID)
		}
		seen[account] = true
	}
	// Price first: quote shape/expiry, amount, rounding, zero and
	// overflow are all decided before any account is touched.
	now := l.now()
	priced, err := req.Quote.Convert(req.AmountMinor, now, req.Rounding)
	if err != nil {
		return FXConversion{}, false, err
	}
	wantCurrency := map[string]string{
		req.FromAccountID:  req.Quote.FromCurrency,
		req.ClearingFromID: req.Quote.FromCurrency,
		req.ToAccountID:    req.Quote.ToCurrency,
		req.ClearingToID:   req.Quote.ToCurrency,
	}
	for _, account := range accounts {
		acc, ok := l.accounts[account]
		if !ok {
			return FXConversion{}, false, fmt.Errorf("%w: %s", ErrUnknownAccount, account)
		}
		if acc.Currency != wantCurrency[account] {
			return FXConversion{}, false, fmt.Errorf("%w: %s is %s, quote needs %s",
				ErrCurrencyMismatch, account, acc.Currency, wantCurrency[account])
		}
	}
	fromEntries, toEntries := fxEntriesFor(
		req.FromAccountID, req.ClearingFromID, req.ClearingToID, req.ToAccountID,
		priced.FromAmountMinor, priced.ToAmountMinor)

	touched := map[string]bool{}
	for _, account := range accounts {
		touched[account] = true
	}
	if err := l.expireDueLocked(now, touched); err != nil {
		return FXConversion{}, false, err
	}
	if held := l.heldLocked(req.FromAccountID); held > 0 &&
		l.balances[req.FromAccountID]-priced.FromAmountMinor < held {
		return FXConversion{}, false, fmt.Errorf(
			"%w: FX conversion would spend funds reserved by active holds on %s",
			ErrInsufficientAvailable, req.FromAccountID)
	}

	c := &FXConversion{
		ID:              fmt.Sprintf("fx_%06d", l.fxSeq+1),
		FromTxID:        fmt.Sprintf("tx_%06d", l.seq+1),
		ToTxID:          fmt.Sprintf("tx_%06d", l.seq+2),
		IdempotencyKey:  req.IdempotencyKey,
		FromAccountID:   req.FromAccountID,
		ToAccountID:     req.ToAccountID,
		ClearingFromID:  req.ClearingFromID,
		ClearingToID:    req.ClearingToID,
		Quote:           req.Quote,
		FromAmountMinor: priced.FromAmountMinor,
		ToAmountMinor:   priced.ToAmountMinor,
		Rounding:        priced.Rounding,
		FromEntries:     fromEntries,
		ToEntries:       toEntries,
		CreatedAt:       now,
	}
	if l.wal != nil {
		issued, expires := req.Quote.IssuedAt, req.Quote.ExpiresAt
		rec := store.Record{
			Type:            store.RecordTransactionWithFX,
			FXConversionID:  c.ID,
			AccountID:       c.FromAccountID,
			DestinationID:   c.ToAccountID,
			ClearingFromID:  c.ClearingFromID,
			ClearingToID:    c.ClearingToID,
			TxID:            c.FromTxID,
			SecondTxID:      c.ToTxID,
			IdempotencyKey:  c.IdempotencyKey,
			Currency:        c.Quote.FromCurrency,
			ToCurrency:      c.Quote.ToCurrency,
			Amount:          c.FromAmountMinor,
			ConvertedAmount: c.ToAmountMinor,
			QuoteID:         c.Quote.ID,
			QuoteSource:     c.Quote.Source,
			RateNumerator:   c.Quote.Rate.Numerator(),
			RateDenominator: c.Quote.Rate.Denominator(),
			Rounding:        string(c.Rounding),
			QuoteIssuedAt:   &issued,
			QuoteExpiresAt:  &expires,
			Entries:         toStoreEntries(fromEntries),
			ToEntries:       toStoreEntries(toEntries),
			Timestamp:       now,
		}
		if err := l.wal.Append(rec); err != nil {
			return FXConversion{}, false, fmt.Errorf("journal transaction_with_fx: %w", err)
		}
	}
	l.applyFXConversionLocked(c)
	return *c, false, nil
}

func toStoreEntries(entries []Entry) []store.Entry {
	out := make([]store.Entry, len(entries))
	for i, e := range entries {
		out[i] = store.Entry{Account: e.Account, Amount: e.Amount}
	}
	return out
}

// applyFXConversionLocked folds a validated conversion into
// memory: both legs join the journal as single-currency balanced
// transactions, balances move, the conversion is indexed by ID
// and client key. Caller holds mu (or is recovery).
func (l *Ledger) applyFXConversionLocked(c *FXConversion) {
	for _, e := range c.FromEntries {
		l.balances[e.Account] += e.Amount
	}
	for _, e := range c.ToEntries {
		l.balances[e.Account] += e.Amount
	}
	fromKey, toKey := FXTxKeys(c.IdempotencyKey)
	l.journal = append(l.journal,
		Transaction{
			ID: c.FromTxID, IdempotencyKey: fromKey,
			Currency:  c.Quote.FromCurrency,
			Entries:   append([]Entry(nil), c.FromEntries...),
			CreatedAt: c.CreatedAt,
		},
		Transaction{
			ID: c.ToTxID, IdempotencyKey: toKey,
			Currency:  c.Quote.ToCurrency,
			Entries:   append([]Entry(nil), c.ToEntries...),
			CreatedAt: c.CreatedAt,
		},
	)
	l.byKey[fromKey] = c.FromTxID
	l.byKey[toKey] = c.ToTxID
	l.fxConversions[c.ID] = c
	l.fxByKey[c.IdempotencyKey] = c.ID
	for _, txID := range []string{c.FromTxID, c.ToTxID} {
		if seq, err := parseTxSeq(txID); err == nil && seq > l.seq {
			l.seq = seq
		}
	}
	if seq, err := parseFXSeq(c.ID); err == nil && seq > l.fxSeq {
		l.fxSeq = seq
	}
}

// GetFXConversion returns one conversion by ID.
func (l *Ledger) GetFXConversion(conversionID string) (FXConversion, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.fxConversions[conversionID]
	if !ok {
		return FXConversion{}, fmt.Errorf("%w: %s", ErrUnknownFXConversion, conversionID)
	}
	return *c, nil
}

// applyRecoveredFX folds one transaction_with_fx record back
// into memory during recovery, re-checking every invariant the
// live path checked and recomputing the converted amount from
// the recorded rate snapshot. Quote expiry against the wall
// clock is not re-checked (see file comment); quote shape and
// validity window are.
func (l *Ledger) applyRecoveredFX(rec store.Record) error {
	if rec.FXConversionID == "" || rec.IdempotencyKey == "" ||
		rec.QuoteIssuedAt == nil || rec.QuoteExpiresAt == nil {
		return errors.New("transaction_with_fx record missing conversion id, idempotency key or quote times")
	}
	if _, dup := l.fxConversions[rec.FXConversionID]; dup {
		return fmt.Errorf("duplicate FX conversion %q in journal", rec.FXConversionID)
	}
	if _, dup := l.fxByKey[rec.IdempotencyKey]; dup {
		return fmt.Errorf("duplicate FX idempotency key %q in journal", rec.IdempotencyKey)
	}
	fromKey, toKey := FXTxKeys(rec.IdempotencyKey)
	if _, dup := l.byKey[fromKey]; dup {
		return fmt.Errorf("FX key %q collides with a transaction in journal", rec.IdempotencyKey)
	}
	if _, dup := l.byKey[toKey]; dup {
		return fmt.Errorf("FX key %q collides with a transaction in journal", rec.IdempotencyKey)
	}
	rate, err := fx.RateFromFraction(rec.RateNumerator, rec.RateDenominator)
	if err != nil {
		return err
	}
	quote := fx.Quote{
		ID:           rec.QuoteID,
		FromCurrency: rec.Currency,
		ToCurrency:   rec.ToCurrency,
		Rate:         rate,
		Source:       rec.QuoteSource,
		IssuedAt:     *rec.QuoteIssuedAt,
		ExpiresAt:    *rec.QuoteExpiresAt,
	}
	if err := quote.Validate(); err != nil {
		return err
	}
	accounts := []string{rec.AccountID, rec.DestinationID, rec.ClearingFromID, rec.ClearingToID}
	seen := map[string]bool{}
	for _, account := range accounts {
		if seen[account] {
			return fmt.Errorf("%w in journal: payer %q, payee %q, clearing-from %q, clearing-to %q",
				ErrFXSameAccount, rec.AccountID, rec.DestinationID,
				rec.ClearingFromID, rec.ClearingToID)
		}
		seen[account] = true
	}
	wantCurrency := map[string]string{
		rec.AccountID:      rec.Currency,
		rec.ClearingFromID: rec.Currency,
		rec.DestinationID:  rec.ToCurrency,
		rec.ClearingToID:   rec.ToCurrency,
	}
	for _, account := range accounts {
		acc, ok := l.accounts[account]
		if !ok {
			return fmt.Errorf("%w: %s in journal", ErrUnknownAccount, account)
		}
		if acc.Currency != wantCurrency[account] {
			return fmt.Errorf("%w: %s is %s in journal", ErrCurrencyMismatch, account, acc.Currency)
		}
	}
	rounding := fx.RoundingMode(rec.Rounding)
	converted, err := fx.ConvertMinor(rec.Amount, rec.Currency, rec.ToCurrency, rate, rounding)
	if err != nil {
		return err
	}
	if converted != rec.ConvertedAmount {
		return fmt.Errorf("transaction_with_fx record for %s converts to %d, rate computes %d",
			rec.FXConversionID, rec.ConvertedAmount, converted)
	}
	fromEntries, toEntries := fxEntriesFor(
		rec.AccountID, rec.ClearingFromID, rec.ClearingToID, rec.DestinationID,
		rec.Amount, converted)
	if !storeEntriesEqual(rec.Entries, fromEntries) ||
		!storeEntriesEqual(rec.ToEntries, toEntries) {
		return fmt.Errorf("transaction_with_fx record for %s does not match the FX legs", rec.FXConversionID)
	}
	if _, err := parseTxSeq(rec.TxID); err != nil {
		return err
	}
	if _, err := parseTxSeq(rec.SecondTxID); err != nil {
		return err
	}
	if _, err := parseFXSeq(rec.FXConversionID); err != nil {
		return err
	}
	l.applyFXConversionLocked(&FXConversion{
		ID:              rec.FXConversionID,
		FromTxID:        rec.TxID,
		ToTxID:          rec.SecondTxID,
		IdempotencyKey:  rec.IdempotencyKey,
		FromAccountID:   rec.AccountID,
		ToAccountID:     rec.DestinationID,
		ClearingFromID:  rec.ClearingFromID,
		ClearingToID:    rec.ClearingToID,
		Quote:           quote,
		FromAmountMinor: rec.Amount,
		ToAmountMinor:   converted,
		Rounding:        normalizedRounding(rounding),
		FromEntries:     fromEntries,
		ToEntries:       toEntries,
		CreatedAt:       rec.Timestamp,
	})
	return nil
}

func storeEntriesEqual(got []store.Entry, want []Entry) bool {
	if len(got) != len(want) {
		return false
	}
	for i, e := range want {
		if got[i].Account != e.Account || got[i].Amount != e.Amount {
			return false
		}
	}
	return true
}

func parseFXSeq(conversionID string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(conversionID, "fx_"))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("malformed FX conversion id %q in journal", conversionID)
	}
	return n, nil
}
