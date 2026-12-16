package tests

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Only UTC, everywhere. The database session is checked at start (database.CheckSessionUTC), the
// containers run with TZ=UTC, the API writes RFC3339 with Z; this guard keeps local time out of the
// code. In every non-test Go file under cmd/, internal/ and tests/internal/ it fails on
//   - time.Local, time.LoadLocation, time.LoadLocationFromTZData, time.FixedZone (the time package
//     under any import name);
//   - a string literal that names a time zone other than UTC: an IANA name ("Asia/Tashkent"), a
//     fixed offset ("UTC+5", "GMT-03:00", "+05:00") or "Local";
// and in every migrations/*.sql file on a time zone other than UTC in AT TIME ZONE, SET TIME ZONE
// or a timezone setting. The allowlist is empty; an entry needs a written reason and must match a
// site (a stale entry fails).

// utcAllowlist: "file:token" -> reason.
var utcAllowlist = map[string]string{}

var (
	utcForbiddenTimeIdents = map[string]bool{"Local": true, "LoadLocation": true, "LoadLocationFromTZData": true, "FixedZone": true}
	// An IANA zone name: Area/Location[/Sub], e.g. Asia/Tashkent, America/Argentina/Buenos_Aires.
	utcIANAZone = regexp.MustCompile(`^(Africa|America|Antarctica|Arctic|Asia|Atlantic|Australia|Europe|Indian|Pacific|Etc)/[A-Za-z0-9_+\-]+(/[A-Za-z0-9_+\-]+)?$`)
	// A fixed offset written as a zone: UTC+5, GMT-03:00, +05:00, -0300.
	utcOffsetZone = regexp.MustCompile(`^((UTC|GMT)[+-]\d{1,2}(:?\d{2})?|[+-]\d{2}:?\d{2})$`)
	// SQL that sets or converts to a zone.
	utcSQLZone = regexp.MustCompile(`(?i)(at\s+time\s+zone|set\s+time\s+zone|timezone\s*(=|to))\s*'([^']*)'`)
)

// utcZoneLiteral reports whether a string literal names a zone other than UTC.
func utcZoneLiteral(v string) bool {
	switch v {
	case "UTC", "Etc/UTC", "Z", "":
		return false
	case "Local":
		return true
	}
	return utcIANAZone.MatchString(v) || utcOffsetZone.MatchString(v)
}

// utcSQLFindings returns the non-UTC zones a SQL text sets or converts to.
func utcSQLFindings(text string) []string {
	var out []string
	for _, m := range utcSQLZone.FindAllStringSubmatch(text, -1) {
		if zone := m[3]; zone != "UTC" && zone != "Etc/UTC" {
			out = append(out, zone)
		}
	}
	return out
}

// utcGoFindings returns "line token" findings of one parsed Go file.
func utcGoFindings(fset *token.FileSet, f *ast.File) []string {
	timeName := ""
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == "time" {
			timeName = "time"
			if imp.Name != nil {
				timeName = imp.Name.Name
			}
		}
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && timeName != "" && id.Name == timeName && utcForbiddenTimeIdents[x.Sel.Name] {
				out = append(out, fmt.Sprintf("%d time.%s", fset.Position(x.Pos()).Line, x.Sel.Name))
			}
		case *ast.BasicLit:
			if x.Kind != token.STRING {
				return true
			}
			v, err := strconv.Unquote(x.Value)
			if err != nil {
				return true
			}
			if utcZoneLiteral(v) {
				out = append(out, fmt.Sprintf("%d %q", fset.Position(x.Pos()).Line, v))
			}
			for _, zone := range utcSQLFindings(v) {
				out = append(out, fmt.Sprintf("%d SQL zone %q", fset.Position(x.Pos()).Line, zone))
			}
		}
		return true
	})
	return out
}

func TestUTCGuard_NoLocalTimeAnywhere(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var findings []string
	files := 0
	for _, dir := range []string{"cmd", "internal", filepath.Join("tests", "internal")} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			files++
			rel, _ := filepath.Rel(root, p)
			for _, fd := range utcGoFindings(fset, f) {
				findings = append(findings, filepath.ToSlash(rel)+":"+fd)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if files < 40 {
		t.Fatalf("only %d Go files parsed: the walk is blind", files)
	}
	sqlFiles, err := filepath.Glob(filepath.Join(root, "migrations", "*.sql"))
	if err != nil || len(sqlFiles) == 0 {
		t.Fatalf("no migrations found (%v)", err)
	}
	for _, p := range sqlFiles {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, p)
		for _, zone := range utcSQLFindings(string(raw)) {
			findings = append(findings, filepath.ToSlash(rel)+":SQL zone "+strconv.Quote(zone))
		}
	}
	unlisted, stale := utcCheckAllowlist(findings, utcAllowlist)
	if len(unlisted) > 0 {
		t.Errorf("local time or a non-UTC zone (every time is UTC: clock.NowUTC, time.UTC, RFC3339 with Z):\n%s", strings.Join(unlisted, "\n"))
	}
	if len(stale) > 0 {
		t.Errorf("stale or unexplained UTC allowlist entries:\n%s", strings.Join(stale, "\n"))
	}
}

// utcCheckAllowlist matches findings ("file:line token") against "file:token" keys.
func utcCheckAllowlist(findings []string, allow map[string]string) (unlisted, stale []string) {
	matched := map[string]bool{}
	for _, f := range findings {
		file, rest, _ := strings.Cut(f, ":")
		tokenPart := rest
		if _, after, ok := strings.Cut(rest, " "); ok && strings.IndexFunc(rest[:strings.Index(rest, " ")], func(r rune) bool { return r < '0' || r > '9' }) < 0 {
			tokenPart = after
		}
		key := file + ":" + tokenPart
		if _, ok := allow[key]; ok {
			matched[key] = true
			continue
		}
		unlisted = append(unlisted, f)
	}
	for k, reason := range allow {
		if strings.TrimSpace(reason) == "" || !matched[k] {
			stale = append(stale, k)
		}
	}
	sort.Strings(unlisted)
	sort.Strings(stale)
	return unlisted, stale
}

const utcPlantedSource = `package planted

import (
	"fmt"
	tm "time"
)

func Bad() {
	_ = tm.Now().In(tm.Local)
	loc, _ := tm.LoadLocation("Asia/Tashkent")
	_ = tm.FixedZone("UTC+5", 5*3600)
	_ = loc
	fmt.Println("SELECT created_at AT TIME ZONE 'Asia/Tashkent'")
	_ = "+05:00"
}

func Good() {
	_ = tm.Now().UTC()
	_ = tm.UTC
	_ = "UTC"
	_ = "SELECT now() AT TIME ZONE 'UTC'"
	_ = "a note about Asia/Tashkent in a longer text"
	_ = "2026-01-01T00:00:00Z"
}
`

// The guard finds every planted shape (an import alias included) and nothing in the good forms.
func TestUTCGuard_FindsPlantedLocalTime(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "planted.go", utcPlantedSource, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := utcGoFindings(fset, f)
	want := []string{
		`9 time.Local`,
		`10 time.LoadLocation`,
		`10 "Asia/Tashkent"`,
		`11 time.FixedZone`,
		`11 "UTC+5"`,
		`13 SQL zone "Asia/Tashkent"`,
		`14 "+05:00"`,
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if zones := utcSQLFindings("ALTER DATABASE x SET timezone TO 'Europe/Moscow'; SET TIME ZONE 'UTC'"); len(zones) != 1 || zones[0] != "Europe/Moscow" {
		t.Fatalf("SQL findings: %v", zones)
	}
	unlisted, stale := utcCheckAllowlist([]string{"a.go:9 time.Local"}, map[string]string{"gone.go:time.Local": "x", "a.go:time.Local": ""})
	if len(unlisted) != 0 || len(stale) != 2 {
		t.Fatalf("allowlist: unlisted %v stale %v", unlisted, stale)
	}
}
