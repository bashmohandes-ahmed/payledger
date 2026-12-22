package money

import (
	"errors"
	"testing"
)

func TestParseFormatRoundTrip(t *testing.T) {
	cases := []struct {
		in       string
		currency string
		minor    int64
		out      string
	}{
		{"25.00", "EUR", 2500, "25.00"},
		{"25.5", "EUR", 2550, "25.50"}, // short fraction is padded, not scaled wrong
		{"25", "USD", 2500, "25.00"},
		{"0.01", "GBP", 1, "0.01"},
		{"0", "EUR", 0, "0.00"},
		{"-25.00", "EUR", -2500, "-25.00"},
		{"-0.05", "EUR", -5, "-0.05"},
		{"1000000.99", "USD", 100000099, "1000000.99"},
		// Zero-decimal: minor unit is the yen itself.
		{"500", "JPY", 500, "500"},
		{"-12000", "KRW", -12000, "-12000"},
		// Three-decimal dinars.
		{"1.234", "KWD", 1234, "1.234"},
		{"1.2", "BHD", 1200, "1.200"},
		{"0.001", "KWD", 1, "0.001"},
	}
	for _, c := range cases {
		got, err := ParseMinor(c.in, c.currency)
		if err != nil {
			t.Errorf("ParseMinor(%q, %s): %v", c.in, c.currency, err)
			continue
		}
		if got != c.minor {
			t.Errorf("ParseMinor(%q, %s) = %d, want %d", c.in, c.currency, got, c.minor)
		}
		s, err := FormatMinor(got, c.currency)
		if err != nil {
			t.Errorf("FormatMinor(%d, %s): %v", got, c.currency, err)
		} else if s != c.out {
			t.Errorf("FormatMinor(%d, %s) = %q, want %q", got, c.currency, s, c.out)
		}
	}
}

func TestParseRejectsBadInput(t *testing.T) {
	cases := []struct {
		in       string
		currency string
		want     error
	}{
		{"", "EUR", ErrInvalidAmount},
		{"-", "EUR", ErrInvalidAmount},
		{"+25.00", "EUR", ErrInvalidAmount},
		{".5", "EUR", ErrInvalidAmount},
		{"25.", "EUR", ErrInvalidAmount},
		{"1e3", "EUR", ErrInvalidAmount},      // no float-style exponent notation
		{"1,000.00", "EUR", ErrInvalidAmount}, // no thousands separators
		{"25.00 ", "EUR", ErrInvalidAmount},
		{"abc", "EUR", ErrInvalidAmount},
		{"99999999999999999999.00", "EUR", ErrInvalidAmount}, // overflows int64
		// Excess precision: never silently round money.
		{"25.001", "EUR", ErrExcessPrecision},
		{"25.000", "EUR", ErrExcessPrecision},
		{"500.0", "JPY", ErrExcessPrecision},
		{"1.2345", "KWD", ErrExcessPrecision},
	}
	for _, c := range cases {
		_, err := ParseMinor(c.in, c.currency)
		if !errors.Is(err, c.want) {
			t.Errorf("ParseMinor(%q, %s) err = %v, want %v", c.in, c.currency, err, c.want)
		}
	}
}

func TestValidateCurrency(t *testing.T) {
	for _, ok := range []string{"EUR", "USD", "JPY", "KWD", "EGP"} {
		if err := ValidateCurrency(ok); err != nil {
			t.Errorf("ValidateCurrency(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "EU", "EURO", "eur", "Eur", "E1R", "EU ", "XXX", "BTC"} {
		if err := ValidateCurrency(bad); !errors.Is(err, ErrInvalidCurrency) {
			t.Errorf("ValidateCurrency(%q) err = %v, want ErrInvalidCurrency", bad, err)
		}
	}
}

func TestExponent(t *testing.T) {
	for currency, want := range map[string]int{"EUR": 2, "JPY": 0, "KRW": 0, "KWD": 3, "BHD": 3} {
		got, err := Exponent(currency)
		if err != nil || got != want {
			t.Errorf("Exponent(%s) = %d, %v; want %d", currency, got, err, want)
		}
	}
	if _, err := Exponent("XXX"); !errors.Is(err, ErrInvalidCurrency) {
		t.Errorf("Exponent(XXX) err = %v, want ErrInvalidCurrency", err)
	}
}
