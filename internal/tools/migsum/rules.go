package migsum

import (
	"fmt"
	"regexp"
	"strings"
)

// splitMarker stands for a `--bun:split` line in cleaned SQL; badDirectiveMarker for any other line starting
// with `--bun:` (bun refuses such a file at run time: "unknown directive").
const (
	splitMarker        = "\x00"
	badDirectiveMarker = "\x01"
)

// bunSplitLine is bun's statement separator: a line that is exactly it (migrate/migration.go strips the
// "--bun:" prefix and compares the rest with "split").
const (
	bunSplitLine       = "--bun:split"
	bunDirectivePrefix = "--bun:"
)

var dollarTagRe = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*\$|^\$\$`)

// cleanSQL removes comments and replaces every string literal, quoted identifier and dollar-quoted body by a
// space (a quoted identifier by the word "x"), so keyword scans see only the SQL structure. A `--bun:split`
// line becomes splitMarker. It is a cheap scanner for the guard, not a SQL parser.
func cleanSQL(sql string) string {
	var b strings.Builder
	lineStart := true
	for i := 0; i < len(sql); {
		if lineStart && strings.HasPrefix(sql[i:], bunDirectivePrefix) {
			end := strings.IndexByte(sql[i:], '\n')
			if end < 0 {
				end = len(sql) - i
			}
			if strings.TrimSuffix(sql[i:i+end], "\r") == bunSplitLine {
				b.WriteString(splitMarker)
			} else {
				b.WriteString(badDirectiveMarker)
			}
			i += end
			continue
		}
		c := sql[i]
		if c != '\n' {
			lineStart = false
		}
		switch {
		case strings.HasPrefix(sql[i:], "--"):
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			continue
		case strings.HasPrefix(sql[i:], "/*"):
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				i = len(sql)
			} else {
				i += 2 + end + 2
			}
			b.WriteByte(' ')
			continue
		case c == '\'':
			// An E'...' string takes backslash escapes (E'it\'s').
			escapes := i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i < 2 || !isIdentByte(sql[i-2]))
			i++
			for i < len(sql) {
				if escapes && sql[i] == '\\' {
					i += 2
					continue
				}
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
			b.WriteByte(' ')
			continue
		case c == '"':
			end := strings.IndexByte(sql[i+1:], '"')
			if end < 0 {
				i = len(sql)
			} else {
				i += 1 + end + 1
			}
			b.WriteString(" x ")
			continue
		case c == '$':
			if tag := dollarTagRe.FindString(sql[i:]); tag != "" {
				end := strings.Index(sql[i+len(tag):], tag)
				if end < 0 {
					i = len(sql)
				} else {
					i += len(tag) + end + len(tag)
				}
				b.WriteByte(' ')
				continue
			}
		}
		b.WriteByte(c)
		lineStart = c == '\n'
		i++
	}
	return b.String()
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// statements splits cleaned SQL into its non-empty statements per --bun:split chunk.
func statements(cleaned string) [][]string {
	var chunks [][]string
	for _, chunk := range strings.Split(cleaned, splitMarker) {
		var stmts []string
		for _, s := range strings.Split(chunk, ";") {
			if s = strings.Join(strings.Fields(s), " "); s != "" {
				stmts = append(stmts, s)
			}
		}
		chunks = append(chunks, stmts)
	}
	return chunks
}

var wordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// dropObjects are the DROP forms that must say IF EXISTS.
var dropObjects = map[string]bool{
	"TABLE": true, "INDEX": true, "COLUMN": true, "CONSTRAINT": true, "VIEW": true,
	"FUNCTION": true, "TRIGGER": true, "TYPE": true, "SEQUENCE": true,
}

// CheckNumberedFile checks the rules of a numbered (non-init) migration file (CONTRIBUTING.md "Migrations and
// the freeze") where a check is cheap: SET [LOCAL] lock_timeout first; CONCURRENTLY only in a
// non-transactional file, which holds one statement per --bun:split chunk; IF [NOT] EXISTS on the common DDL
// forms.
func CheckNumberedFile(f File, sql string) []string {
	var problems []string
	cleaned := cleanSQL(sql)
	if strings.Contains(cleaned, badDirectiveMarker) {
		problems = append(problems, fmt.Sprintf("%s: a --bun: line other than exactly %s (bun refuses it)", f.Name, bunSplitLine))
		cleaned = strings.ReplaceAll(cleaned, badDirectiveMarker, "")
	}
	chunks := statements(cleaned)

	first := ""
	for _, c := range chunks {
		if len(c) > 0 {
			first = strings.ToUpper(c[0])
			break
		}
	}
	if f.Tx {
		if !strings.HasPrefix(first, "SET LOCAL LOCK_TIMEOUT") {
			problems = append(problems, fmt.Sprintf("%s: %s = '%s' (a deploy never queues behind live traffic)", f.Name, LockMessageTx, LockTimeout))
		}
	} else if !strings.HasPrefix(first, "SET LOCK_TIMEOUT") {
		problems = append(problems, fmt.Sprintf("%s: %s = '%s' (a deploy never queues behind live traffic)", f.Name, LockMessageNoTx, LockTimeout))
	}
	// The value is in the raw text (cleaning blanks a quoted '0'); 0 means "wait forever".
	if m := lockTimeoutValueRe.FindStringSubmatch(sql); m != nil && strings.Trim(m[1], "'\" ") == "0" {
		problems = append(problems, fmt.Sprintf("%s: lock_timeout 0 waits forever: use '%s'", f.Name, LockTimeout))
	}

	words := wordRe.FindAllString(cleaned, -1)
	for i := range words {
		words[i] = strings.ToUpper(words[i])
	}
	hasConcurrently := false
	for _, w := range words {
		if w == "CONCURRENTLY" {
			hasConcurrently = true
			break
		}
	}
	if f.Tx && hasConcurrently {
		problems = append(problems, fmt.Sprintf("%s: CONCURRENTLY cannot run in a transaction: put it alone in a non-transactional pair (.up.sql / .down.sql)", f.Name))
	}
	if !f.Tx {
		if !hasConcurrently {
			problems = append(problems, fmt.Sprintf("%s: a non-transactional file is only for CREATE / DROP INDEX CONCURRENTLY: name it .tx.up.sql / .tx.down.sql", f.Name))
		}
		if len(chunks) < 2 {
			problems = append(problems, fmt.Sprintf("%s: separate its statements with %s lines", f.Name, bunSplitLine))
		}
		for _, c := range chunks {
			if len(c) > 1 {
				problems = append(problems, fmt.Sprintf("%s: one statement per %s chunk (Postgres runs a multi-statement chunk as one transaction): %q", f.Name, bunSplitLine, c[1]))
				break
			}
		}
	}

	if !f.Tx && f.Up {
		problems = append(problems, concurrentIndexProblems(f.Name, strings.ToUpper(cleaned))...)
	}
	problems = append(problems, idempotencyProblems(f.Name, words)...)
	return problems
}

var (
	lockTimeoutValueRe = regexp.MustCompile(`(?i)\bSET\s+(?:LOCAL\s+)?lock_timeout\s*(?:=|\bTO\b)\s*('[^']*'|[^\s;]+)`)
	createConcRe       = regexp.MustCompile(`CREATE\s+(?:UNIQUE\s+)?INDEX\s+CONCURRENTLY\s+IF\s+NOT\s+EXISTS\s+([A-Z0-9_.]+)`)
	dropConcRe         = regexp.MustCompile(`DROP\s+INDEX\s+CONCURRENTLY\s+IF\s+EXISTS\s+([A-Z0-9_.]+)`)
)

// concurrentIndexProblems requires a DROP INDEX CONCURRENTLY IF EXISTS of the same name before every
// CREATE INDEX CONCURRENTLY: a build that fails (a lock_timeout while it waits for old transactions) leaves an
// INVALID index, which a retry's IF NOT EXISTS would skip, and bun would record the migration with the index
// never valid (a unique index never enforced).
func concurrentIndexProblems(name, upper string) []string {
	dropped := map[string]int{}
	for _, m := range dropConcRe.FindAllStringSubmatchIndex(upper, -1) {
		idx := upper[m[2]:m[3]]
		if _, ok := dropped[idx]; !ok {
			dropped[idx] = m[0]
		}
	}
	var problems []string
	for _, m := range createConcRe.FindAllStringSubmatchIndex(upper, -1) {
		idx := upper[m[2]:m[3]]
		if at, ok := dropped[idx]; !ok || at > m[0] {
			problems = append(problems, fmt.Sprintf("%s: CREATE INDEX CONCURRENTLY %s needs a DROP INDEX CONCURRENTLY IF EXISTS %s before it "+
				"(a failed build leaves an INVALID index that IF NOT EXISTS would skip)", name, strings.ToLower(idx), strings.ToLower(idx)))
		}
	}
	return problems
}

// idempotencyProblems finds CREATE TABLE / INDEX and ADD COLUMN without IF NOT EXISTS and the DROP forms of
// dropObjects without IF EXISTS.
func idempotencyProblems(name string, w []string) []string {
	at := func(i int, want ...string) bool {
		if i+len(want) > len(w) {
			return false
		}
		for k, s := range want {
			if w[i+k] != s {
				return false
			}
		}
		return true
	}
	var problems []string
	for i := 0; i < len(w); i++ {
		switch w[i] {
		case "CREATE":
			j := i + 1
			if at(j, "UNIQUE") {
				j++
			}
			if !at(j, "TABLE") && !at(j, "INDEX") {
				continue
			}
			object := w[j]
			j++
			if object == "INDEX" && at(j, "CONCURRENTLY") {
				j++
			}
			if !at(j, "IF", "NOT", "EXISTS") {
				problems = append(problems, fmt.Sprintf("%s: CREATE %s without IF NOT EXISTS", name, object))
			}
		case "ADD":
			if at(i+1, "COLUMN") && !at(i+2, "IF", "NOT", "EXISTS") {
				problems = append(problems, fmt.Sprintf("%s: ADD COLUMN without IF NOT EXISTS", name))
			}
		case "DROP":
			if i+1 >= len(w) || !dropObjects[w[i+1]] {
				continue
			}
			object := w[i+1]
			j := i + 2
			if object == "INDEX" && at(j, "CONCURRENTLY") {
				j++
			}
			if !at(j, "IF", "EXISTS") {
				problems = append(problems, fmt.Sprintf("%s: DROP %s without IF EXISTS", name, object))
			}
		}
	}
	return problems
}
