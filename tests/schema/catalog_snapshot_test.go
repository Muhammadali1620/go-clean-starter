package schema_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// catalogRow is one comparable fact about the schema: Key names the object, Def describes it.
type catalogRow struct {
	Key string `bun:"key"`
	Def string `bun:"def"`
}

// bunTableFilter excludes bun's own bookkeeping (bun_migrations, bun_migration_locks and their
// sequences and indexes): the migrator creates them, a raw execution of the SQL does not.
const bunTableFilter = `NOT LIKE 'bun\_migration%'`

// catalogQueries are the facts a schema is made of. Nothing prints an OID: every key and
// definition is a name or comes from a pg_get_* function, so two databases built the same way
// produce identical text. Sequence current values are compared exactly (a fresh database has
// last_value NULL everywhere; a re-run must not move them).
var catalogQueries = []string{
	// relations: tables, sequences, indexes
	`SELECT 'relation ' || c.relname AS key,
	        c.relkind::text || ' persistence=' || c.relpersistence::text || ' options=' || COALESCE(array_to_string(c.reloptions, ','), '')
	        || ' owner=' || pg_get_userbyid(c.relowner) || ' acl=' || COALESCE(c.relacl::text, '') AS def
	   FROM pg_class c
	  WHERE c.relnamespace = 'public'::regnamespace AND c.relname ` + bunTableFilter,
	// columns, with their position (a different column order shows as a changed pos)
	`SELECT 'column ' || c.relname || '.' || a.attname AS key,
	        'pos=' || a.attnum || ' type=' || format_type(a.atttypid, a.atttypmod)
	        || ' notnull=' || a.attnotnull || ' default=' || COALESCE(pg_get_expr(d.adbin, d.adrelid), '')
	        || ' identity=' || a.attidentity::text || ' generated=' || a.attgenerated::text
	        || ' collation=' || COALESCE(co.collname, '') || ' storage=' || a.attstorage::text
	        || ' compression=' || a.attcompression::text AS def
	   FROM pg_attribute a
	   JOIN pg_class c ON c.oid = a.attrelid
	   LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
	   LEFT JOIN pg_collation co ON co.oid = a.attcollation
	  WHERE a.attnum > 0 AND NOT a.attisdropped AND c.relkind IN ('r', 'p')
	    AND c.relnamespace = 'public'::regnamespace AND c.relname ` + bunTableFilter,
	// constraints of every kind, NOT VALID included in pg_get_constraintdef
	`SELECT 'constraint ' || conrelid::regclass::text || ' ' || conname AS key,
	        contype::text || ' validated=' || convalidated || ' deferrable=' || condeferrable
	        || ' deferred=' || condeferred || ' ' || pg_get_constraintdef(oid) AS def
	   FROM pg_constraint
	  WHERE connamespace = 'public'::regnamespace AND conrelid::regclass::text ` + bunTableFilter,
	// indexes
	`SELECT 'index ' || c.relname AS key,
	        pg_get_indexdef(i.indexrelid) || ' unique=' || i.indisunique || ' primary=' || i.indisprimary
	        || ' valid=' || i.indisvalid AS def
	   FROM pg_index i
	   JOIN pg_class c ON c.oid = i.indexrelid
	  WHERE c.relnamespace = 'public'::regnamespace AND c.relname ` + bunTableFilter,
	// functions
	`SELECT 'function ' || p.oid::regprocedure::text AS key,
	        pg_get_functiondef(p.oid) || ' owner=' || pg_get_userbyid(p.proowner) AS def
	   FROM pg_proc p
	  WHERE p.pronamespace = 'public'::regnamespace`,
	// triggers (internal foreign key triggers follow from the constraints)
	`SELECT 'trigger ' || c.relname || '.' || t.tgname AS key,
	        pg_get_triggerdef(t.oid) || ' enabled=' || t.tgenabled::text AS def
	   FROM pg_trigger t
	   JOIN pg_class c ON c.oid = t.tgrelid
	  WHERE NOT t.tgisinternal AND c.relnamespace = 'public'::regnamespace AND c.relname ` + bunTableFilter,
	// sequences: parameters and current value
	`SELECT 'sequence ' || sequencename AS key,
	        'type=' || data_type || ' start=' || start_value || ' min=' || min_value || ' max=' || max_value
	        || ' inc=' || increment_by || ' cycle=' || cycle || ' cache=' || cache_size
	        || ' last=' || COALESCE(last_value::text, 'NULL') || ' owner=' || sequenceowner AS def
	   FROM pg_sequences
	  WHERE schemaname = 'public' AND sequencename ` + bunTableFilter,
	// sequence ownership (a serial column owns its sequence)
	`SELECT 'sequence owner ' || s.relname AS key, t.relname || '.' || a.attname || ' deptype=' || d.deptype::text AS def
	   FROM pg_depend d
	   JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S'
	   JOIN pg_class t ON t.oid = d.refobjid
	   JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
	  WHERE d.classid = 'pg_class'::regclass AND d.refclassid = 'pg_class'::regclass
	    AND d.deptype IN ('a', 'i') AND s.relnamespace = 'public'::regnamespace AND s.relname ` + bunTableFilter,
	// comments on user objects
	`SELECT 'comment ' || pg_describe_object(classoid, objoid, objsubid) AS key, description AS def
	   FROM pg_description
	  WHERE objoid >= 16384 AND pg_describe_object(classoid, objoid, objsubid) NOT LIKE '%bun\_migration%'`,
	// extensions
	`SELECT 'extension ' || extname AS key, extversion AS def FROM pg_extension`,
	// user types: enums, domains, ranges (table row types are not listed)
	`SELECT 'type ' || typname AS key, typtype::text || ' ' || format_type(oid, NULL) AS def
	   FROM pg_type WHERE typnamespace = 'public'::regnamespace AND typtype IN ('e', 'd', 'r', 'm')`,
	// rules, policies, event triggers: none are expected
	`SELECT 'rule ' || tablename || '.' || rulename AS key, definition AS def
	   FROM pg_rules WHERE schemaname = 'public'`,
	`SELECT 'policy ' || tablename || '.' || policyname AS key, COALESCE(qual, '') || ' ' || COALESCE(with_check, '') AS def
	   FROM pg_policies WHERE schemaname = 'public'`,
	`SELECT 'event trigger ' || evtname AS key, evtevent || ' ' || evtfoid::regproc::text AS def FROM pg_event_trigger`,
}

// catalogEntries reads the whole catalog of the public schema as key -> definition.
func catalogEntries(t *testing.T, db *bun.DB) map[string]string {
	t.Helper()
	ctx := context.Background()
	entries := map[string]string{}
	add := func(key, def string) {
		if prev, dup := entries[key]; dup {
			require.Failf(t, "duplicate catalog key", "%q appears twice (%q and %q)", key, prev, def)
		}
		entries[key] = def
	}
	for _, q := range catalogQueries {
		var rows []catalogRow
		require.NoError(t, db.NewRaw(q).Scan(ctx, &rows), q)
		for _, r := range rows {
			add(r.Key, r.Def)
		}
	}

	// Row counts of every application table: a seed or a backfill left behind shows here.
	var tables []string
	require.NoError(t, db.NewRaw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name `+bunTableFilter+`
		ORDER BY table_name`).Scan(ctx, &tables))
	for _, name := range tables {
		var n int
		require.NoError(t, db.NewRaw(fmt.Sprintf("SELECT count(*) FROM %q", name)).Scan(ctx, &n))
		add("rows "+name, fmt.Sprint(n))
	}
	return entries
}

// catalogSnapshot lists the catalog as sorted "key => definition" text. Sorted in Go so the
// comparison does not depend on database collation.
func catalogSnapshot(t *testing.T, db *bun.DB) []string {
	t.Helper()
	entries := catalogEntries(t, db)
	all := make([]string, 0, len(entries))
	for k, v := range entries {
		all = append(all, k+" => "+v)
	}
	sort.Strings(all)
	return all
}

// diffCatalogs names every object that exists on one side only or differs, "" slice when equal.
func diffCatalogs(before, after map[string]string) []string {
	var out []string
	keys := map[string]bool{}
	for k := range before {
		keys[k] = true
	}
	for k := range after {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		b, inBefore := before[k]
		a, inAfter := after[k]
		switch {
		case !inBefore:
			out = append(out, fmt.Sprintf("ONLY IN NEW  %s => %s", k, shorten(a)))
		case !inAfter:
			out = append(out, fmt.Sprintf("ONLY IN OLD  %s => %s", k, shorten(b)))
		case a != b:
			out = append(out, fmt.Sprintf("DIFFERS      %s\n    old: %s\n    new: %s", k, shorten(b), shorten(a)))
		}
	}
	return out
}

func shorten(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}

// requireSameCatalog fails with the exact objects that differ.
func requireSameCatalog(t *testing.T, msg string, before, after *bun.DB) {
	t.Helper()
	diff := diffCatalogs(catalogEntries(t, before), catalogEntries(t, after))
	if len(diff) > 0 {
		require.Failf(t, msg, "%d catalog difference(s):\n%s", len(diff), strings.Join(diff, "\n"))
	}
}
