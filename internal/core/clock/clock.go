// Package clock is the only source of time and the parser of client time values. Every time the
// application stores, compares or returns is UTC; the API reads and writes RFC3339 with Z.
package clock

import (
	"time"

	"new_project/internal/models"
)

// DateLayout is the layout of a date without a time (YYYY-MM-DD).
const DateLayout = "2006-01-02"

// NowUTC returns the current time in UTC.
func NowUTC() time.Time {
	return time.Now().UTC()
}

// ParseRFC3339 parses an RFC3339 timestamp (any offset) and returns it in UTC.
func ParseRFC3339(val string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, val)
	if err != nil {
		return time.Time{}, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
			"invalid timestamp (expected RFC3339, e.g. 2026-03-30T15:04:05Z)")
	}
	return t.UTC(), nil
}

// ParseDateUTC parses a YYYY-MM-DD date as midnight UTC.
func ParseDateUTC(val string) (time.Time, error) {
	t, err := time.Parse(DateLayout, val)
	if err != nil {
		return time.Time{}, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput,
			"invalid date (expected YYYY-MM-DD)")
	}
	return t, nil
}

// Range is a half-open time range [From, Before): From is included, Before is excluded. A nil
// bound is open.
type Range struct {
	From   *time.Time
	Before *time.Time
}

// ParseDateRangeUTC parses a from and a to date (YYYY-MM-DD, both inclusive as calendar days,
// empty means open) into the half-open range [from 00:00, to+1 day 00:00) in UTC. from after to
// is a validation error.
func ParseDateRangeUTC(fromStr, toStr string) (Range, error) {
	var r Range
	if fromStr != "" {
		from, err := ParseDateUTC(fromStr)
		if err != nil {
			return Range{}, err
		}
		r.From = &from
	}
	if toStr != "" {
		to, err := ParseDateUTC(toStr)
		if err != nil {
			return Range{}, err
		}
		before := to.AddDate(0, 0, 1)
		r.Before = &before
	}
	if r.From != nil && r.Before != nil && !r.From.Before(*r.Before) {
		return Range{}, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidDateRange,
			"the from date cannot be after the to date")
	}
	return r, nil
}

// ParseTimeRangeUTC parses a from and a before timestamp (RFC3339, empty means open) into the
// half-open range [from, before). from at or after before is a validation error.
func ParseTimeRangeUTC(fromStr, beforeStr string) (Range, error) {
	var r Range
	if fromStr != "" {
		from, err := ParseRFC3339(fromStr)
		if err != nil {
			return Range{}, err
		}
		r.From = &from
	}
	if beforeStr != "" {
		before, err := ParseRFC3339(beforeStr)
		if err != nil {
			return Range{}, err
		}
		r.Before = &before
	}
	if r.From != nil && r.Before != nil && !r.From.Before(*r.Before) {
		return Range{}, models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidDateRange,
			"the range start must be before its end")
	}
	return r, nil
}
