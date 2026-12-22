// Package money converts between human decimal strings and the integer
// minor units the ledger stores. Floats never touch money: "25.00" EUR is
// parsed digit by digit into 2500, so there is no rounding drift to explain
// to an auditor later.
package money

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var (
	ErrInvalidCurrency = errors.New("invalid currency code")
	ErrInvalidAmount   = errors.New("invalid amount")
	ErrExcessPrecision = errors.New("amount has more precision than the currency allows")
)

// exponents maps ISO 4217 codes we explicitly support to their minor-unit
// exponent (number of decimal digits). Most currencies use 2; a handful use
// 0 (JPY, KRW, ...) or 3 (KWD, BHD, ...). Anything not listed here is
// rejected rather than guessed — silently assuming 2 for a currency that
// actually uses 0 would misstate every amount by a factor of 100.
var exponents = map[string]int{
	// Two-decimal currencies (the common case).
	"USD": 2, "EUR": 2, "GBP": 2, "CHF": 2, "CAD": 2, "AUD": 2,
	"NZD": 2, "SEK": 2, "NOK": 2, "DKK": 2, "PLN": 2, "CZK": 2,
	"HUF": 2, "RON": 2, "BGN": 2, "HRK": 2, "TRY": 2, "ZAR": 2,
	"MXN": 2, "BRL": 2, "ARS": 2, "INR": 2, "CNY": 2, "HKD": 2,
	"SGD": 2, "AED": 2, "SAR": 2, "QAR": 2, "ILS": 2, "EGP": 2,
	"NGN": 2, "KES": 2, "MAD": 2, "TND": 2, "PKR": 2, "BDT": 2,
	"THB": 2, "MYR": 2, "IDR": 2, "PHP": 2, "RUB": 2, "UAH": 2,
	// Zero-decimal currencies: the minor unit is the major unit.
	"JPY": 0, "KRW": 0, "VND": 0, "CLP": 0, "ISK": 0, "UGX": 0,
	// Three-decimal currencies.
	"KWD": 3, "BHD": 3, "OMR": 3, "JOD": 3, "IQD": 3, "LYD": 3,
}

// Exponent returns the minor-unit exponent for a currency code.
func Exponent(currency string) (int, error) {
	if err := ValidateCurrency(currency); err != nil {
		return 0, err
	}
	exp, ok := exponents[currency]
	if !ok {
		return 0, fmt.Errorf("%w: %s is not a supported currency", ErrInvalidCurrency, currency)
	}
	return exp, nil
}

// ValidateCurrency checks that a code is a well-formed ISO 4217 alpha-3 code
// (three uppercase ASCII letters) and one we know the exponent for. Lowercase
// is rejected rather than normalised: "eur" in a request is a client bug, and
// quietly fixing it hides that bug until it matters.
func ValidateCurrency(currency string) error {
	if len(currency) != 3 {
		return fmt.Errorf("%w: %q", ErrInvalidCurrency, currency)
	}
	for _, r := range currency {
		if r < 'A' || r > 'Z' {
			return fmt.Errorf("%w: %q", ErrInvalidCurrency, currency)
		}
	}
	if _, ok := exponents[currency]; !ok {
		return fmt.Errorf("%w: %s is not a supported currency", ErrInvalidCurrency, currency)
	}
	return nil
}

// ParseMinor converts a decimal string like "25.00" into minor units using the
// currency's exponent. It accepts an optional leading '-' (debits are
// negative in this ledger) and rejects anything a float parser would have
// silently swallowed: exponent notation, thousands separators, a bare ".",
// or more fractional digits than the currency allows.
func ParseMinor(s string, currency string) (int64, error) {
	exp, err := Exponent(currency)
	if err != nil {
		return 0, err
	}
	return ParseMinorExp(s, exp)
}

// ParseMinorExp is ParseMinor with an explicit exponent, for callers that
// already resolved the currency.
func ParseMinorExp(s string, exp int) (int64, error) {
	if exp < 0 || exp > 6 {
		return 0, fmt.Errorf("%w: exponent %d out of range", ErrInvalidAmount, exp)
	}
	orig := s
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	} else if strings.HasPrefix(s, "+") {
		return 0, fmt.Errorf("%w: %q (leading + not accepted)", ErrInvalidAmount, orig)
	}
	if s == "" {
		return 0, fmt.Errorf("%w: %q", ErrInvalidAmount, orig)
	}

	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if intPart == "" || !isDigits(intPart) {
		return 0, fmt.Errorf("%w: %q", ErrInvalidAmount, orig)
	}
	if hasDot {
		if fracPart == "" || !isDigits(fracPart) {
			return 0, fmt.Errorf("%w: %q", ErrInvalidAmount, orig)
		}
		if len(fracPart) > exp {
			// Trailing zeros beyond the exponent carry no value, but
			// accepting "25.000" for EUR invites clients to send amounts
			// they computed with floats. Reject and make them be exact.
			return 0, fmt.Errorf("%w: %q for exponent %d", ErrExcessPrecision, orig, exp)
		}
	}
	// Right-pad the fraction to the exponent: "25.5" EUR is 2550, not 255.
	fracPart += strings.Repeat("0", exp-len(fracPart))

	// Parse whole and fraction separately and combine with overflow checks
	// instead of concatenating strings, which would hide overflow in ParseInt
	// only until the value no longer fits.
	whole, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %q", ErrInvalidAmount, orig)
	}
	var frac int64
	if fracPart != "" {
		frac, err = strconv.ParseInt(fracPart, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: %q", ErrInvalidAmount, orig)
		}
	}
	scale := int64(1)
	for i := 0; i < exp; i++ {
		scale *= 10
	}
	if whole > (1<<63-1-frac)/scale {
		return 0, fmt.Errorf("%w: %q overflows int64 minor units", ErrInvalidAmount, orig)
	}
	v := whole*scale + frac
	if neg {
		v = -v
	}
	return v, nil
}

// FormatMinor renders minor units back as a decimal string with exactly the
// currency's number of fractional digits: 2500 EUR -> "25.00", 500 JPY ->
// "500", 1234 KWD -> "1.234".
func FormatMinor(v int64, currency string) (string, error) {
	exp, err := Exponent(currency)
	if err != nil {
		return "", err
	}
	return FormatMinorExp(v, exp), nil
}

// FormatMinorExp is FormatMinor with an explicit exponent.
func FormatMinorExp(v int64, exp int) string {
	if exp == 0 {
		return strconv.FormatInt(v, 10)
	}
	neg := v < 0
	// Work on the magnitude as uint64 so math.MinInt64 doesn't overflow.
	mag := uint64(v)
	if neg {
		mag = uint64(-(v + 1)) + 1
	}
	scale := uint64(1)
	for i := 0; i < exp; i++ {
		scale *= 10
	}
	whole := mag / scale
	frac := mag % scale
	s := fmt.Sprintf("%d.%0*d", whole, exp, frac)
	if neg {
		return "-" + s
	}
	return s
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}
