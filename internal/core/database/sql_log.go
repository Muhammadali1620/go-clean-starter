package database

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/extra/bundebug"

	"new_project/internal/core/config"
)

// The dev SQL log. bundebug prints the FINAL statement with every parameter inlined, so an
// unmasked log of a login or a token write would carry password hashes and tokens in clear text.
// The log exists in dev-like environments only (config.SQLLogModeFor; production never installs a
// hook); the hook built here masks the values of the secrets named below before bundebug prints
// them.

// maskedValue is what a masked parameter looks like in the log.
const maskedValue = "'***'"

// maskedColumn is a column whose parameter values never reach the SQL log. Table, when set, narrows
// the rule to statements that mention that table, so a common column name (such as code) does not
// hide the values of unrelated queries.
type maskedColumn struct {
	Column string
	Table  string
}

// maskedColumns is THE list of secret columns. Add every new secret column here and a case to
// tests/database/sql_log_mask_test.go; removing one turns that test red.
var maskedColumns = []maskedColumn{
	{Column: "password_hash"},
	{Column: "refresh_token"},
	{Column: "refresh_token_hash"},
	{Column: "token_hash"},
	{Column: "secret_hash"},
	{Column: "fcm_token"},
}

// maskedJSONKeys is the list of secret keys inside jsonb values.
var maskedJSONKeys = []string{
	"password",
	"password_hash",
	"token",
	"refresh_token",
}

// NewSQLLogHook returns the query hook for the SQL log mode, with every secret masked, or nil for
// SQLLogOff. It is the only constructor of a bundebug hook in the application.
func NewSQLLogHook(mode config.SQLLogMode) bun.QueryHook {
	return NewSQLLogHookTo(mode, os.Stderr)
}

// NewSQLLogHookTo is NewSQLLogHook writing to w (tests capture the output).
func NewSQLLogHookTo(mode config.SQLLogMode, w io.Writer) bun.QueryHook {
	switch mode {
	case config.SQLLogVerbose:
		return &maskingHook{inner: bundebug.NewQueryHook(bundebug.WithVerbose(true), bundebug.WithWriter(w))}
	case config.SQLLogErrors:
		return &maskingHook{inner: bundebug.NewQueryHook(bundebug.WithWriter(w))}
	default:
		return nil
	}
}

// maskingHook hands bundebug a copy of the event with the statement and the error text masked.
type maskingHook struct {
	inner bun.QueryHook
}

func (h *maskingHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	return h.inner.BeforeQuery(ctx, event)
}

func (h *maskingHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	masked := *event
	masked.Query = MaskSQL(event.Query)
	// bundebug compares the error with these two values by identity; keep them as they are. Any other
	// error text can carry a value too (a unique violation prints Key (col)=(value)).
	if event.Err != nil && event.Err != sql.ErrNoRows && event.Err != sql.ErrTxDone {
		masked.Err = errors.New(MaskErrorText(event.Err.Error()))
	}
	h.inner.AfterQuery(ctx, &masked)
}

var (
	// "key" : "value" inside a jsonb literal; the value may hold escaped characters.
	jsonSecretPattern = regexp.MustCompile(`"(` + strings.Join(maskedJSONKeys, "|") + `)"\s*:\s*"(?:[^"\\]|\\.)*"`)
	// PostgreSQL's unique/foreign key detail: Key (col)=(value) already exists.
	keyDetailPattern = regexp.MustCompile(`(?s)(Key \(([^)]*)\)=\()(.*)(\))`)
)

// MaskSQL replaces the values of the secrets named in maskedColumns and maskedJSONKeys in a
// formatted statement with '***'. It understands the statements bun formats:
//   - col = 'value' (SET and WHERE, also <> and !=), the column optionally qualified or quoted;
//   - INSERT INTO t (cols) VALUES (...), (...), matched by position;
//   - the bulk update form VALUES (...), (...) ) AS alias (cols), matched by position;
//   - "key":"value" pairs of jsonb text, anywhere.
//
// Everything else is returned unchanged.
func MaskSQL(query string) string {
	sc := scanSQL(query)
	columns := activeMaskedColumns(query)
	var spans []span
	if len(columns) > 0 {
		spans = append(spans, sc.maskComparisons(columns)...)
		spans = append(spans, sc.maskValueLists(columns)...)
	}
	out := replaceSpans(query, spans)
	return jsonSecretPattern.ReplaceAllStringFunc(out, func(m string) string {
		i := strings.Index(m, ":")
		return m[:i+1] + `"***"`
	})
}

// MaskErrorText masks the value in a PostgreSQL "Key (col)=(value)" detail when the key involves a
// secret column, and the statement text some drivers repeat in an error.
func MaskErrorText(text string) string {
	text = keyDetailPattern.ReplaceAllStringFunc(text, func(m string) string {
		sub := keyDetailPattern.FindStringSubmatch(m)
		for _, col := range strings.Split(sub[2], ",") {
			if isMaskedColumnName(strings.TrimSpace(col), text) {
				return sub[1] + "***" + sub[4]
			}
		}
		return m
	})
	return text
}

// activeMaskedColumns returns the set of masked column names that apply to this statement.
func activeMaskedColumns(query string) map[string]bool {
	set := map[string]bool{}
	for _, c := range maskedColumns {
		if c.Table == "" || strings.Contains(query, c.Table) {
			set[c.Column] = true
		}
	}
	return set
}

func isMaskedColumnName(name, context string) bool {
	return activeMaskedColumns(context)[strings.ToLower(strings.Trim(name, `"`))]
}

// span is a [start, end) byte range of the statement that is replaced by maskedValue.
type span struct{ start, end int }

func replaceSpans(query string, spans []span) string {
	if len(spans) == 0 {
		return query
	}
	// Sorted, de-duplicated insertion: spans never overlap (each is one literal).
	for i := 1; i < len(spans); i++ {
		for j := i; j > 0 && spans[j].start < spans[j-1].start; j-- {
			spans[j], spans[j-1] = spans[j-1], spans[j]
		}
	}
	var sb strings.Builder
	pos := 0
	for _, s := range spans {
		if s.start < pos {
			continue
		}
		sb.WriteString(query[pos:s.start])
		sb.WriteString(maskedValue)
		pos = s.end
	}
	sb.WriteString(query[pos:])
	return sb.String()
}

// sqlScan classifies every byte of a statement: inside a single-quoted literal (the quotes
// included), inside a double-quoted identifier, or other text.
type sqlScan struct {
	query string
	kind  []byte // 'l', 'i' or 'o' per byte
}

func scanSQL(query string) *sqlScan {
	kind := make([]byte, len(query))
	for i := 0; i < len(query); {
		switch query[i] {
		case '\'':
			j := i + 1
			for j < len(query) {
				if query[j] == '\'' {
					if j+1 < len(query) && query[j+1] == '\'' { // doubled quote: part of the literal
						j += 2
						continue
					}
					break
				}
				j++
			}
			end := j + 1
			if end > len(query) {
				end = len(query)
			}
			for k := i; k < end; k++ {
				kind[k] = 'l'
			}
			i = end
		case '"':
			j := i + 1
			for j < len(query) {
				if query[j] == '"' {
					if j+1 < len(query) && query[j+1] == '"' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			end := j + 1
			if end > len(query) {
				end = len(query)
			}
			for k := i; k < end; k++ {
				kind[k] = 'i'
			}
			i = end
		default:
			kind[i] = 'o'
			i++
		}
	}
	return &sqlScan{query: query, kind: kind}
}

// literalAt returns the single-quoted literal that starts at i, if one does.
func (s *sqlScan) literalAt(i int) (span, bool) {
	if i >= len(s.query) || s.kind[i] != 'l' || s.query[i] != '\'' {
		return span{}, false
	}
	end := i
	for end < len(s.query) && s.kind[end] == 'l' {
		end++
	}
	return span{i, end}, true
}

// maskComparisons finds `column <op> 'literal'` for a masked column.
func (s *sqlScan) maskComparisons(columns map[string]bool) []span {
	var out []span
	for i := 0; i < len(s.query); i++ {
		lit, ok := s.literalAt(i)
		if !ok {
			continue
		}
		// An 'E' prefix and a space or two may sit between the operator and the literal.
		j := i - 1
		for j >= 0 && s.kind[j] == 'o' && (s.query[j] == ' ' || s.query[j] == '\n' || s.query[j] == '\t') {
			j--
		}
		// Operators: =, <>, !=
		if j < 0 || s.kind[j] != 'o' {
			i = lit.end - 1
			continue
		}
		switch {
		case s.query[j] == '=':
			j--
			if j >= 0 && s.kind[j] == 'o' && (s.query[j] == '<' || s.query[j] == '!' || s.query[j] == '>') {
				// <=, >=, != : only != is an equality-like comparison we mask; ranges never carry secrets.
				if s.query[j] != '!' {
					i = lit.end - 1
					continue
				}
				j--
			}
		case s.query[j] == '>' && j > 0 && s.query[j-1] == '<' && s.kind[j-1] == 'o':
			j -= 2
		default:
			i = lit.end - 1
			continue
		}
		for j >= 0 && s.kind[j] == 'o' && (s.query[j] == ' ' || s.query[j] == '\n' || s.query[j] == '\t') {
			j--
		}
		if name := s.identEndingAt(j); name != "" && columns[strings.ToLower(name)] {
			out = append(out, lit)
		}
		i = lit.end - 1
	}
	return out
}

// identEndingAt reads the identifier (quoted or bare) that ends at byte j, without its qualifier.
func (s *sqlScan) identEndingAt(j int) string {
	if j < 0 {
		return ""
	}
	if s.kind[j] == 'i' && s.query[j] == '"' {
		start := j - 1
		for start >= 0 && s.kind[start] == 'i' {
			start--
		}
		return strings.Trim(s.query[start+1:j+1], `"`)
	}
	if s.kind[j] != 'o' || !isIdentByte(s.query[j]) {
		return ""
	}
	start := j
	for start-1 >= 0 && s.kind[start-1] == 'o' && isIdentByte(s.query[start-1]) {
		start--
	}
	return s.query[start : j+1]
}

func isIdentByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// maskValueLists finds every VALUES (...), (...) list, learns its column names (the INSERT column
// list before it, or the `AS alias (cols)` after it) and masks the literals at masked positions.
func (s *sqlScan) maskValueLists(columns map[string]bool) []span {
	var out []span
	upper := strings.ToUpper(s.query)
	from := 0
	for {
		idx := strings.Index(upper[from:], "VALUES")
		if idx < 0 {
			return out
		}
		pos := from + idx
		from = pos + len("VALUES")
		if s.kind[pos] != 'o' || (pos > 0 && s.kind[pos-1] == 'o' && isIdentByte(s.query[pos-1])) ||
			(from < len(s.query) && s.kind[from] == 'o' && isIdentByte(s.query[from])) {
			continue
		}
		tuples, end := s.parseTuples(from)
		if len(tuples) == 0 {
			continue
		}
		names := s.columnsBefore(pos)
		if names == nil {
			names = s.columnsAfter(end)
		}
		if names == nil {
			continue
		}
		var secret []int
		for i, n := range names {
			if columns[strings.ToLower(n)] {
				secret = append(secret, i)
			}
		}
		for _, tuple := range tuples {
			for _, i := range secret {
				if i >= len(tuple) {
					continue
				}
				// The first literal of the element ('x', or 'x'::type).
				for k := tuple[i].start; k < tuple[i].end; k++ {
					if lit, ok := s.literalAt(k); ok {
						out = append(out, lit)
						break
					}
				}
			}
		}
		from = end
	}
}

// parseTuples reads `(a, b), (c, d)` from pos and returns each tuple's element ranges and the end.
func (s *sqlScan) parseTuples(pos int) ([][]span, int) {
	var tuples [][]span
	i := s.skipSpace(pos)
	for i < len(s.query) && s.kind[i] == 'o' && s.query[i] == '(' {
		var elems []span
		depth := 1
		elemStart := i + 1
		j := i + 1
		for j < len(s.query) && depth > 0 {
			if s.kind[j] == 'o' {
				switch s.query[j] {
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 {
						elems = append(elems, span{elemStart, j})
					}
				case ',':
					if depth == 1 {
						elems = append(elems, span{elemStart, j})
						elemStart = j + 1
					}
				}
			}
			j++
		}
		if depth != 0 {
			return nil, pos
		}
		tuples = append(tuples, elems)
		i = s.skipSpace(j)
		if i < len(s.query) && s.kind[i] == 'o' && s.query[i] == ',' {
			i = s.skipSpace(i + 1)
			continue
		}
		return tuples, j
	}
	return tuples, i
}

func (s *sqlScan) skipSpace(i int) int {
	for i < len(s.query) && s.kind[i] == 'o' && (s.query[i] == ' ' || s.query[i] == '\n' || s.query[i] == '\t') {
		i++
	}
	return i
}

// columnsBefore reads the parenthesised column list that directly precedes VALUES at pos.
func (s *sqlScan) columnsBefore(pos int) []string {
	j := pos - 1
	for j >= 0 && s.kind[j] == 'o' && (s.query[j] == ' ' || s.query[j] == '\n' || s.query[j] == '\t') {
		j--
	}
	if j < 0 || s.kind[j] != 'o' || s.query[j] != ')' {
		return nil
	}
	open := j - 1
	for open >= 0 && !(s.kind[open] == 'o' && s.query[open] == '(') {
		open--
	}
	if open < 0 {
		return nil
	}
	return splitColumnNames(s.query[open+1 : j])
}

// columnsAfter reads `[)] AS alias (cols)` after a VALUES list that ends at end.
func (s *sqlScan) columnsAfter(end int) []string {
	i := s.skipSpace(end)
	if i < len(s.query) && s.kind[i] == 'o' && s.query[i] == ')' {
		i = s.skipSpace(i + 1)
	}
	rest := strings.ToUpper(s.query[i:])
	if !strings.HasPrefix(rest, "AS") {
		return nil
	}
	i = s.skipSpace(i + 2)
	// the alias: a bare word or a quoted identifier
	for i < len(s.query) && (s.kind[i] == 'i' || (s.kind[i] == 'o' && isIdentByte(s.query[i]))) {
		i++
	}
	i = s.skipSpace(i)
	if i >= len(s.query) || s.kind[i] != 'o' || s.query[i] != '(' {
		return nil
	}
	closeAt := i + 1
	for closeAt < len(s.query) && !(s.kind[closeAt] == 'o' && s.query[closeAt] == ')') {
		closeAt++
	}
	if closeAt >= len(s.query) {
		return nil
	}
	return splitColumnNames(s.query[i+1 : closeAt])
}

func splitColumnNames(list string) []string {
	parts := strings.Split(list, ",")
	names := make([]string, len(parts))
	for i, p := range parts {
		names[i] = strings.Trim(strings.TrimSpace(p), `"`)
	}
	return names
}
