package fx

import (
	"errors"
	"math"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func quote(t *testing.T, from, to, rate string) Quote {
	t.Helper()
	r, err := ParseRate(rate)
	if err != nil {
		t.Fatalf("ParseRate(%q): %v", rate, err)
	}
	return Quote{
		ID: "q-1", FromCurrency: from, ToCurrency: to, Rate: r,
		Source: "test-feed", IssuedAt: t0, ExpiresAt: t0.Add(time.Minute),
	}
}

func TestParseRateExactRational(t *testing.T) {
	r, err := ParseRate("1.085")
	if err != nil {
		t.Fatal(err)
	}
	if r.Numerator() != "217" || r.Denominator() != "200" {
		t.Fatalf("1.085 = %s/%s, want 217/200", r.Numerator(), r.Denominator())
	}
	if r.String() != "1.085" {
		t.Fatalf("String() = %q", r.String())
	}
	whole, _ := ParseRate("160")
	if whole.String() != "160" || whole.Denominator() != "1" {
		t.Fatalf("160 = %s (%s/%s)", whole, whole.Numerator(), whole.Denominator())
	}
	small, _ := ParseRate("0.00042")
	if small.Numerator() != "21" || small.Denominator() != "50000" {
		t.Fatalf("0.00042 = %s/%s", small.Numerator(), small.Denominator())
	}
}

func TestParseRateRejects(t *testing.T) {
	for _, s := range []string{
		"", "0", "0.0", "-1.5", "+1.5", "1e3", "1,085", ".5", "1.",
		"abc", "1.2.3", " 1.5", "1.5 ", "0.1234567890123", // 13 frac digits
		"1234567890", // integer part too large
	} {
		if _, err := ParseRate(s); !errors.Is(err, ErrInvalidRate) {
			t.Errorf("ParseRate(%q) err = %v, want ErrInvalidRate", s, err)
		}
	}
}

func TestRateInverseIsExact(t *testing.T) {
	r, _ := ParseRate("1.085")
	inv := r.Inverse()
	if inv.Numerator() != "200" || inv.Denominator() != "217" {
		t.Fatalf("inverse = %s/%s", inv.Numerator(), inv.Denominator())
	}
	if !inv.Inverse().Equal(r) {
		t.Fatal("double inverse != original")
	}
	// Non-terminating decimal renders as a fraction, not a rounded lie.
	if inv.String() != "200/217" {
		t.Fatalf("inverse String() = %q", inv.String())
	}
}

func TestRateFromFraction(t *testing.T) {
	r, err := RateFromFraction("1085", "1000")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ParseRate("1.085")
	if !r.Equal(want) {
		t.Fatalf("%s != %s", r, want)
	}
	for _, pair := range [][2]string{{"0", "1"}, {"1", "0"}, {"-1", "2"}, {"x", "2"}, {"1", ""}} {
		if _, err := RateFromFraction(pair[0], pair[1]); !errors.Is(err, ErrInvalidRate) {
			t.Errorf("RateFromFraction%v err = %v", pair, err)
		}
	}
}

func TestConvertBasicSameExponent(t *testing.T) {
	// 100.00 EUR -> USD at 1.085 = 108.50 USD = 10850 minor.
	c, err := quote(t, "EUR", "USD", "1.085").Convert(10000, t0.Add(time.Second), "")
	if err != nil {
		t.Fatal(err)
	}
	if c.ToAmountMinor != 10850 || c.FromAmountMinor != 10000 {
		t.Fatalf("conversion = %+v", c)
	}
	if c.Rounding != RoundingHalfUp {
		t.Fatalf("rounding not resolved: %q", c.Rounding)
	}
}

func TestConvertExponentDifferences(t *testing.T) {
	// 100.00 EUR (10000 minor, exp 2) -> JPY (exp 0) at 160.5 = 16050.
	c, err := quote(t, "EUR", "JPY", "160.5").Convert(10000, t0, RoundingHalfUp)
	if err != nil {
		t.Fatal(err)
	}
	if c.ToAmountMinor != 16050 {
		t.Fatalf("EUR->JPY = %d, want 16050", c.ToAmountMinor)
	}
	// 16050 JPY -> EUR at the inverse rate returns 10000 exactly.
	inv := quote(t, "JPY", "EUR", "1")
	inv.Rate, _ = ParseRate("160.5")
	inv.Rate = inv.Rate.Inverse()
	back, err := inv.Convert(16050, t0, RoundingHalfUp)
	if err != nil {
		t.Fatal(err)
	}
	if back.ToAmountMinor != 10000 {
		t.Fatalf("JPY->EUR = %d, want 10000", back.ToAmountMinor)
	}
	// 10.000 KWD (10000 minor, exp 3) -> USD (exp 2) at 3.25 = 32.50.
	c, err = quote(t, "KWD", "USD", "3.25").Convert(10000, t0, RoundingHalfUp)
	if err != nil {
		t.Fatal(err)
	}
	if c.ToAmountMinor != 3250 {
		t.Fatalf("KWD->USD = %d, want 3250", c.ToAmountMinor)
	}
}

func TestConvertRoundingModes(t *testing.T) {
	// 1 minor at rate 2.5 -> exact 2.5 minor.
	q := quote(t, "EUR", "USD", "2.5")
	for mode, want := range map[RoundingMode]int64{
		RoundingHalfUp: 3, RoundingFloor: 2, RoundingCeil: 3,
	} {
		c, err := q.Convert(1, t0, mode)
		if err != nil {
			t.Fatal(err)
		}
		if c.ToAmountMinor != want {
			t.Errorf("mode %s: got %d want %d", mode, c.ToAmountMinor, want)
		}
	}
	// Below half: 1 minor at 2.4 -> 2.4.
	q = quote(t, "EUR", "USD", "2.4")
	for mode, want := range map[RoundingMode]int64{
		RoundingHalfUp: 2, RoundingFloor: 2, RoundingCeil: 3,
	} {
		c, _ := q.Convert(1, t0, mode)
		if c.ToAmountMinor != want {
			t.Errorf("2.4 mode %s: got %d want %d", mode, c.ToAmountMinor, want)
		}
	}
	// Exact division: ceil must not add a unit.
	q = quote(t, "EUR", "USD", "2")
	c, _ := q.Convert(3, t0, RoundingCeil)
	if c.ToAmountMinor != 6 {
		t.Errorf("exact ceil = %d, want 6", c.ToAmountMinor)
	}
	if _, err := q.Convert(3, t0, "bankers"); !errors.Is(err, ErrInvalidRounding) {
		t.Errorf("bad rounding err = %v", err)
	}
}

func TestConvertRefusesZeroResult(t *testing.T) {
	// 1 JPY minor at 0.006 EUR: exact 0.6 EUR minor -> floor = 0.
	q := quote(t, "JPY", "EUR", "0.006")
	if _, err := q.Convert(1, t0, RoundingFloor); !errors.Is(err, ErrConversionTooSmall) {
		t.Fatalf("floor-to-zero err = %v", err)
	}
	c, err := q.Convert(1, t0, RoundingCeil)
	if err != nil || c.ToAmountMinor != 1 {
		t.Fatalf("ceil = %+v, %v", c, err)
	}
}

func TestConvertRefusesBadAmountsAndOverflow(t *testing.T) {
	q := quote(t, "EUR", "USD", "1.085")
	for _, amt := range []int64{0, -100} {
		if _, err := q.Convert(amt, t0, ""); !errors.Is(err, ErrInvalidAmount) {
			t.Errorf("amount %d err = %v", amt, err)
		}
	}
	big := quote(t, "EUR", "USD", "2")
	if _, err := big.Convert(math.MaxInt64, t0, ""); !errors.Is(err, ErrConversionOverflow) {
		t.Errorf("overflow err = %v", err)
	}
	// Near-max amount at rate 1 converts exactly (big.Int path).
	one := quote(t, "EUR", "USD", "1")
	c, err := one.Convert(math.MaxInt64, t0, "")
	if err != nil || c.ToAmountMinor != math.MaxInt64 {
		t.Errorf("max at rate 1 = %+v, %v", c, err)
	}
}

func TestQuoteExpiryWindow(t *testing.T) {
	q := quote(t, "EUR", "USD", "1.085")
	if _, err := q.Convert(100, t0.Add(-time.Second), ""); !errors.Is(err, ErrQuoteNotYetValid) {
		t.Errorf("before issuance err = %v", err)
	}
	if _, err := q.Convert(100, t0, ""); err != nil {
		t.Errorf("at issuance err = %v", err)
	}
	if _, err := q.Convert(100, t0.Add(59*time.Second), ""); err != nil {
		t.Errorf("before expiry err = %v", err)
	}
	// Expiry is exclusive.
	if _, err := q.Convert(100, t0.Add(time.Minute), ""); !errors.Is(err, ErrQuoteExpired) {
		t.Errorf("at expiry err = %v", err)
	}
	if _, err := q.Convert(100, t0.Add(time.Hour), ""); !errors.Is(err, ErrQuoteExpired) {
		t.Errorf("after expiry err = %v", err)
	}
}

func TestQuoteValidation(t *testing.T) {
	base := quote(t, "EUR", "USD", "1.085")
	cases := map[string]func(*Quote){
		"missing id":        func(q *Quote) { q.ID = " " },
		"missing source":    func(q *Quote) { q.Source = "" },
		"same currency":     func(q *Quote) { q.ToCurrency = "EUR" },
		"bad from currency": func(q *Quote) { q.FromCurrency = "eur" },
		"unknown currency":  func(q *Quote) { q.ToCurrency = "XXX" },
		"zero rate":         func(q *Quote) { q.Rate = Rate{} },
		"zero times":        func(q *Quote) { q.IssuedAt = time.Time{} },
		"expiry before":     func(q *Quote) { q.ExpiresAt = q.IssuedAt },
		"window too long":   func(q *Quote) { q.ExpiresAt = q.IssuedAt.Add(2 * time.Hour) },
	}
	for name, mutate := range cases {
		q := base
		mutate(&q)
		if err := q.Validate(); !errors.Is(err, ErrInvalidQuote) {
			t.Errorf("%s: err = %v, want ErrInvalidQuote", name, err)
		}
	}
	// Exactly MaxQuoteValidity is allowed.
	q := base
	q.ExpiresAt = q.IssuedAt.Add(MaxQuoteValidity)
	if err := q.Validate(); err != nil {
		t.Errorf("max validity window rejected: %v", err)
	}
}

func TestConvertMinorPurePath(t *testing.T) {
	r, _ := ParseRate("1.085")
	got, err := ConvertMinor(10000, "EUR", "USD", r, RoundingHalfUp)
	if err != nil || got != 10850 {
		t.Fatalf("ConvertMinor = %d, %v", got, err)
	}
	if _, err := ConvertMinor(100, "EUR", "EUR", r, ""); !errors.Is(err, ErrInvalidQuote) {
		t.Errorf("same currency err = %v", err)
	}
	if _, err := ConvertMinor(100, "EUR", "USD", Rate{}, ""); !errors.Is(err, ErrInvalidQuote) {
		t.Errorf("zero rate err = %v", err)
	}
}
