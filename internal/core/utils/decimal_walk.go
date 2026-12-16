package utils

import (
	"reflect"
	"sync"

	"github.com/shopspring/decimal"

	"new_project/internal/core/decimalx"
)

// maxDecimalWalkDepth bounds the reflection walk of CheckDecimalsIn.
const maxDecimalWalkDepth = 32

var (
	decimalType     = reflect.TypeOf(decimal.Decimal{})
	decimalTypeHits sync.Map // reflect.Type -> bool: can a value of this type hold a decimal
)

// CheckDecimalsIn checks every decimal.Decimal reachable from v (pointers, structs with their
// exported and embedded fields (an embedded struct of an unexported type included), slices, arrays, map keys and values, interfaces) with
// decimalx.CheckDecimalBounds. decimal.NullDecimal and decimalx.Decimal are covered through their exported
// Decimal field. Whether a type can hold a decimal at all is decided once per type and cached, so a
// request without decimals costs one map lookup. A structure deeper than 32 levels is refused.
func CheckDecimalsIn(v any) error {
	if v == nil {
		return nil
	}
	return checkDecimalValue(reflect.ValueOf(v), 0)
}

func checkDecimalValue(v reflect.Value, depth int) error {
	if !v.IsValid() {
		return nil
	}
	if depth > maxDecimalWalkDepth {
		return decimalx.ErrDecimalOutOfBounds
	}
	t := v.Type()
	if t == decimalType {
		if !v.CanInterface() {
			return nil // reached only through an unexported field: no decoder sets it
		}
		return decimalx.CheckDecimalBounds(v.Interface().(decimal.Decimal))
	}
	if v.Kind() != reflect.Interface && !mayHoldDecimal(t) {
		return nil
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return nil
		}
		return checkDecimalValue(v.Elem(), depth+1)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if !walkedField(t.Field(i)) {
				continue
			}
			if err := checkDecimalValue(v.Field(i), depth+1); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if err := checkDecimalValue(v.Index(i), depth+1); err != nil {
				return err
			}
		}
	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			if err := checkDecimalValue(it.Key(), depth+1); err != nil {
				return err
			}
			if err := checkDecimalValue(it.Value(), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// walkedField: an exported field, or an embedded one even of an unexported type (encoding/json
// promotes the exported fields of an embedded struct whatever the struct's own name).
func walkedField(f reflect.StructField) bool {
	return f.IsExported() || f.Anonymous
}

// mayHoldDecimal reports (cached) whether a value of type t can contain a decimal.Decimal reachable
// by CheckDecimalsIn. Interfaces count as possible holders (their dynamic value is walked).
func mayHoldDecimal(t reflect.Type) bool {
	if hit, ok := decimalTypeHits.Load(t); ok {
		return hit.(bool)
	}
	hit := typeMayHoldDecimal(t, map[reflect.Type]bool{})
	decimalTypeHits.Store(t, hit)
	return hit
}

func typeMayHoldDecimal(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == decimalType {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return typeMayHoldDecimal(t.Elem(), seen)
	case reflect.Map:
		return typeMayHoldDecimal(t.Key(), seen) || typeMayHoldDecimal(t.Elem(), seen)
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if walkedField(f) && typeMayHoldDecimal(f.Type, seen) {
				return true
			}
		}
	}
	return false
}
