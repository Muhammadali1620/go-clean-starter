package utils_test

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/decimalx"
	"new_project/internal/core/utils"
)

// utils.CheckDecimalsIn, the walk utils.BindAndValidate runs over every bound request.

type walkInner struct {
	D decimal.Decimal
}

type walkEmbedded struct {
	E decimal.Decimal
}

type walkShapes struct {
	walkEmbedded
	Plain   decimal.Decimal
	Ptr     *decimal.Decimal
	Null    decimal.NullDecimal
	Req     decimalx.Decimal
	Nested  walkInner
	NestPtr *walkInner
	Slice   []decimal.Decimal
	Array   [2]decimal.Decimal
	Structs []walkInner
	MapVal  map[string]decimal.Decimal
	MapKey  map[decimal.Decimal]string
	Any     any
	Text    string
	hidden  decimal.Decimal //nolint:unused // unexported: never set by a decoder, not walked
}

func walkValidShapes() walkShapes {
	one := decimal.NewFromInt(1)
	return walkShapes{
		walkEmbedded: walkEmbedded{E: one}, Plain: one, Ptr: &one, Null: decimal.NewNullDecimal(one),
		Req: decimalx.NewDecimal(one), Nested: walkInner{one},
		NestPtr: &walkInner{one}, Slice: []decimal.Decimal{one}, Array: [2]decimal.Decimal{one, one},
		Structs: []walkInner{{one}}, MapVal: map[string]decimal.Decimal{"k": one},
		MapKey: map[decimal.Decimal]string{one: "v"}, Any: walkInner{one}, Text: "x",
	}
}

// TestDecimalWalk_CheckDecimalsIn_EveryShape: one out-of-bounds value (1e30) in each shape is refused; the
// valid tree passes; an unexported field is not walked; a deep structure is refused.
func TestDecimalWalk_CheckDecimalsIn_EveryShape(t *testing.T) {
	t.Parallel()
	bad := decimal.New(1, 30)
	require.NoError(t, utils.CheckDecimalsIn(walkValidShapes()))
	v := walkValidShapes()
	require.NoError(t, utils.CheckDecimalsIn(&v))

	mutations := map[string]func(*walkShapes){
		"embedded": func(s *walkShapes) { s.E = bad },
		"plain":    func(s *walkShapes) { s.Plain = bad },
		"pointer":  func(s *walkShapes) { s.Ptr = &bad },
		"null":     func(s *walkShapes) { s.Null = decimal.NewNullDecimal(bad) },
		"request":  func(s *walkShapes) { s.Req = decimalx.NewDecimal(bad) },
		"nested":   func(s *walkShapes) { s.Nested.D = bad },
		"nest ptr": func(s *walkShapes) { s.NestPtr = &walkInner{bad} },
		"slice":    func(s *walkShapes) { s.Slice = append(s.Slice, bad) },
		"array":    func(s *walkShapes) { s.Array[1] = bad },
		"structs":  func(s *walkShapes) { s.Structs = append(s.Structs, walkInner{bad}) },
		"map val":  func(s *walkShapes) { s.MapVal["x"] = bad },
		"map key":  func(s *walkShapes) { s.MapKey[bad] = "v" },
		"any":      func(s *walkShapes) { s.Any = &walkInner{bad} },
		"any map":  func(s *walkShapes) { s.Any = map[string]any{"a": []any{bad}} },
	}
	for name, mutate := range mutations {
		s := walkValidShapes()
		mutate(&s)
		assert.ErrorIs(t, utils.CheckDecimalsIn(&s), decimalx.ErrDecimalOutOfBounds, name)
	}

	s := walkValidShapes()
	s.hidden = bad
	assert.NoError(t, utils.CheckDecimalsIn(&s), "unexported fields are not walked")
	assert.NoError(t, utils.CheckDecimalsIn(nil))
	assert.NoError(t, utils.CheckDecimalsIn(struct{ A, B string }{"a", "b"}))

	var deep any = bad
	for i := 0; i < 40; i++ {
		deep = []any{deep}
	}
	assert.ErrorIs(t, utils.CheckDecimalsIn(deep), decimalx.ErrDecimalOutOfBounds, "depth cap")
}
