package schema_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"new_project/tests/internal/testutil"
)

// Pins what bun (v1.2.18, pgdialect) really writes for a field tagged `default:X`
// WITHOUT nullzero when its Go value is the zero value, and contrasts it with nullzero and pointer
// fields. Findings (documented in CONTRIBUTING.md, "bun `default:` tags"):
//
//   - INSERT writes DEFAULT, so the database default (not the zero value) is stored;
//   - whole-struct UPDATE, UPDATE .Column(...), bulk UPDATE and .Set(...) write the zero value literally;
//   - a nullzero field or a nil pointer is DEFAULT on INSERT and on struct UPDATEs (so a whole-struct
//     UPDATE resets e.g. created_at), and NULL in a bulk UPDATE (an error on a NOT NULL column).

const probeDDL = `CREATE TABLE bun_default_probe (
    id BIGSERIAL PRIMARY KEY,
    b_null BOOLEAN DEFAULT TRUE,
    b_nn BOOLEAN NOT NULL DEFAULT TRUE,
    i_null INT DEFAULT 24,
    i_nn INT NOT NULL DEFAULT 24,
    d_null DECIMAL(12,2) DEFAULT 5.00,
    d_nn DECIMAL(12,2) NOT NULL DEFAULT 5.00,
    s_null VARCHAR(10) DEFAULT 'X',
    s_nn VARCHAR(10) NOT NULL DEFAULT 'X',
    nz_ts TIMESTAMP DEFAULT '2000-01-01 00:00:00',
    nz_nn TIMESTAMP NOT NULL DEFAULT '2000-01-01 00:00:00',
    p_int INT DEFAULT 7
)`

// defaultProbe mirrors the tag shapes used in internal/models.
type defaultProbe struct {
	bun.BaseModel `bun:"table:bun_default_probe,alias:p"`

	ID    int64           `bun:"id,pk,autoincrement"`
	BNull bool            `bun:"b_null,default:true"`
	BNN   bool            `bun:"b_nn,notnull,default:true"`
	INull int             `bun:"i_null,default:24"`
	INN   int             `bun:"i_nn,notnull,default:24"`
	DNull decimal.Decimal `bun:"d_null,type:decimal(12,2),default:5.00"`
	DNN   decimal.Decimal `bun:"d_nn,type:decimal(12,2),notnull,default:5.00"`
	SNull string          `bun:"s_null,default:'X'"`
	SNN   string          `bun:"s_nn,notnull,default:'X'"`
	NZ    time.Time       `bun:"nz_ts,nullzero,default:'2000-01-01 00:00:00'"`
	NZNN  time.Time       `bun:"nz_nn,nullzero,notnull,default:'2000-01-01 00:00:00'"`
	P     *int            `bun:"p_int,default:7"`
}

// defaultTaggedCols are the `default:` fields without nullzero (the subject of the audit).
var defaultTaggedCols = []string{"b_null", "b_nn", "i_null", "i_nn", "d_null", "d_nn", "s_null", "s_nn"}

// probeRow is the stored row rendered as text ("<null>" for NULL), keyed by column.
type probeRow map[string]string

func readProbe(t *testing.T, db bun.IDB, id int64) probeRow {
	t.Helper()
	cols := append(append([]string{}, defaultTaggedCols...), "nz_ts", "nz_nn", "p_int")
	exprs := make([]string, len(cols))
	for i, c := range cols {
		exprs[i] = "COALESCE(" + c + "::text, '<null>')"
	}
	vals := make([]string, len(cols))
	dest := make([]any, len(cols))
	for i := range vals {
		dest[i] = &vals[i]
	}
	require.NoError(t, db.NewRaw("SELECT "+strings.Join(exprs, ", ")+" FROM bun_default_probe WHERE id = ?", id).
		Scan(context.Background(), dest...))
	row := probeRow{}
	for i, c := range cols {
		row[c] = vals[i]
	}
	return row
}

// resetProbe sets every column to a value that is neither the Go zero value nor the DB default, so an
// UPDATE that writes DEFAULT and one that writes the zero value are distinguishable. Booleans can only
// start at TRUE (= the default): writing DEFAULT keeps TRUE, writing the zero value stores FALSE.
func resetProbe(t *testing.T, db bun.IDB, id int64) {
	t.Helper()
	_, err := db.NewRaw(`UPDATE bun_default_probe SET b_null = TRUE, b_nn = TRUE, i_null = 99, i_nn = 99,
		d_null = 77.00, d_nn = 77.00, s_null = 'Z', s_nn = 'Z',
		nz_ts = '2020-02-02 00:00:00', nz_nn = '2020-02-02 00:00:00', p_int = 99 WHERE id = ?`, id).
		Exec(context.Background())
	require.NoError(t, err)
}

var (
	defaultsStored = probeRow{"b_null": "true", "b_nn": "true", "i_null": "24", "i_nn": "24",
		"d_null": "5.00", "d_nn": "5.00", "s_null": "X", "s_nn": "X"}
	zerosStored = probeRow{"b_null": "false", "b_nn": "false", "i_null": "0", "i_nn": "0",
		"d_null": "0.00", "d_nn": "0.00", "s_null": "", "s_nn": ""}
)

func assertCols(t *testing.T, got probeRow, want probeRow) {
	t.Helper()
	for c, v := range want {
		assert.Equalf(t, v, got[c], "stored value of %s", c)
	}
}

// singleStatement returns the one non-transaction statement of a measurement.
func singleStatement(t *testing.T, m testutil.Measurement) string {
	t.Helper()
	var out []string
	for _, s := range m.Statements {
		if !s.IsTxControl() {
			out = append(out, s.Query)
		}
	}
	require.Len(t, out, 1, "expected exactly one statement, got %v", out)
	return out[0]
}

func assertSetsDefault(t *testing.T, query string, col string, wantDefault bool) {
	t.Helper()
	frag := `"` + col + `" = DEFAULT`
	if wantDefault {
		assert.Containsf(t, query, frag, "expected %s in %s", frag, query)
	} else {
		assert.NotContainsf(t, query, frag, "unexpected %s in %s", frag, query)
	}
}

func TestBunDefaultTagBehaviour(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	ctx := context.Background()
	_, err := tdb.DB.ExecContext(ctx, probeDDL)
	require.NoError(t, err)

	allCols := append(append([]string{}, defaultTaggedCols...), "nz_ts", "nz_nn", "p_int")

	// (a) INSERT of the zero struct: every default-tagged, nullzero and nil-pointer value is DEFAULT.
	var id int64
	t.Run("a_insert_writes_DEFAULT", func(t *testing.T) {
		p := &defaultProbe{}
		m := testutil.CountQueries(t, tdb, func(ctx context.Context) error {
			_, err := tdb.DB.NewInsert().Model(p).Exec(ctx)
			return err
		})
		q := singleStatement(t, m)
		start := strings.Index(q, "VALUES (")
		require.GreaterOrEqual(t, start, 0, q)
		end := strings.Index(q[start:], ")")
		values := strings.Split(q[start+len("VALUES ("):start+end], ", ")
		for i, v := range values {
			assert.Equalf(t, "DEFAULT", v, "VALUES item %d of %s", i, q)
		}
		id = p.ID
		row := readProbe(t, tdb.DB, id)
		assertCols(t, row, defaultsStored)
		assertCols(t, row, probeRow{"nz_ts": "2000-01-01 00:00:00", "nz_nn": "2000-01-01 00:00:00", "p_int": "7"})
		// RETURNING scans the database default back into the struct.
		assert.True(t, p.BNull)
		assert.Equal(t, 24, p.INN)
		assert.Equal(t, "X", p.SNN)
	})
	require.NotZero(t, id)

	t.Run("a_insert_with_explicit_columns_still_writes_DEFAULT", func(t *testing.T) {
		p := &defaultProbe{}
		m := testutil.CountQueries(t, tdb, func(ctx context.Context) error {
			_, err := tdb.DB.NewInsert().Model(p).Column("id", "b_null", "i_nn", "d_null", "s_nn").Exec(ctx)
			return err
		})
		assert.Contains(t, singleStatement(t, m), "VALUES (DEFAULT, DEFAULT, DEFAULT, DEFAULT, DEFAULT)")
		assertCols(t, readProbe(t, tdb.DB, p.ID), probeRow{"b_null": "true", "i_nn": "24", "d_null": "5.00", "s_nn": "X"})
	})

	// The nullzero / nil-pointer contrast for struct UPDATEs: DEFAULT, i.e. a reset to the DB default.
	nullzeroAfterStructUpdate := probeRow{"nz_ts": "2000-01-01 00:00:00", "nz_nn": "2000-01-01 00:00:00", "p_int": "7"}

	t.Run("b_whole_struct_update_writes_zero", func(t *testing.T) {
		resetProbe(t, tdb.DB, id)
		p := &defaultProbe{ID: id}
		m := testutil.CountQueries(t, tdb, func(ctx context.Context) error {
			_, err := tdb.DB.NewUpdate().Model(p).WherePK().Exec(ctx)
			return err
		})
		q := singleStatement(t, m)
		for _, c := range defaultTaggedCols {
			assertSetsDefault(t, q, c, false)
		}
		for _, c := range []string{"nz_ts", "nz_nn", "p_int"} {
			assertSetsDefault(t, q, c, true)
		}
		row := readProbe(t, tdb.DB, id)
		assertCols(t, row, zerosStored)
		assertCols(t, row, nullzeroAfterStructUpdate)
	})

	t.Run("c_update_with_column_writes_zero", func(t *testing.T) {
		resetProbe(t, tdb.DB, id)
		p := &defaultProbe{ID: id}
		m := testutil.CountQueries(t, tdb, func(ctx context.Context) error {
			_, err := tdb.DB.NewUpdate().Model(p).Column(allCols...).WherePK().Exec(ctx)
			return err
		})
		q := singleStatement(t, m)
		for _, c := range defaultTaggedCols {
			assertSetsDefault(t, q, c, false)
		}
		for _, c := range []string{"nz_ts", "nz_nn", "p_int"} {
			assertSetsDefault(t, q, c, true)
		}
		row := readProbe(t, tdb.DB, id)
		assertCols(t, row, zerosStored)
		assertCols(t, row, nullzeroAfterStructUpdate)
	})

	t.Run("d_bulk_update_writes_zero_and_NULL_for_nullzero", func(t *testing.T) {
		resetProbe(t, tdb.DB, id)
		rows := []defaultProbe{{ID: id}}
		cols := append(append([]string{}, defaultTaggedCols...), "nz_ts", "p_int")
		m := testutil.CountQueries(t, tdb, func(ctx context.Context) error {
			_, err := tdb.DB.NewUpdate().Model(&rows).Column(cols...).Bulk().Exec(ctx)
			return err
		})
		q := singleStatement(t, m)
		assert.NotContains(t, q, "DEFAULT", q)
		assert.Contains(t, q, "FALSE::BOOLEAN", q)
		row := readProbe(t, tdb.DB, id)
		assertCols(t, row, zerosStored)
		assertCols(t, row, probeRow{"nz_ts": "<null>", "p_int": "<null>"})

		// A zero nullzero value bulk-written to a NOT NULL column fails loudly (23502).
		_, err := tdb.DB.NewUpdate().Model(&rows).Column("nz_nn").Bulk().Exec(ctx)
		require.Error(t, err)
		assert.True(t, testutil.HasSQLState(err, "23502"), "want not_null_violation, got %v", err)
	})

	t.Run("e_set_writes_zero", func(t *testing.T) {
		resetProbe(t, tdb.DB, id)
		m := testutil.CountQueries(t, tdb, func(ctx context.Context) error {
			_, err := tdb.DB.NewUpdate().Model((*defaultProbe)(nil)).
				Set("b_null = ?", false).Set("b_nn = ?", false).
				Set("i_null = ?", 0).Set("i_nn = ?", 0).
				Set("d_null = ?", decimal.Zero).Set("d_nn = ?", decimal.Zero).
				Set("s_null = ?", "").Set("s_nn = ?", "").
				Where("id = ?", id).Exec(ctx)
			return err
		})
		assert.NotContains(t, singleStatement(t, m), "DEFAULT")
		assertCols(t, readProbe(t, tdb.DB, id), zerosStored)
	})

	t.Run("nullzero_set_writes_NULL", func(t *testing.T) {
		resetProbe(t, tdb.DB, id)
		_, err := tdb.DB.NewUpdate().Model((*defaultProbe)(nil)).
			Set("s_null = ?", bun.NullZero("")).Where("id = ?", id).Exec(ctx)
		require.NoError(t, err)
		assertCols(t, readProbe(t, tdb.DB, id), probeRow{"s_null": "<null>"})
	})
}
