package server

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/go-playground/validator/v10"
	"github.com/shopspring/decimal"

	"new_project/internal/core/decimalx"
	"new_project/internal/models"
)

// CustomValidator is echo's validator: go-playground rules plus the decimal rules below.
type CustomValidator struct {
	validator *validator.Validate
}

// NewCustomValidator returns the request validator.
func NewCustomValidator() *CustomValidator {
	v := validator.New()
	v.RegisterTagNameFunc(requestFieldName)
	registerDecimalRules(v)
	v.RegisterStructValidation(requiredLanguages, models.MultiLang{}, models.MultiLangText{})
	return &CustomValidator{validator: v}
}

// requiredLanguages reports every language of models.RequiredLanguages a multilingual text lacks, as a
// "required" failure of that language's field ("field 'uz' is required").
func requiredLanguages(sl validator.StructLevel) {
	var missing []models.Language
	switch v := sl.Current().Interface().(type) {
	case models.MultiLang:
		missing = v.MissingRequired()
	case models.MultiLangText:
		missing = v.MissingRequired()
	}
	for _, lang := range missing {
		sl.ReportError("", string(lang), string(lang), "required", "")
	}
}

// Request number limits. The builtin range tags (min, max, gt, gte, lt, lte) panic on a decimal,
// which is a struct, so a request decimal (decimalx.Decimal or *decimalx.Decimal) states its
// limits with these tags instead. Every comparison is exact decimal arithmetic.
//
//	dgt=<d>   greater than d          dgte=<d>  at least d          dlte=<d>  at most d
//	cents     at most two decimals (decimalx.HasAtMostTwoDecimals)
//	money     dgte=0,cents,dlte=MaxMoneyUnits   (an amount that may be zero)
//	money_pos dgt=0,cents,dlte=MaxMoneyUnits    (an amount that must be positive)
//	money_cap dlte=MaxMoneyUnits                (only the shared cap; sign and scale stated apart)
//
// The parameter is decimal text; an unparsable parameter, a value outside the decimal bounds or a
// field of another type fails the rule (fail closed). A guard test refuses a builtin range rule on
// a decimal and `required` on a non-pointer decimal (it never runs on a struct).
const (
	TagDecimalGT  = "dgt"
	TagDecimalGTE = "dgte"
	TagDecimalLTE = "dlte"
	TagCents      = "cents"
	TagMoney      = "money"
	TagMoneyPos   = "money_pos"
	TagMoneyCap   = "money_cap"
)

// MoneyAliases maps the money aliases to the rules they stand for.
var MoneyAliases = map[string]string{
	TagMoney:    fmt.Sprintf("%s=0,%s,%s=%d", TagDecimalGTE, TagCents, TagDecimalLTE, decimalx.MaxMoneyUnits),
	TagMoneyPos: fmt.Sprintf("%s=0,%s,%s=%d", TagDecimalGT, TagCents, TagDecimalLTE, decimalx.MaxMoneyUnits),
	TagMoneyCap: fmt.Sprintf("%s=%d", TagDecimalLTE, decimalx.MaxMoneyUnits),
}

func registerDecimalRules(v *validator.Validate) {
	compare := func(ok func(d, p decimal.Decimal) bool) validator.Func {
		return func(fl validator.FieldLevel) bool {
			d, valid := requestDecimal(fl.Field())
			if !valid {
				return false
			}
			p, err := decimalx.ParseDecimal(fl.Param())
			if err != nil {
				return false
			}
			return ok(d, p)
		}
	}
	rules := map[string]validator.Func{
		TagDecimalGT:  compare(func(d, p decimal.Decimal) bool { return d.GreaterThan(p) }),
		TagDecimalGTE: compare(func(d, p decimal.Decimal) bool { return d.GreaterThanOrEqual(p) }),
		TagDecimalLTE: compare(func(d, p decimal.Decimal) bool { return d.LessThanOrEqual(p) }),
		TagCents: func(fl validator.FieldLevel) bool {
			d, valid := requestDecimal(fl.Field())
			return valid && decimalx.HasAtMostTwoDecimals(d)
		},
	}
	for tag, fn := range rules {
		if err := v.RegisterValidation(tag, fn); err != nil {
			panic(fmt.Sprintf("validator: register %s: %v", tag, err)) // a programming error at startup
		}
	}
	for alias, tags := range MoneyAliases {
		v.RegisterAlias(alias, tags)
	}
}

// requestDecimal reads a request decimal (the validator has already dereferenced a pointer). A
// value outside the decimal bounds is refused before any comparison could compute with it.
func requestDecimal(f reflect.Value) (decimal.Decimal, bool) {
	var d decimal.Decimal
	switch v := f.Interface().(type) {
	case decimalx.Decimal:
		d = v.Decimal
	case decimal.Decimal:
		d = v
	default:
		return decimal.Decimal{}, false
	}
	if decimalx.CheckDecimalBounds(d) != nil {
		return decimal.Decimal{}, false
	}
	return d, true
}

// requestFieldName is the name a validation message gives a field: the name the client sent it
// under (json, then query, form, param tag); a field with no tag keeps its Go name, lowercased.
func requestFieldName(fld reflect.StructField) string {
	for _, key := range []string{"json", "query", "form", "param"} {
		name := strings.SplitN(fld.Tag.Get(key), ",", 2)[0]
		if name != "" && name != "-" {
			return name
		}
	}
	return strings.ToLower(fld.Name)
}

// Validate runs the rules of i and returns one validation AppError naming every failed field.
func (cv *CustomValidator) Validate(i interface{}) error {
	return validationAppError(cv.validator.Struct(i))
}

// validationAppError turns the validator's result into a validation AppError. Messages carry the
// field's request name and the rule's parameter, never the value.
func validationAppError(err error) error {
	if err == nil {
		return nil
	}
	validationErrs, ok := err.(validator.ValidationErrors)
	if !ok {
		return models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeValidationFailed, "validation failed", err)
	}
	msgs := make([]string, 0, len(validationErrs))
	for _, ve := range validationErrs {
		msgs = append(msgs, ruleMessage(ve))
	}
	return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, strings.Join(msgs, "; "))
}

func ruleMessage(ve validator.FieldError) string {
	field := ve.Field()
	// ActualTag names the rule that failed (inside an alias too).
	switch ve.ActualTag() {
	case "required":
		return fmt.Sprintf("field '%s' is required", field)
	case "min":
		return fmt.Sprintf("field '%s' must be at least %s", field, ve.Param())
	case "max":
		return fmt.Sprintf("field '%s' cannot exceed %s", field, ve.Param())
	case "oneof":
		return fmt.Sprintf("field '%s' must be one of [%s]", field, ve.Param())
	case "gt", TagDecimalGT:
		return fmt.Sprintf("field '%s' must be greater than %s", field, ve.Param())
	case "gte", TagDecimalGTE:
		return fmt.Sprintf("field '%s' must be at least %s", field, ve.Param())
	case "lt":
		return fmt.Sprintf("field '%s' must be less than %s", field, ve.Param())
	case "lte", TagDecimalLTE:
		return fmt.Sprintf("field '%s' cannot exceed %s", field, ve.Param())
	case TagCents:
		return fmt.Sprintf("field '%s' must have at most 2 decimal places", field)
	case "numeric":
		return fmt.Sprintf("field '%s' must be a valid number", field)
	default:
		return fmt.Sprintf("field '%s' failed on rule '%s'", field, ve.Tag())
	}
}
