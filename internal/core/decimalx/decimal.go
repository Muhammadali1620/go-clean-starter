// Package decimalx bounds every decimal that comes from outside the process.
//
// shopspring/decimal accepts any exponent up to ±2^31 ("1e2000000000" is 12 bytes), and the first
// arithmetic on such a value (Round, Cmp, Equal, String, a database write) computes 10^|exponent
// difference| as a big.Int: gigabytes and minutes of CPU. Parsing a long digit string is quadratic
// too. So every outside decimal is checked here before any arithmetic on it:
//
//   - CheckDecimalBounds checks a parsed value using only its exponent and coefficient size;
//   - ParseDecimal bounds the text length before parsing, then checks the value (THE parser of
//     outside decimal text; a guard test refuses decimal.NewFromString anywhere else);
//   - Decimal is the request DTO type whose JSON, text and parameter decoding goes through
//     ParseDecimal (utils.BindAndValidate also walks every request with utils.CheckDecimalsIn).
package decimalx

import (
	"errors"
	"math/big"

	"github.com/shopspring/decimal"
)

// The bounds of an outside decimal.
const (
	// MinDecimalExponent and MaxDecimalExponent bound the exponent.
	MinDecimalExponent = -20
	MaxDecimalExponent = 20
	// MaxDecimalDigits bounds the number of digits of the coefficient.
	MaxDecimalDigits = 40
	// MaxDecimalTextLen bounds the text ParseDecimal parses: a sign, 40 digits, a point and an
	// exponent fit with room to spare.
	MaxDecimalTextLen = 64

	// maxCoefficientBits: every coefficient below 10^40 has at most 133 bits (10^40 < 2^133).
	maxCoefficientBits = 133
)

// MaxMoneyUnits is the sanity cap of one money amount in whole units, used by the money_* request
// tags. A project changes it to its own largest legitimate amount.
const MaxMoneyUnits int64 = 100_000_000

// Decimal bound errors. Their text never echoes the value.
var (
	ErrDecimalOutOfBounds = errors.New("number out of bounds")
	ErrDecimalInvalid     = errors.New("not a number")
)

// CheckDecimalBounds reports whether d is inside the bounds: an exponent from MinDecimalExponent
// to MaxDecimalExponent and a coefficient of at most MaxDecimalDigits digits. It performs no
// decimal arithmetic: it reads the exponent, copies the coefficient (linear in its size), refuses
// one of more than 133 bits by its bit length, and compares one of exactly 133 bits with 10^40.
func CheckDecimalBounds(d decimal.Decimal) error {
	exp := d.Exponent()
	if exp < MinDecimalExponent || exp > MaxDecimalExponent {
		return ErrDecimalOutOfBounds
	}
	coef := d.Coefficient()
	switch bits := coef.BitLen(); {
	case bits > maxCoefficientBits:
		return ErrDecimalOutOfBounds
	case bits == maxCoefficientBits: // [2^132, 2^133) straddles 10^40: compare exactly
		limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(MaxDecimalDigits), nil)
		if coef.CmpAbs(limit) >= 0 {
			return ErrDecimalOutOfBounds
		}
	}
	return nil
}

// ParseDecimal is THE parser of decimal text that came from outside: a text longer than
// MaxDecimalTextLen is out of bounds before it is parsed, a text that is not a number is
// ErrDecimalInvalid, and the parsed value is checked with CheckDecimalBounds.
func ParseDecimal(s string) (decimal.Decimal, error) {
	if len(s) > MaxDecimalTextLen {
		return decimal.Decimal{}, ErrDecimalOutOfBounds
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Decimal{}, ErrDecimalInvalid
	}
	if err := CheckDecimalBounds(d); err != nil {
		return decimal.Decimal{}, err
	}
	return d, nil
}

// HasAtMostTwoDecimals reports whether d has at most two decimal places. A value outside the
// bounds is false before any arithmetic. THE two-decimals check: a guard test refuses local copies.
func HasAtMostTwoDecimals(d decimal.Decimal) bool {
	if CheckDecimalBounds(d) != nil {
		return false
	}
	return d.Equal(d.Round(2))
}

// MaxMoney is MaxMoneyUnits as a decimal.
func MaxMoney() decimal.Decimal {
	return decimal.NewFromInt(MaxMoneyUnits)
}

// Decimal is a decimal of a request DTO. Decoding accepts what decimal.Decimal accepts (a JSON
// number or a JSON string; null leaves the value unchanged) but parses through ParseDecimal, so a
// long or out-of-bounds number is refused before any parse cost or arithmetic. Encoding and every
// other method are the embedded decimal.Decimal's (JSON output is a string).
type Decimal struct {
	decimal.Decimal
}

// NewDecimal wraps d (tests and fixtures).
func NewDecimal(d decimal.Decimal) Decimal { return Decimal{Decimal: d} }

// UnmarshalJSON mirrors decimal.Decimal.UnmarshalJSON: "null" is a no-op, surrounding quotes are
// removed, the rest is parsed by ParseDecimal.
func (d *Decimal) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	if len(data) > MaxDecimalTextLen+2 {
		return ErrDecimalOutOfBounds
	}
	s := string(data)
	if len(s) > 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	v, err := ParseDecimal(s)
	if err != nil {
		return err
	}
	d.Decimal = v
	return nil
}

// UnmarshalText mirrors decimal.Decimal.UnmarshalText (text decoders).
func (d *Decimal) UnmarshalText(text []byte) error {
	v, err := ParseDecimal(string(text))
	if err != nil {
		return err
	}
	d.Decimal = v
	return nil
}

// UnmarshalParam decodes a query, path or form parameter (echo.BindUnmarshaler).
func (d *Decimal) UnmarshalParam(param string) error {
	return d.UnmarshalText([]byte(param))
}

// Ptr returns a pointer to the embedded decimal, nil for a nil d (an optional request field).
func (d *Decimal) Ptr() *decimal.Decimal {
	if d == nil {
		return nil
	}
	return &d.Decimal
}
