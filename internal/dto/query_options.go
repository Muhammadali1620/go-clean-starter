package dto

import "time"

// SearchOption defines parameters for text search across multiple fields.
type SearchOption struct {
	Query  string   // The search keyword
	Fields []string // Column names or JSONB expressions (e.g. []string{"name->>'uz'", "email"})
}

// DateRangeFilter is a half-open range [From, Before) of UTC timestamps on one column. A nil
// bound is open.
type DateRangeFilter struct {
	Field  string     // Column name (e.g. "created_at")
	From   *time.Time // col >= From
	Before *time.Time // col < Before
}

// OrderDirection is ASC or DESC.
type OrderDirection string

// The order directions.
const (
	OrderAsc  OrderDirection = "ASC"
	OrderDesc OrderDirection = "DESC"
)

// OrderOption defines a single column order direction.
type OrderOption struct {
	Field     string         // Column name
	Direction OrderDirection // OrderAsc or OrderDesc
}

// QueryOptions contains flexible, DB-agnostic querying parameters.
type QueryOptions struct {
	Filters      map[string]any    // Strict equality: WHERE col = val
	InFilters    map[string][]any  // Inclusion: WHERE col IN (v1, v2)
	NotInFilters map[string][]any  // Exclusion: WHERE col NOT IN (v1, v2)
	DateRanges   []DateRangeFilter // Ranges: WHERE col >= from AND col < before
	Search       *SearchOption     // Multi-field ILIKE search
	Limit        int               // Limit
	Offset       int               // Offset
	Orders       []OrderOption     // Ordered sorting list: ORDER BY col1 ASC, col2 DESC
	Relations    []string          // Relations to preload
}

// NewQueryOptions returns an initialized QueryOptions with allocated maps.
func NewQueryOptions() QueryOptions {
	return QueryOptions{
		Filters:      make(map[string]any),
		InFilters:    make(map[string][]any),
		NotInFilters: make(map[string][]any),
		DateRanges:   make([]DateRangeFilter, 0),
		Orders:       make([]OrderOption, 0),
		Relations:    make([]string, 0),
	}
}
