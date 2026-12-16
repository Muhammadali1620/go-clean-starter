package utils_test

import (
	"runtime"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/decimalx"
	"new_project/internal/core/server"
)

// The decimal rules registered in the validator (dgt, dgte, dlte, cents and the money
// aliases).

type ruleMoneyReq struct {
	Pos  decimalx.Decimal  `json:"pos" validate:"money_pos"`
	Zero decimalx.Decimal  `json:"zero" validate:"money"`
	Cap  *decimalx.Decimal `json:"cap" validate:"omitempty,cents,money_cap"`
	Pct  decimalx.Decimal  `json:"pct" validate:"dgte=0,dlte=100,cents"`
	Gt   decimalx.Decimal  `json:"gt" validate:"dgt=-1.5,dlte=1,cents"`
}

func ruleDec(s string) decimalx.Decimal { return decimalx.NewDecimal(decimal.RequireFromString(s)) }

func ruleValid() ruleMoneyReq {
	return ruleMoneyReq{Pos: ruleDec("1"), Zero: ruleDec("0"), Pct: ruleDec("50"), Gt: ruleDec("0")}
}

// ruleMessage validates and returns the message ("" = valid).
func ruleMessage(t *testing.T, v any) string {
	t.Helper()
	err := server.NewCustomValidator().Validate(v)
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestDecimalRules_Boundaries(t *testing.T) {
	t.Parallel()
	require.Empty(t, ruleMessage(t, ruleValid()))
	cases := []struct {
		name string
		mut  func(r *ruleMoneyReq)
		want string // "" = valid
	}{
		{"money_pos 0.01", func(r *ruleMoneyReq) { r.Pos = ruleDec("0.01") }, ""},
		{"money_pos 0", func(r *ruleMoneyReq) { r.Pos = ruleDec("0") }, "field 'pos' must be greater than 0"},
		{"money_pos omitted (zero value)", func(r *ruleMoneyReq) { r.Pos = decimalx.Decimal{} }, "field 'pos' must be greater than 0"},
		{"money_pos -0.01", func(r *ruleMoneyReq) { r.Pos = ruleDec("-0.01") }, "field 'pos' must be greater than 0"},
		{"money_pos cap", func(r *ruleMoneyReq) { r.Pos = ruleDec("100000000") }, ""},
		{"money_pos cap+0.01", func(r *ruleMoneyReq) { r.Pos = ruleDec("100000000.01") }, "field 'pos' cannot exceed 100000000"},
		{"money_pos 3 decimals", func(r *ruleMoneyReq) { r.Pos = ruleDec("1.005") }, "field 'pos' must have at most 2 decimal places"},
		{"money_pos trailing zeros", func(r *ruleMoneyReq) { r.Pos = ruleDec("1.5000") }, ""},
		{"money 0", func(r *ruleMoneyReq) { r.Zero = ruleDec("0") }, ""},
		{"money -0.01", func(r *ruleMoneyReq) { r.Zero = ruleDec("-0.01") }, "field 'zero' must be at least 0"},
		{"money cap+0.01", func(r *ruleMoneyReq) { r.Zero = ruleDec("100000000.01") }, "field 'zero' cannot exceed 100000000"},
		{"money_cap nil skipped", func(r *ruleMoneyReq) { r.Cap = nil }, ""},
		{"money_cap pointer at the cap", func(r *ruleMoneyReq) { d := ruleDec("100000000"); r.Cap = &d }, ""},
		{"money_cap pointer above", func(r *ruleMoneyReq) { d := ruleDec("100000000.01"); r.Cap = &d }, "field 'cap' cannot exceed 100000000"},
		{"money_cap pointer negative passes the cap", func(r *ruleMoneyReq) { d := ruleDec("-5"); r.Cap = &d }, ""},
		{"percent 100", func(r *ruleMoneyReq) { r.Pct = ruleDec("100") }, ""},
		{"percent 100.01", func(r *ruleMoneyReq) { r.Pct = ruleDec("100.01") }, "field 'pct' cannot exceed 100"},
		{"percent -0.01", func(r *ruleMoneyReq) { r.Pct = ruleDec("-0.01") }, "field 'pct' must be at least 0"},
		{"dgt=-1.5 at -1.5", func(r *ruleMoneyReq) { r.Gt = ruleDec("-1.5") }, "field 'gt' must be greater than -1.5"},
		{"dgt=-1.5 at -1.49", func(r *ruleMoneyReq) { r.Gt = ruleDec("-1.49") }, ""},
	}
	for _, tc := range cases {
		r := ruleValid()
		tc.mut(&r)
		msg := ruleMessage(t, r)
		if tc.want == "" {
			assert.Empty(t, msg, tc.name)
			continue
		}
		assert.Contains(t, msg, tc.want, tc.name)
	}
}

// The message never carries the value.
func TestDecimalRules_NoEcho(t *testing.T) {
	t.Parallel()
	r := ruleValid()
	r.Pos = ruleDec("123456789.987")
	msg := ruleMessage(t, r)
	require.NotEmpty(t, msg)
	assert.NotContains(t, msg, "123456789")
	assert.NotContains(t, msg, "987")
}

type ruleBadParam struct {
	D decimalx.Decimal `json:"d" validate:"dgte=abc"`
}

type ruleWrongType struct {
	N int `json:"n" validate:"dgte=0"`
}

// An unparsable parameter or a non-decimal field fails the rule (fail closed).
func TestDecimalRules_FailClosed(t *testing.T) {
	t.Parallel()
	assert.Contains(t, ruleMessage(t, ruleBadParam{D: ruleDec("5")}), "field 'd' must be at least abc")
	assert.Contains(t, ruleMessage(t, ruleWrongType{N: 5}), "field 'n' must be at least 0")
}

// ruleAllocBytes measures the bytes allocated by fn (TotalAlloc delta). The counter is process-wide,
// so a test that uses it does not call t.Parallel(): it runs while every
// parallel test of the package is paused, and the bounds asserted are orders of magnitude.
func ruleAllocBytes(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A value outside the decimal bounds is refused before any comparison (which would rescale it).
func TestDecimalRules_OutOfBoundsWithoutArithmetic(t *testing.T) {
	for _, d := range []decimal.Decimal{decimal.New(1, -1_000_000), decimal.New(1, 1_000_000)} {
		r := ruleValid()
		r.Pct = decimalx.NewDecimal(d)
		v := server.NewCustomValidator()
		require.NoError(t, v.Validate(ruleValid()), "warm the validator's struct cache outside the measurement")
		var err error
		b := ruleAllocBytes(func() { err = v.Validate(r) })
		assert.Error(t, err)
		assert.Less(t, b, uint64(64<<10), "exponent %d: %d bytes", d.Exponent(), b)
	}
}
