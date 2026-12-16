package testutil

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/uptrace/bun"
)

// Statement is one executed SQL statement as seen by the query hook.
type Statement struct {
	Query     string
	Operation string
}

// IsTxControl reports whether the statement is BEGIN, COMMIT or ROLLBACK.
func (s Statement) IsTxControl() bool {
	switch strings.ToUpper(strings.TrimSpace(s.Query)) {
	case "BEGIN", "COMMIT", "ROLLBACK":
		return true
	}
	return false
}

// QueryCounter is a goroutine-safe bun.QueryHook that records every executed statement, including those
// run inside transactions (RunInTx) and the BEGIN/COMMIT/ROLLBACK statements themselves.
type QueryCounter struct {
	mu    sync.Mutex
	stmts []Statement
}

var _ bun.QueryHook = (*QueryCounter)(nil)

// NewQueryCounter creates an empty counter. Attach it with db.AddQueryHook.
func NewQueryCounter() *QueryCounter {
	return &QueryCounter{}
}

// BeforeQuery implements bun.QueryHook.
func (c *QueryCounter) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

// AfterQuery implements bun.QueryHook.
func (c *QueryCounter) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stmts = append(c.stmts, Statement{Query: event.Query, Operation: event.Operation()})
}

// Count returns the number of statements recorded so far.
func (c *QueryCounter) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.stmts)
}

// Statements returns a copy of the statements recorded so far.
func (c *QueryCounter) Statements() []Statement {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.stmts)
}

func (c *QueryCounter) since(mark int) []Statement {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.stmts[mark:])
}

// Measurement is the set of statements executed by one measured operation.
type Measurement struct {
	Statements []Statement
}

// Count is the total number of statements, transaction control included.
func (m Measurement) Count() int { return len(m.Statements) }

// TxControl is the number of BEGIN/COMMIT/ROLLBACK statements.
func (m Measurement) TxControl() int {
	n := 0
	for _, s := range m.Statements {
		if s.IsTxControl() {
			n++
		}
	}
	return n
}

// Shapes groups statements by their normalised shape (literals replaced by ?).
func (m Measurement) Shapes() map[string]int {
	shapes := make(map[string]int)
	for _, s := range m.Statements {
		shapes[NormalizeQuery(s.Query)]++
	}
	return shapes
}

// String lists the statements, numbered, for failure messages.
func (m Measurement) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d statements (%d transaction control):\n", m.Count(), m.TxControl())
	for i, s := range m.Statements {
		fmt.Fprintf(&sb, "  %3d. %s\n", i+1, s.Query)
	}
	return sb.String()
}

// Measure runs fn and returns the statements it executed against tdb. The error of fn is returned as is.
func Measure(ctx context.Context, tdb *TestDB, fn func(ctx context.Context) error) (Measurement, error) {
	mark := tdb.Queries.Count()
	err := fn(ctx)
	return Measurement{Statements: tdb.Queries.since(mark)}, err
}

// CountQueries runs fn, fails the test if fn returns an error, and returns the measurement.
func CountQueries(t testing.TB, tdb *TestDB, fn func(ctx context.Context) error) Measurement {
	t.Helper()
	m, err := Measure(context.Background(), tdb, fn)
	if err != nil {
		t.Fatalf("measured operation failed: %v", err)
	}
	return m
}

// AssertMaxQueries fails the test when fn executes more than max statements (transaction control included).
func AssertMaxQueries(t testing.TB, tdb *TestDB, max int, fn func(ctx context.Context) error) Measurement {
	t.Helper()
	m := CountQueries(t, tdb, fn)
	if m.Count() > max {
		t.Errorf("expected at most %d queries, got %s", max, m)
	}
	return m
}

// NPlusOne describes an N+1 check: the same operation is measured at several input sizes.
type NPlusOne struct {
	// Sizes are the input sizes, at least two distinct values, e.g. {1, 5, 20}.
	Sizes []int
	// Tolerance is the allowed constant growth in statements between the smallest and any larger size.
	Tolerance int
	// Prepare builds data of size n (not counted) and returns the operation to measure (counted).
	Prepare func(t testing.TB, n int) func(ctx context.Context) error
}

// GrowthResult holds one measurement per size, in ascending size order.
type GrowthResult struct {
	Sizes        []int
	Measurements []Measurement
}

// Counts returns the statement count per size.
func (r GrowthResult) Counts() []int {
	counts := make([]int, len(r.Measurements))
	for i, m := range r.Measurements {
		counts[i] = m.Count()
	}
	return counts
}

// Grows reports whether any larger size executed more than tolerance statements above the smallest size.
func (r GrowthResult) Grows(tolerance int) bool {
	counts := r.Counts()
	for _, c := range counts[1:] {
		if c-counts[0] > tolerance {
			return true
		}
	}
	return false
}

// GrowingShapes returns the statement shapes executed more often at the largest size than at the smallest,
// sorted by growth, formatted as "+delta (small -> large)  shape".
func (r GrowthResult) GrowingShapes() []string {
	small := r.Measurements[0].Shapes()
	large := r.Measurements[len(r.Measurements)-1].Shapes()

	type grown struct {
		shape        string
		small, large int
	}
	var list []grown
	for shape, n := range large {
		if n > small[shape] {
			list = append(list, grown{shape: shape, small: small[shape], large: n})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		di, dj := list[i].large-list[i].small, list[j].large-list[j].small
		if di != dj {
			return di > dj
		}
		return list[i].shape < list[j].shape
	})

	out := make([]string, len(list))
	for i, g := range list {
		out[i] = fmt.Sprintf("+%d (%d -> %d)  %s", g.large-g.small, g.small, g.large, g.shape)
	}
	return out
}

// Report describes the growth for failure messages.
func (r GrowthResult) Report(tolerance int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "query count grows with input size: sizes %v -> queries %v (tolerance %d)\n",
		r.Sizes, r.Counts(), tolerance)
	sb.WriteString("statement shapes executed more often at the largest size:\n")
	for _, line := range r.GrowingShapes() {
		sb.WriteString("  " + line + "\n")
	}
	return sb.String()
}

// MeasureGrowth measures spec.Prepare's operation at every size. Data for each size is prepared before
// its measurement and is not counted.
func MeasureGrowth(t testing.TB, tdb *TestDB, spec NPlusOne) GrowthResult {
	t.Helper()
	sizes := slices.Clone(spec.Sizes)
	slices.Sort(sizes)
	sizes = slices.Compact(sizes)
	if len(sizes) < 2 {
		t.Fatalf("NPlusOne needs at least two distinct sizes, got %v", spec.Sizes)
	}

	result := GrowthResult{Sizes: sizes}
	for _, n := range sizes {
		op := spec.Prepare(t, n)
		m, err := Measure(context.Background(), tdb, op)
		if err != nil {
			t.Fatalf("operation failed at size %d: %v", n, err)
		}
		result.Measurements = append(result.Measurements, m)
	}
	return result
}

// AssertNoNPlusOne fails the test when the operation's query count grows with the input size beyond
// spec.Tolerance, listing the repeated statement shapes.
func AssertNoNPlusOne(t testing.TB, tdb *TestDB, spec NPlusOne) GrowthResult {
	t.Helper()
	result := MeasureGrowth(t, tdb, spec)
	if result.Grows(spec.Tolerance) {
		t.Errorf("%s", result.Report(spec.Tolerance))
	}
	return result
}

var (
	reStringLiteral = regexp.MustCompile(`'(?:[^']|'')*'`)
	reNumber        = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
	reInList        = regexp.MustCompile(`(?i)\bIN\s*\(\s*\?(?:\s*,\s*\?)*\s*\)`)
	reValuesRows    = regexp.MustCompile(`\)(?:\s*,\s*\([^()]*\))+`)
	reSpaces        = regexp.MustCompile(`\s+`)
)

// NormalizeQuery replaces literals with ? and collapses IN lists and multi-row VALUES to one row, so that
// statements differing only in their parameters or batch size share one shape.
func NormalizeQuery(query string) string {
	q := reStringLiteral.ReplaceAllString(query, "?")
	q = reNumber.ReplaceAllString(q, "?")
	q = reInList.ReplaceAllString(q, "IN (...)")
	q = reValuesRows.ReplaceAllString(q, ")")
	q = reSpaces.ReplaceAllString(q, " ")
	return strings.TrimSpace(q)
}
