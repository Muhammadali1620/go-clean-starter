// Package migsum owns the migration phases. Before the freeze (no migrations/migrations.sum) every
// schema change goes into the init migration; the freeze, run once on the first-install day, writes the sum,
// and from then on every file of migrations/ is pinned by its sha256 and every schema change is a new
// numbered file. The package is stdlib only: cmd/tools/migsum, cmd/migrator (through internal/tools/migrator),
// permgen and the tests share its layout constants and checks.
package migsum

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	// SumFile is the phase marker inside migrations/: it exists only after the freeze.
	SumFile = "migrations.sum"
	// RepeatableDir holds the steps the migrator applies on EVERY up, never recorded and never pinned.
	RepeatableDir = "repeatable"
	// SeedFile is the permissions seed permgen writes into RepeatableDir. It belongs to the access module:
	// without that module there is no seed, and the migrator has no repeatable step.
	SeedFile = "permissions_seed.sql"
	// initComment is the name part of the init migration's files.
	initComment = "init_schema"
	// LockTimeout is the lock_timeout every numbered file sets first, so a deploy never queues behind live
	// traffic (and blocks it) for longer.
	LockTimeout = "5s"
	// AddCommand is what a worker runs to pin new files; messages name it.
	AddCommand = "go run ./cmd/tools/migsum add"
)

// fileNameRe is bun's migration file name (migrate/migrations.go fnameRE) with the suffixes bun reads:
// <timestamp>_<name>[.tx].up.sql / .down.sql. bun stores only the digits as the migration's name and sorts by
// them; bun accepts 1 to 14 digits, we require exactly 14 (YYYYMMDDHHMMSS), so ordering file names and ordering
// bun's names agree.
var fileNameRe = regexp.MustCompile(`^(\d{14})_([0-9a-z_\-]+)\.(tx\.)?(up|down)\.sql$`)

// File is one migration file of migrations/ (top level).
type File struct {
	Name      string // the file name
	Timestamp string // bun's migration name (the digits)
	Comment   string // the name part after the timestamp
	Tx        bool   // .tx.up.sql / .tx.down.sql: bun runs it in one transaction
	Up        bool
}

// IsInit reports whether f is named like the init migration (a non-transactional *_init_schema pair). After the
// freeze only the init pair of the sum's first line is exempt from the numbered-file rules.
func (f File) IsInit() bool { return f.Comment == initComment && !f.Tx }

// ParseFileName parses a migration file name; ok is false for any other name.
func ParseFileName(name string) (File, bool) {
	m := fileNameRe.FindStringSubmatch(name)
	if m == nil {
		return File{}, false
	}
	return File{Name: name, Timestamp: m[1], Comment: m[2], Tx: m[3] != "", Up: m[4] == "up"}, true
}

// pairName is the file name of f's other half (up <-> down, same kind).
func (f File) pairName() string {
	kind := ""
	if f.Tx {
		kind = "tx."
	}
	dir := "down"
	if !f.Up {
		dir = "up"
	}
	return fmt.Sprintf("%s_%s.%s%s.sql", f.Timestamp, f.Comment, kind, dir)
}

// SeedPath is the repeatable permissions seed of the migrations directory dir.
func SeedPath(dir string) string { return filepath.Join(dir, RepeatableDir, SeedFile) }

// IsFrozen reports whether dir holds the sum (after the freeze).
func IsFrozen(dir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, SumFile))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("check %s: %w", SumFile, err)
}

// Entry is one line of the sum.
type Entry struct {
	Hash string // sha256, lower-case hex
	Name string // file name in migrations/
}

// sumLineRe is one sha256sum-compatible line: 64 hex digits, two spaces, the file name.
var sumLineRe = regexp.MustCompile(`^([0-9a-f]{64})  (\S+)$`)

// readSum parses the sum. Format problems are returned as problems (the guard reports them), not as errors.
func readSum(dir string) ([]Entry, []string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, SumFile))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", SumFile, err)
	}
	var entries []Entry
	var problems []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for n := 1; sc.Scan(); n++ {
		m := sumLineRe.FindStringSubmatch(sc.Text())
		if m == nil {
			problems = append(problems, fmt.Sprintf("%s line %d: not \"<sha256>  <file>\"", SumFile, n))
			continue
		}
		entries = append(entries, Entry{Hash: m[1], Name: m[2]})
	}
	if err := sc.Err(); err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", SumFile, err)
	}
	return entries, problems, nil
}

// HashFile returns the sha256 of a file's bytes, lower-case hex.
func HashFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// layout lists migrations/: the top-level .sql files (sorted) and the layout problems (stray files and
// directories, a bad repeatable/ folder, .sql names bun cannot read).
type layout struct {
	sqlFiles []string // every top-level *.sql name, sorted
	files    []File   // the parsed ones among them
	problems []string
}

func readLayout(dir string) (layout, error) {
	var l layout
	entries, err := os.ReadDir(dir)
	if err != nil {
		return l, fmt.Errorf("read %s: %w", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case e.IsDir() && name == RepeatableDir:
			probs, err := checkRepeatable(filepath.Join(dir, name))
			if err != nil {
				return l, err
			}
			l.problems = append(l.problems, probs...)
		case e.IsDir():
			l.problems = append(l.problems, fmt.Sprintf("%s/: no folder but %s/ belongs in migrations/", name, RepeatableDir))
		case name == SumFile:
		case strings.HasSuffix(name, ".sql"):
			l.sqlFiles = append(l.sqlFiles, name)
			f, ok := ParseFileName(name)
			if !ok {
				l.problems = append(l.problems, fmt.Sprintf("%s: not a migration file name (<timestamp>_<name>[.tx].up.sql / .down.sql)", name))
				continue
			}
			l.files = append(l.files, f)
		default:
			l.problems = append(l.problems, fmt.Sprintf("%s: no file but .sql files and %s belongs in migrations/", name, SumFile))
		}
	}
	sort.Strings(l.sqlFiles)
	sort.Slice(l.files, func(i, j int) bool { return l.files[i].Name < l.files[j].Name })
	return l, nil
}

// checkRepeatable allows only the seed in repeatable/: bun's Discover walks subfolders, so an .up.sql there
// would become a numbered migration nobody pinned. The seed itself is optional (the access module writes it).
func checkRepeatable(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	var problems []string
	for _, e := range entries {
		if !e.IsDir() && e.Name() == SeedFile {
			continue
		}
		problems = append(problems, fmt.Sprintf("%s/%s: only %s belongs in %s/", RepeatableDir, e.Name(), SeedFile, RepeatableDir))
	}
	return problems, nil
}

// Check runs the check of the phase dir is in, strictly (every file pinned after the freeze). Its problems
// name their files; an empty result is a clean tree.
func Check(dir string) ([]string, error) {
	frozen, err := IsFrozen(dir)
	if err != nil {
		return nil, err
	}
	if !frozen {
		return CheckBeforeFreeze(dir)
	}
	r, err := CheckAfterFreeze(dir, false)
	if err != nil {
		return nil, err
	}
	return r.Problems, nil
}

// BeforeFreezeMessage ends every phase-1 problem about an extra file.
const BeforeFreezeMessage = "pre-production: change the init file (AGENTS.md \"Database and migrations\")"

// CheckBeforeFreeze checks phase 1: migrations/ holds exactly the init pair (and, with the access module,
// repeatable/permissions_seed.sql).
func CheckBeforeFreeze(dir string) ([]string, error) {
	l, err := readLayout(dir)
	if err != nil {
		return nil, err
	}
	problems := l.problems
	var initUp, initDown int
	initTS := map[string]bool{}
	for _, f := range l.files {
		switch {
		case f.IsInit() && !f.Tx && f.Up:
			initUp++
			initTS[f.Timestamp] = true
		case f.IsInit() && !f.Tx && !f.Up:
			initDown++
			initTS[f.Timestamp] = true
		default:
			problems = append(problems, fmt.Sprintf("%s: %s", f.Name, BeforeFreezeMessage))
		}
	}
	if initUp != 1 || initDown != 1 {
		problems = append(problems, fmt.Sprintf("expected one *_%s.up.sql and its .down.sql, found %d up and %d down", initComment, initUp, initDown))
	} else if len(initTS) != 1 {
		problems = append(problems, "the init up and down files must share their timestamp")
	}
	return problems, nil
}

// Report is the result of CheckAfterFreeze.
type Report struct {
	Problems []string
	// Unpinned lists unlisted files that sort after the last listed line, accepted only when the caller
	// allowed them (a dev-like migrator); sorted.
	Unpinned []string
}

// Messages of CheckAfterFreeze (tests match on them).
const (
	EditedMessage   = "a shipped migration is never edited: add a new file"
	MissingMessage  = "listed in " + SumFile + " but missing"
	UnlistedMessage = "not in " + SumFile + ": run " + AddCommand
	OrderMessage    = "rename it to a newer timestamp"
	SharedTSMessage = "two migrations share this timestamp"
	LockMessageTx   = "must start with SET LOCAL lock_timeout"
	LockMessageNoTx = "must start with SET lock_timeout"
)

// CheckAfterFreeze checks phase 2. allowUnpinnedNewer accepts unlisted files that sort after the last listed
// line (reported in Unpinned): a dev-like migrator applies a file before it is final. Everything else is a
// problem in every mode: an edited or missing listed file, an unlisted file sorting before the last line, two
// migrations sharing a timestamp, a broken pair and every numbered-file rule.
func CheckAfterFreeze(dir string, allowUnpinnedNewer bool) (Report, error) {
	var r Report
	l, err := readLayout(dir)
	if err != nil {
		return r, err
	}
	entries, sumProblems, err := readSum(dir)
	if err != nil {
		return r, err
	}
	r.Problems = append(r.Problems, l.problems...)
	r.Problems = append(r.Problems, sumProblems...)

	listed := map[string]bool{}
	last := ""
	frozenInitTS := ""
	if len(entries) > 0 {
		if f, ok := ParseFileName(entries[0].Name); ok && f.IsInit() {
			frozenInitTS = f.Timestamp
		}
	}
	for _, e := range entries {
		if _, ok := ParseFileName(e.Name); !ok {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: listed in %s but not a migration file name of migrations/", e.Name, SumFile))
			continue
		}
		if e.Name <= last {
			r.Problems = append(r.Problems, fmt.Sprintf("%s: sorts before %s in %s: %s", e.Name, last, SumFile, OrderMessage))
		} else {
			last = e.Name
		}
		listed[e.Name] = true
		hash, err := HashFile(filepath.Join(dir, e.Name))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			r.Problems = append(r.Problems, fmt.Sprintf("%s: %s", e.Name, MissingMessage))
		case err != nil:
			return r, err
		case hash != e.Hash:
			r.Problems = append(r.Problems, fmt.Sprintf("%s: %s", e.Name, EditedMessage))
		}
	}
	for _, name := range l.sqlFiles {
		if listed[name] {
			continue
		}
		switch {
		case name < last:
			r.Problems = append(r.Problems, fmt.Sprintf("%s: sorts before %s: %s", name, last, OrderMessage))
		case allowUnpinnedNewer:
			r.Unpinned = append(r.Unpinned, name)
		default:
			r.Problems = append(r.Problems, fmt.Sprintf("%s: %s", name, UnlistedMessage))
		}
	}

	r.Problems = append(r.Problems, checkPairs(l.files)...)
	for _, f := range l.files {
		if f.IsInit() && f.Timestamp == frozenInitTS {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, f.Name))
		if err != nil {
			return r, err
		}
		r.Problems = append(r.Problems, CheckNumberedFile(f, string(raw))...)
	}
	return r, nil
}

// checkPairs: per timestamp exactly one migration (bun merges files of one timestamp), with an up and a down
// file of the same kind.
func checkPairs(files []File) []string {
	var problems []string
	byTS := map[string][]File{}
	var order []string
	for _, f := range files {
		if _, ok := byTS[f.Timestamp]; !ok {
			order = append(order, f.Timestamp)
		}
		byTS[f.Timestamp] = append(byTS[f.Timestamp], f)
	}
	for _, ts := range order {
		group := byTS[ts]
		names := map[string]bool{}
		comments := map[string]bool{}
		for _, f := range group {
			names[f.Name] = true
			comments[f.Comment] = true
		}
		if len(comments) > 1 || len(group) > 2 {
			list := make([]string, 0, len(group))
			for _, f := range group {
				list = append(list, f.Name)
			}
			problems = append(problems, fmt.Sprintf("%s: %s (%s)", ts, SharedTSMessage, strings.Join(list, ", ")))
			continue
		}
		for _, f := range group {
			if names[f.pairName()] {
				continue
			}
			problems = append(problems, fmt.Sprintf("%s_%s: no %s (up and down are both .tx. or both not)",
				f.Timestamp, f.Comment, f.pairName()))
		}
	}
	return problems
}
