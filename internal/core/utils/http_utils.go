package utils

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/clock"
	"new_project/internal/core/config"
	"new_project/internal/core/decimalx"
	"new_project/internal/dto"
	"new_project/internal/models"
)

// Limits of the hand-parsed request values. Every number parsed by hand in the HTTP layer goes
// through ParseIntInRange with explicit limits (a guard test lists the sites).
const (
	DefaultPage       = 1
	DefaultPageSize   = 10
	MaxPage           = 10000
	MaxPageSize       = 100
	MaxListParamItems = 100
	MaxListItemLen    = 100
	MaxSearchLen      = 100
)

// HeaderRetryAfter is the Retry-After response header (429 and 503 answers).
const HeaderRetryAfter = "Retry-After"

// NumberOutOfRangeMessage is the fixed answer (400) to a request number outside the decimal
// bounds; it never echoes the value.
const NumberOutOfRangeMessage = "a number in the request is out of range"

// ParseIntInRange parses a whole number from a request and checks it against [min, max]. A
// malformed or out-of-range value is a 400 that names the parameter and the limits, never the
// value. THE hand parser of request integers.
func ParseIntInRange(name, raw string, min, max int64) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < min || v > max {
		return 0, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
			fmt.Sprintf("parameter '%s' must be a whole number from %d to %d", name, min, max))
	}
	return v, nil
}

// GetPagingParams reads page (1..MaxPage, default 1) and pageSize (1..MaxPageSize, default 10).
func GetPagingParams(c echo.Context) (page, pageSize int, err error) {
	page, pageSize = DefaultPage, DefaultPageSize
	if raw := c.QueryParam("page"); raw != "" {
		v, err := ParseIntInRange("page", raw, 1, MaxPage)
		if err != nil {
			return 0, 0, err
		}
		page = int(v)
	}
	if raw := c.QueryParam("pageSize"); raw != "" {
		v, err := ParseIntInRange("pageSize", raw, 1, MaxPageSize)
		if err != nil {
			return 0, 0, err
		}
		pageSize = int(v)
	}
	return page, pageSize, nil
}

// GetStringQueryParam returns a trimmed query parameter.
func GetStringQueryParam(c echo.Context, name string) string {
	return strings.TrimSpace(c.QueryParam(name))
}

// GetQueryParamInt reads an optional whole-number query parameter within [min, max]; present is
// false when it is absent or empty.
func GetQueryParamInt(c echo.Context, name string, min, max int64) (value int64, present bool, err error) {
	raw := GetStringQueryParam(c, name)
	if raw == "" {
		return 0, false, nil
	}
	v, err := ParseIntInRange(name, raw, min, max)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// GetPathID reads a positive id path parameter (1..MaxInt64).
func GetPathID(c echo.Context, name string) (int64, error) {
	return ParseIntInRange(name, c.Param(name), 1, math.MaxInt64)
}

// GetStringSliceQueryParam reads a comma-separated list (?status=ACTIVE,PENDING): at most
// MaxListParamItems items of at most MaxListItemLen characters each.
func GetStringSliceQueryParam(c echo.Context, name string) ([]string, error) {
	items := config.SplitList(c.QueryParam(name))
	if len(items) > MaxListParamItems {
		return nil, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
			fmt.Sprintf("parameter '%s' may list at most %d items", name, MaxListParamItems))
	}
	for _, item := range items {
		if len([]rune(item)) > MaxListItemLen {
			return nil, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
				fmt.Sprintf("items of parameter '%s' must be at most %d characters", name, MaxListItemLen))
		}
	}
	return items, nil
}

// GetIntSliceQueryParam reads a comma-separated list of whole numbers within [min, max]
// (?ids=1,2,3); a malformed item is a 400, never silently skipped.
func GetIntSliceQueryParam(c echo.Context, name string, min, max int64) ([]int64, error) {
	items, err := GetStringSliceQueryParam(c, name)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	out := make([]int64, 0, len(items))
	for _, item := range items {
		v, err := ParseIntInRange(name, item, min, max)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// ParsePagination reads page, pageSize and order (?order=created_at:desc,id:asc or
// "created_at DESC"). Only the columns listed in sortable may be ordered by; any other column is a
// 400, so a client can never sort by a column it must not probe.
func ParsePagination(c echo.Context, sortable ...string) (dto.QueryOptions, error) {
	opts := dto.NewQueryOptions()
	page, pageSize, err := GetPagingParams(c)
	if err != nil {
		return opts, err
	}
	opts.Limit = pageSize
	opts.Offset = (page - 1) * pageSize

	allowed := make(map[string]bool, len(sortable))
	for _, col := range sortable {
		allowed[col] = true
	}
	for _, pair := range config.SplitList(c.QueryParam("order")) {
		parts := strings.Fields(strings.Replace(pair, ":", " ", 1))
		if len(parts) != 2 || !allowed[parts[0]] {
			return opts, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
				"parameter 'order' must be column:asc or column:desc with a sortable column")
		}
		dir, ok := parseOrderDirection(parts[1])
		if !ok {
			return opts, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
				"parameter 'order' must be column:asc or column:desc with a sortable column")
		}
		opts.Orders = append(opts.Orders, dto.OrderOption{Field: parts[0], Direction: dir})
	}
	return opts, nil
}

func parseOrderDirection(raw string) (dto.OrderDirection, bool) {
	switch dto.OrderDirection(strings.ToUpper(raw)) {
	case dto.OrderAsc:
		return dto.OrderAsc, true
	case dto.OrderDesc:
		return dto.OrderDesc, true
	}
	return "", false
}

// BindAndValidate binds the request to req, bounds every decimal in it, and runs the validation
// tags. A request decimal (decimalx.Decimal) out of bounds fails the bind itself, before its text
// is parsed; CheckDecimalsIn then checks every decimal of the bound struct before the validator
// or any service sees it. Both answer 400; a body over the limit keeps its 413.
func BindAndValidate(c echo.Context, req interface{}) error {
	if err := c.Bind(req); err != nil {
		if errors.Is(err, decimalx.ErrDecimalOutOfBounds) {
			return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeOutOfRange, NumberOutOfRangeMessage)
		}
		var he *echo.HTTPError
		if errors.As(err, &he) && he.Code == http.StatusRequestEntityTooLarge {
			return err
		}
		return models.NewAppErrorWrap(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "invalid request payload", err)
	}
	if err := CheckDecimalsIn(req); err != nil {
		return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeOutOfRange, NumberOutOfRangeMessage)
	}
	return c.Validate(req)
}

// FilterType is the expected type of a query filter parameter.
type FilterType string

// The filter types of BuildQueryOptions.
const (
	FilterString      FilterType = "string"
	FilterInt         FilterType = "int"
	FilterBool        FilterType = "bool"
	FilterDecimal     FilterType = "decimal"
	FilterIntSlice    FilterType = "int_slice"
	FilterStringSlice FilterType = "string_slice"
)

// BuildQueryOptions adds search and typed filters to opts. filters maps a query parameter (which
// is also the column) to its type; searchFields are the columns ?search= looks in. A malformed
// filter value is a 400, never silently ignored.
func BuildQueryOptions(c echo.Context, opts dto.QueryOptions, filters map[string]FilterType, searchFields []string) (dto.QueryOptions, error) {
	if search := GetStringQueryParam(c, "search"); search != "" && len(searchFields) > 0 {
		if len([]rune(search)) > MaxSearchLen {
			return opts, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
				fmt.Sprintf("parameter 'search' must be at most %d characters", MaxSearchLen))
		}
		opts.Search = &dto.SearchOption{Query: search, Fields: searchFields}
	}
	for field, kind := range filters {
		raw := GetStringQueryParam(c, field)
		if raw == "" {
			continue
		}
		switch kind {
		case FilterInt:
			v, err := ParseIntInRange(field, raw, math.MinInt64, math.MaxInt64)
			if err != nil {
				return opts, err
			}
			opts.Filters[field] = v
		case FilterDecimal:
			v, err := decimalx.ParseDecimal(raw)
			if err != nil {
				return opts, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
					fmt.Sprintf("parameter '%s' must be a number", field))
			}
			opts.Filters[field] = v
		case FilterBool:
			on, ok := config.ParseEnvFlag(raw)
			if !ok {
				return opts, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
					fmt.Sprintf("parameter '%s' must be true or false", field))
			}
			opts.Filters[field] = on
		case FilterIntSlice:
			values, err := GetIntSliceQueryParam(c, field, math.MinInt64, math.MaxInt64)
			if err != nil {
				return opts, err
			}
			opts.InFilters[field] = toAnySlice(values)
		case FilterStringSlice:
			values, err := GetStringSliceQueryParam(c, field)
			if err != nil {
				return opts, err
			}
			opts.InFilters[field] = toAnySlice(values)
		default:
			if len([]rune(raw)) > MaxListItemLen {
				return opts, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
					fmt.Sprintf("parameter '%s' must be at most %d characters", field, MaxListItemLen))
			}
			opts.Filters[field] = raw
		}
	}
	return opts, nil
}

func toAnySlice[T any](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// ApplyDateRange adds a calendar-day filter on column: fromParam and toParam are YYYY-MM-DD,
// both days included, stored as the half-open range [from, to+1 day).
func ApplyDateRange(c echo.Context, opts *dto.QueryOptions, column, fromParam, toParam string) error {
	r, err := clock.ParseDateRangeUTC(GetStringQueryParam(c, fromParam), GetStringQueryParam(c, toParam))
	if err != nil {
		return err
	}
	appendRange(opts, column, r)
	return nil
}

// ApplyTimeRange adds a timestamp filter on column: fromParam (included) and beforeParam
// (excluded) are RFC3339.
func ApplyTimeRange(c echo.Context, opts *dto.QueryOptions, column, fromParam, beforeParam string) error {
	r, err := clock.ParseTimeRangeUTC(GetStringQueryParam(c, fromParam), GetStringQueryParam(c, beforeParam))
	if err != nil {
		return err
	}
	appendRange(opts, column, r)
	return nil
}

func appendRange(opts *dto.QueryOptions, column string, r clock.Range) {
	if r.From == nil && r.Before == nil {
		return
	}
	opts.DateRanges = append(opts.DateRanges, dto.DateRangeFilter{Field: column, From: r.From, Before: r.Before})
}
