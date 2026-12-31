// Package fx is PayLedger's foreign-exchange conversion core
// (Day 10): rate quotes with expiry, and exact conversion between
// minor units of two currencies.
//
// The rules are the ledger's rules, applied to rates:
//
//   - Floats never touch money, and they never touch rates either.
//     A rate is an exact rational (numerator/denominator as
//     big.Int), parsed digit by digit from a decimal string.
//     "1.085" is 217/200 exactly, not 1.08499999999999996447…,
//     so a conversion can be recomputed years later and land on
//     the same minor unit — which journal recovery relies on.
//   - A quote expires. Converting at a stale rate is how a ledger
//     quietly loses money on every transaction, so Convert refuses
//     an expired (or not-yet-issued) quote instead of honouring
//     it, and quotes may not be issued with a validity window
//     longer than MaxQuoteValidity in the first place.
//   - Rounding is explicit. amount × rate rarely lands on a whole
//     minor unit of the target currency; which way the fraction
//     goes is a stated mode (half-up, floor, ceil), recorded on
//     the conversion, never an accident of a float cast.
//   - Nothing vanishes. A conversion whose result would be zero
//     minor units (a tiny amount at a floor rounding) is refused,
//     not posted as a debit with no credit. Overflow past int64
//     minor units is refused, never wrapped.
//   - Same-currency "conversion" is refused. It is a plain
//     transfer wearing an FX costume, and letting it through would
//     let a rate of 1.0 hide in the FX audit trail.
//
// Currency exponents come from internal/money: converting
// 100.00 EUR (10000 minor, exponent 2) to JPY (exponent 0) at
// 160.5 yields 16050 minor, because the exponent difference is
// part of the arithmetic, not a formatting afterthought.
//
// What this package is not: a rate feed. Quotes are values a
// caller supplies (from whatever provider they trust); fetching,
// caching and provider failover belong to a later integration and
// are not claimed here. The ledger side — conversion as balanced
// entries through FX clearing accounts — is internal/ledger/fx.go.
package fx

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/bashmohandes-ahmed/payledger/internal/money"
)

var (
	// ErrInvalidRate: the rate string is not a positive decimal
	// within the accepted precision/magnitude bounds.
	ErrInvalidRate = errors.New("invalid FX rate")
	// ErrInvalidQuote: the quote itself is malformed — bad
	// currency, same-currency pair, missing id/source, or an
	// expiry window that is empty or implausibly long.
	ErrInvalidQuote = errors.New("invalid FX quote")
	// ErrQuoteExpired: conversion attempted at or after expiry.
	ErrQuoteExpired = errors.New("FX quote expired")
	// ErrQuoteNotYetValid: conversion attempted before issuance
	// (a clock-skew or replayed-future-quote smell; refused
	// rather than honoured early).
	ErrQuoteNotYetValid = errors.New("FX quote not yet valid")
	// ErrInvalidAmount: conversion amount must be positive minor
	// units. Direction is expressed by the quote's from/to, not
	// by a sign.
	ErrInvalidAmount = errors.New("FX amount must be positive")
	// ErrConversionTooSmall: the exact result rounds to zero
	// minor units. Refused so money cannot debit into nothing.
	ErrConversionTooSmall = errors.New("FX conversion rounds to zero minor units")
	// ErrConversionOverflow: the result does not fit int64 minor
	// units. Refused, never wrapped.
	ErrConversionOverflow = errors.New("FX conversion overflows int64 minor units")
	// ErrInvalidRounding: unknown rounding mode.
	ErrInvalidRounding = errors.New("invalid FX rounding mode")
)

// MaxQuoteValidity bounds how long a quote may live. FX rates move
// in seconds; an hour is already generous for a quote a caller
// fetched and is about to use, and a longer window is almost
// certainly a bug (or an attempt to lock in a stale rate).
const MaxQuoteValidity = time.Hour

// Rate precision/magnitude bounds. Twelve fractional digits covers
// every published FX rate with room to spare; the integer-part cap
// covers the weakest real currencies (USD/VND ≈ 26,000) by orders
// of magnitude while keeping numerator sizes sane.
const (
	maxRateFractionDigits = 12
	maxRateIntegerDigits  = 9 // rate < 1e9
)

// RoundingMode decides how a fractional minor unit lands. Amounts
// are always positive here, so floor is toward zero and ceil is
// away from it; there are no sign cases to argue about.
type RoundingMode string

const (
	// RoundingHalfUp: nearest, halves away from zero. The empty
	// mode means half-up; conversions record the resolved mode.
	RoundingHalfUp RoundingMode = "half_up"
	// RoundingFloor: truncate. The receiver never gets a fraction
	// rounded up in their favour.
	RoundingFloor RoundingMode = "floor"
	// RoundingCeil: any fraction rounds up to a whole minor unit.
	RoundingCeil RoundingMode = "ceil"
)

func (m RoundingMode) normalized() RoundingMode {
	if m == "" {
		return RoundingHalfUp
	}
	return m
}

func (m RoundingMode) Validate() error {
	switch m {
	case "", RoundingHalfUp, RoundingFloor, RoundingCeil:
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrInvalidRounding, string(m))
	}
}

// Rate is an exact rational exchange rate: 1 major unit of the
// from-currency buys Rate major units of the to-currency. The zero
// Rate is invalid and rejected everywhere it is used.
type Rate struct {
	num *big.Int // > 0
	den *big.Int // > 0, coprime with num
}

// ParseRate parses a positive decimal string ("1.085", "160.5",
// "0.00042") into an exact rational. Exponent notation, signs,
// thousands separators and bare "." are rejected — the same
// strictness as money.ParseMinor, for the same reason: anything a
// float parser would silently swallow is a client bug to surface.
func ParseRate(s string) (Rate, error) {
	if s == "" {
		return Rate{}, fmt.Errorf("%w: empty", ErrInvalidRate)
	}
	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if intPart == "" || !isDigits(intPart) {
		return Rate{}, fmt.Errorf("%w: %q", ErrInvalidRate, s)
	}
	if len(intPart) > maxRateIntegerDigits {
		return Rate{}, fmt.Errorf("%w: %q exceeds maximum rate magnitude", ErrInvalidRate, s)
	}
	if hasDot {
		if fracPart == "" || !isDigits(fracPart) {
			return Rate{}, fmt.Errorf("%w: %q", ErrInvalidRate, s)
		}
		if len(fracPart) > maxRateFractionDigits {
			return Rate{}, fmt.Errorf(
				"%w: %q has more than %d fractional digits", ErrInvalidRate, s, maxRateFractionDigits)
		}
	}
	num, ok := new(big.Int).SetString(intPart+fracPart, 10)
	if !ok || num.Sign() <= 0 {
		return Rate{}, fmt.Errorf("%w: %q is not positive", ErrInvalidRate, s)
	}
	den := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(fracPart))), nil)
	return rateFromRat(new(big.Rat).SetFrac(num, den)), nil
}

// RateFromFraction rebuilds a Rate from a recorded
// numerator/denominator pair — the journal-snapshot path, where
// the exact rational was stored as decimal strings. Both must be
// positive integers; the pair is reduced to lowest terms.
func RateFromFraction(numerator, denominator string) (Rate, error) {
	num, ok := new(big.Int).SetString(numerator, 10)
	if !ok || num.Sign() <= 0 {
		return Rate{}, fmt.Errorf("%w: numerator %q", ErrInvalidRate, numerator)
	}
	den, ok := new(big.Int).SetString(denominator, 10)
	if !ok || den.Sign() <= 0 {
		return Rate{}, fmt.Errorf("%w: denominator %q", ErrInvalidRate, denominator)
	}
	return rateFromRat(new(big.Rat).SetFrac(num, den)), nil
}

func rateFromRat(r *big.Rat) Rate {
	return Rate{num: new(big.Int).Set(r.Num()), den: new(big.Int).Set(r.Denom())}
}

func (r Rate) valid() bool {
	return r.num != nil && r.den != nil && r.num.Sign() > 0 && r.den.Sign() > 0
}

// Numerator and Denominator expose the exact rational as decimal
// strings, for journal snapshots and audit records.
func (r Rate) Numerator() string {
	if !r.valid() {
		return ""
	}
	return r.num.String()
}

func (r Rate) Denominator() string {
	if !r.valid() {
		return ""
	}
	return r.den.String()
}

// Inverse is the exact reciprocal rate (to→from). It is exact
// because the rate is a rational: inverting 217/200 gives 200/217,
// not a rounded decimal that would drift on a round trip.
func (r Rate) Inverse() Rate {
	if !r.valid() {
		return Rate{}
	}
	return Rate{num: new(big.Int).Set(r.den), den: new(big.Int).Set(r.num)}
}

// Equal reports exact rational equality (1.085 == 1085/1000).
func (r Rate) Equal(other Rate) bool {
	if !r.valid() || !other.valid() {
		return false
	}
	return r.num.Cmp(other.num) == 0 && r.den.Cmp(other.den) == 0
}

// String renders the rate as a decimal when it terminates within
// the accepted precision, else as "num/den" — never as a rounded
// decimal pretending to be exact.
func (r Rate) String() string {
	if !r.valid() {
		return "<invalid rate>"
	}
	rat := new(big.Rat).SetFrac(r.num, r.den)
	if s, ok := rat.FloatString(maxRateFractionDigits), true; ok {
		// FloatString rounds; only use it if it round-trips.
		if back, err := ParseRate(strings.TrimRight(strings.TrimRight(s, "0"), ".")); err == nil && back.Equal(r) {
			return strings.TrimRight(strings.TrimRight(s, "0"), ".")
		}
	}
	return r.num.String() + "/" + r.den.String()
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(s) > 0
}

// Quote is one priced conversion offer: at Rate, from FromCurrency
// to ToCurrency, valid [IssuedAt, ExpiresAt). Source names where
// the rate came from (a provider, a desk, "manual") so an auditor
// can ask the right party about a number; it is required, because
// an unattributed rate in a journal is unanswerable later.
type Quote struct {
	ID           string
	FromCurrency string
	ToCurrency   string
	Rate         Rate
	Source       string
	IssuedAt     time.Time
	ExpiresAt    time.Time
}

// Validate checks the quote's shape without any clock: real,
// distinct currencies, a valid rate, attribution, and a sane
// validity window. Shared by the live path and journal recovery.
func (q Quote) Validate() error {
	if strings.TrimSpace(q.ID) == "" {
		return fmt.Errorf("%w: missing quote id", ErrInvalidQuote)
	}
	if err := money.ValidateCurrency(q.FromCurrency); err != nil {
		return fmt.Errorf("%w: from currency: %v", ErrInvalidQuote, err)
	}
	if err := money.ValidateCurrency(q.ToCurrency); err != nil {
		return fmt.Errorf("%w: to currency: %v", ErrInvalidQuote, err)
	}
	if q.FromCurrency == q.ToCurrency {
		return fmt.Errorf("%w: same-currency pair %s", ErrInvalidQuote, q.FromCurrency)
	}
	if !q.Rate.valid() {
		return fmt.Errorf("%w: missing or invalid rate", ErrInvalidQuote)
	}
	if strings.TrimSpace(q.Source) == "" {
		return fmt.Errorf("%w: missing rate source", ErrInvalidQuote)
	}
	if q.IssuedAt.IsZero() || q.ExpiresAt.IsZero() {
		return fmt.Errorf("%w: issued/expiry times are required", ErrInvalidQuote)
	}
	if !q.ExpiresAt.After(q.IssuedAt) {
		return fmt.Errorf("%w: expiry %s is not after issuance %s",
			ErrInvalidQuote, q.ExpiresAt, q.IssuedAt)
	}
	if q.ExpiresAt.Sub(q.IssuedAt) > MaxQuoteValidity {
		return fmt.Errorf("%w: validity window %s exceeds maximum %s",
			ErrInvalidQuote, q.ExpiresAt.Sub(q.IssuedAt), MaxQuoteValidity)
	}
	return nil
}

// CheckUsableAt is Validate plus the clock: the quote must be
// issued and unexpired at now. Expiry is exclusive — at exactly
// ExpiresAt the quote is dead, the usual [issued, expires)
// convention, so "valid for 60s" never stretches to 61.
func (q Quote) CheckUsableAt(now time.Time) error {
	if err := q.Validate(); err != nil {
		return err
	}
	if now.Before(q.IssuedAt) {
		return fmt.Errorf("%w: quote %s issued at %s, now %s",
			ErrQuoteNotYetValid, q.ID, q.IssuedAt, now)
	}
	if !now.Before(q.ExpiresAt) {
		return fmt.Errorf("%w: quote %s expired at %s, now %s",
			ErrQuoteExpired, q.ID, q.ExpiresAt, now)
	}
	return nil
}

// Conversion is the priced result of converting one amount under
// one quote, with everything needed to audit or recompute it:
// both amounts, the exact rate, the rounding mode that was
// applied, and when.
type Conversion struct {
	QuoteID         string
	FromCurrency    string
	ToCurrency      string
	FromAmountMinor int64
	ToAmountMinor   int64
	Rate            Rate
	Rounding        RoundingMode // resolved, never ""
	ConvertedAt     time.Time
}

// Convert prices amountMinor (minor units of FromCurrency) into
// minor units of ToCurrency under this quote at time now:
//
//	toMinor = round(amountMinor × rate × 10^(expTo − expFrom))
//
// computed in exact rational arithmetic (big.Int), so the only
// rounding is the one the mode names. Refuses expired/unissued
// quotes, non-positive amounts, zero results and int64 overflow.
func (q Quote) Convert(amountMinor int64, now time.Time, rounding RoundingMode) (Conversion, error) {
	if err := rounding.Validate(); err != nil {
		return Conversion{}, err
	}
	if err := q.CheckUsableAt(now); err != nil {
		return Conversion{}, err
	}
	toMinor, err := ConvertMinor(amountMinor, q.FromCurrency, q.ToCurrency, q.Rate, rounding)
	if err != nil {
		return Conversion{}, err
	}
	return Conversion{
		QuoteID:         q.ID,
		FromCurrency:    q.FromCurrency,
		ToCurrency:      q.ToCurrency,
		FromAmountMinor: amountMinor,
		ToAmountMinor:   toMinor,
		Rate:            q.Rate,
		Rounding:        rounding.normalized(),
		ConvertedAt:     now,
	}, nil
}

// ConvertMinor is the pure arithmetic under Convert, without the
// quote clock — the function journal recovery uses to recompute a
// recorded conversion from its rate snapshot and prove the journal
// was not tampered with. Same refusals for amount/zero/overflow.
func ConvertMinor(amountMinor int64, fromCurrency, toCurrency string, rate Rate, rounding RoundingMode) (int64, error) {
	if err := rounding.Validate(); err != nil {
		return 0, err
	}
	if amountMinor <= 0 {
		return 0, fmt.Errorf("%w: %d", ErrInvalidAmount, amountMinor)
	}
	if fromCurrency == toCurrency {
		return 0, fmt.Errorf("%w: same-currency pair %s", ErrInvalidQuote, fromCurrency)
	}
	expFrom, err := money.Exponent(fromCurrency)
	if err != nil {
		return 0, fmt.Errorf("%w: from currency: %v", ErrInvalidQuote, err)
	}
	expTo, err := money.Exponent(toCurrency)
	if err != nil {
		return 0, fmt.Errorf("%w: to currency: %v", ErrInvalidQuote, err)
	}
	if !rate.valid() {
		return 0, fmt.Errorf("%w: missing or invalid rate", ErrInvalidQuote)
	}

	// exact = amount × num/den × 10^(expTo-expFrom), kept as a
	// single numerator/denominator pair so rounding sees the true
	// remainder exactly once.
	num := new(big.Int).Mul(big.NewInt(amountMinor), rate.num)
	den := new(big.Int).Set(rate.den)
	if diff := expTo - expFrom; diff > 0 {
		num.Mul(num, pow10(diff))
	} else if diff < 0 {
		den.Mul(den, pow10(-diff))
	}

	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(num, den, remainder)
	switch rounding.normalized() {
	case RoundingFloor:
		// Truncation is already the answer (all positive).
	case RoundingCeil:
		if remainder.Sign() > 0 {
			quotient.Add(quotient, big.NewInt(1))
		}
	case RoundingHalfUp:
		// remainder/den >= 1/2  <=>  2*remainder >= den.
		if new(big.Int).Lsh(remainder, 1).Cmp(den) >= 0 {
			quotient.Add(quotient, big.NewInt(1))
		}
	}
	if quotient.Sign() == 0 {
		return 0, fmt.Errorf("%w: %d %s at rate %s",
			ErrConversionTooSmall, amountMinor, fromCurrency, rate.String())
	}
	if !quotient.IsInt64() {
		return 0, fmt.Errorf("%w: %d %s at rate %s",
			ErrConversionOverflow, amountMinor, fromCurrency, rate.String())
	}
	return quotient.Int64(), nil
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}
