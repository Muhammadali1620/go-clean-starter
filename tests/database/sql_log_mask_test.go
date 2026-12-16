package database_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/internal/core/database"
	"new_project/tests/internal/testutil"
)

// The dev SQL log masks the values of secrets. The secrets below are the REQUIRED list
// (not read from the production list): removing a column from database.maskedColumns or a key from
// maskedJSONKeys turns the matching case red.

// secretColumns: the columns whose values must never reach the log, with a table to put them in.
var secretColumns = []struct{ table, column string }{
	{"users", "password_hash"},
	{"sessions", "refresh_token"},
	{"sessions", "refresh_token_hash"},
	{"api_keys", "token_hash"},
	{"api_keys", "secret_hash"},
	{"devices", "fcm_token"},
}

// secretJSONKeys: the keys whose string values must never reach the log from a jsonb value.
var secretJSONKeys = []string{"password", "password_hash", "token", "refresh_token"}

const secretValue = "S3CRET-VALUE-9f2c"

func TestMaskSQL_EverySecretColumn(t *testing.T) {
	t.Parallel()
	for _, c := range secretColumns {
		// Statements as bun formats them (values inlined, identifiers quoted).
		quoted := fmt.Sprintf(`"%s"`, c.column)
		cases := map[string]string{
			"SET with a quoted column":  fmt.Sprintf(`UPDATE "%s" AS "t" SET %s = '%s', "updated_at" = '2026-11-12 10:00:00+00:00' WHERE ("t"."id" = 5)`, c.table, quoted, secretValue),
			"SET with a bare column":    fmt.Sprintf(`UPDATE %s SET %s = '%s' WHERE id = 5`, c.table, c.column, secretValue),
			"WHERE equality":            fmt.Sprintf(`SELECT "t"."id" FROM "%s" AS "t" WHERE ("t"."%s" = '%s') AND ("t"."id" = 5)`, c.table, c.column, secretValue),
			"WHERE inequality":          fmt.Sprintf(`SELECT id FROM %s WHERE %s <> '%s'`, c.table, c.column, secretValue),
			"WHERE not equal":           fmt.Sprintf(`SELECT id FROM %s WHERE %s != '%s'`, c.table, c.column, secretValue),
			"INSERT one row":            fmt.Sprintf(`INSERT INTO "%s" ("id", "owner", %s, "created_at") VALUES (DEFAULT, 'visible-owner', '%s', '2026-11-12 10:00:00+00:00') RETURNING "id"`, c.table, quoted, secretValue),
			"INSERT many rows":          fmt.Sprintf(`INSERT INTO "%s" ("owner", "%s", "n") VALUES ('visible-owner', '%s', 1), ('visible-owner-2', '%s', 2)`, c.table, c.column, secretValue, secretValue),
			"INSERT with doubled quote": fmt.Sprintf(`INSERT INTO "%s" ("owner", "%s") VALUES ('visible-owner', 'it''s %s')`, c.table, c.column, secretValue),
			"INSERT with bytea":         fmt.Sprintf(`INSERT INTO "%s" ("%s") VALUES ('\x%s')`, c.table, c.column, secretValue),
			"bulk update":               fmt.Sprintf(`UPDATE "%s" AS "t" SET "%s" = _data."%s" FROM (VALUES (1::BIGINT, '%s'), (2, '%s')) AS _data("id", "%s") WHERE ("t"."id" = _data."id")`, c.table, c.column, c.column, secretValue, secretValue, c.column),
		}
		for name, query := range cases {
			t.Run(c.table+"."+c.column+"/"+name, func(t *testing.T) {
				got := database.MaskSQL(query)
				assert.NotContains(t, got, secretValue, "the secret must not survive: %s", got)
				assert.Contains(t, got, "'***'")
				// The rest of the statement stays readable.
				assert.Contains(t, got, c.column)
				if strings.Contains(query, "visible-owner") {
					assert.Contains(t, got, "'visible-owner'")
				}
			})
		}
	}
}

func TestMaskSQL_EveryJSONKey(t *testing.T) {
	t.Parallel()
	for _, key := range secretJSONKeys {
		t.Run(key, func(t *testing.T) {
			json := fmt.Sprintf(`{"keep":"visible","%s":"%s","after":4}`, key, secretValue)
			for name, query := range map[string]string{
				"commands.args":      `INSERT INTO "commands" ("owner_id", "args") VALUES (1, '` + json + `')`,
				"changes.payload":    `INSERT INTO "changes" ("owner_id", "payload") VALUES (1, '{"account":` + json + `}')`,
				"spaced pair":        `SELECT '{"` + key + `" : "` + secretValue + `"}'::jsonb`,
				"escaped characters": `SELECT '{"` + key + `":"a\"b ` + secretValue + `"}'::jsonb`,
			} {
				got := database.MaskSQL(query)
				assert.NotContains(t, got, secretValue, "%s: %s", name, got)
				assert.Contains(t, got, `"`+key+`"`, "the key stays, only the value goes: %s", got)
			}
			got := database.MaskSQL(`INSERT INTO "commands" ("args") VALUES ('` + json + `')`)
			assert.Contains(t, got, `"keep":"visible"`, "other keys stay readable")
			assert.Contains(t, got, `"after":4`)
		})
	}
}

func TestMaskSQL_LeavesOtherStatementsAlone(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		`SELECT * FROM "permissions" WHERE code = 'ORDER_READ'`,
		`UPDATE "projects" SET "name" = 'Alpha', "is_active" = TRUE WHERE id = 3`,
		`INSERT INTO "orders" ("user_id", "status") VALUES (1, 'CONFIRMED'), (2, 'ACTIVE')`,
		`SELECT "u"."password_hash_version" FROM users AS u WHERE u.phone = '998901234567'`,
		`SELECT 1`,
		``,
	} {
		assert.Equal(t, q, database.MaskSQL(q))
	}
}

func TestMaskSQL_MultiRowKeepsLaterRowsInSync(t *testing.T) {
	t.Parallel()
	q := `INSERT INTO "users" ("phone", "password_hash", "full_name") VALUES ('111', 'HASH-A', 'Ann'), ('222', 'HASH-B', 'Bob'), ('333', NULL, 'Cy')`
	got := database.MaskSQL(q)
	assert.Equal(t, `INSERT INTO "users" ("phone", "password_hash", "full_name") VALUES ('111', '***', 'Ann'), ('222', '***', 'Bob'), ('333', NULL, 'Cy')`, got)
}

func TestMaskErrorText(t *testing.T) {
	t.Parallel()
	in := `ERROR: duplicate key value violates unique constraint "idx_api_keys_secret_hash" (SQLSTATE=23505) Key (secret_hash)=(\x5ecret) already exists.`
	got := database.MaskErrorText(in)
	assert.NotContains(t, got, `5ecret`)
	assert.Contains(t, got, "Key (secret_hash)=(***)")
	other := `ERROR: duplicate key value violates unique constraint "x" Key (phone)=(998901234567) already exists.`
	assert.Equal(t, other, database.MaskErrorText(other), "a key without secret columns is left as is")
}

func TestSQLLogHook_OffIsNoHook(t *testing.T) {
	t.Parallel()
	assert.Nil(t, database.NewSQLLogHook(config.SQLLogOff), "production-like and BUNDEBUG=0 install no hook")
	assert.NotNil(t, database.NewSQLLogHook(config.SQLLogVerbose))
	assert.NotNil(t, database.NewSQLLogHook(config.SQLLogErrors))
}

// TestSQLLogHook_RealStatements runs real statements through bun with the hook installed and finds no
// secret in what is printed, while the statements themselves still work.
func TestSQLLogHook_RealStatements(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	ctx := context.Background()
	_, err := tdb.DB.ExecContext(ctx, `CREATE TABLE secrets_probe (id BIGINT, phone TEXT, password_hash TEXT, refresh_token TEXT, fcm_token TEXT)`)
	require.NoError(t, err)
	var out bytes.Buffer
	tdb.DB.AddQueryHook(database.NewSQLLogHookTo(config.SQLLogVerbose, &out))

	_, err = tdb.DB.ExecContext(ctx, `UPDATE secrets_probe SET password_hash = ?, refresh_token = ? WHERE id = 0`,
		"PW-HASH-"+secretValue, "REFRESH-"+secretValue)
	require.NoError(t, err)
	_, err = tdb.DB.ExecContext(ctx, `INSERT INTO secrets_probe (id, phone, fcm_token) VALUES (1, ?, ?)`, "998900000000", "FCM-"+secretValue)
	require.NoError(t, err)
	var js string
	require.NoError(t, tdb.DB.NewRaw(`SELECT ?::jsonb::text`, `{"token":"NONCE-`+secretValue+`","n":4}`).Scan(ctx, &js))
	assert.Contains(t, js, "NONCE-"+secretValue, "the statement itself ran with the real value")

	log := out.String()
	assert.NotEmpty(t, log, "the hook printed the statements")
	assert.Contains(t, log, "UPDATE", "the log is still readable")
	assert.Contains(t, log, "998900000000", "non-secret values stay visible")
	assert.NotContains(t, log, secretValue, "no secret reaches the log:\n%s", log)
}

// TestSQLLogHook_ErrorModePrintsFailedStatementsMasked: the errors-only mode prints a failed
// statement, parameters included, and masks them as well.
func TestSQLLogHook_ErrorModePrintsFailedStatementsMasked(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	_, err := tdb.DB.ExecContext(context.Background(), `CREATE TABLE secrets_probe (id BIGINT, password_hash TEXT)`)
	require.NoError(t, err)
	var out bytes.Buffer
	tdb.DB.AddQueryHook(database.NewSQLLogHookTo(config.SQLLogErrors, &out))

	_, err = tdb.DB.ExecContext(context.Background(), `UPDATE secrets_probe SET password_hash = ?, no_such_column = 1 WHERE id = 0`, "PW-"+secretValue)
	require.Error(t, err)
	log := out.String()
	assert.Contains(t, log, "no_such_column", "the failed statement is printed")
	assert.NotContains(t, log, secretValue)
}
