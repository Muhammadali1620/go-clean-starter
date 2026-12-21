package tests

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Dangerous commands (AGENTS.md "Running environment"; the kit's DANGEROUS_COMMANDS.md). The kit's list is
// the one source of the commands that always wait for the user's yes, whatever the agent's mode:
//   - every entry the architect decided (requiredDangerIDs) is there, with at least one Claude Code rule,
//     one Antigravity rule, one Codex rule and one sample command;
//   - Claude Code's .claude/settings.json "permissions.ask" holds exactly the list's Claude rules, and
//     Codex's .codex/rules/dangerous.rules exactly its Codex rules, each with decision "prompt";
//   - every "hit:" sample matches a rule of each agent and no "miss:" sample matches any, as each agent's
//     docs describe matching (claudeRuleMatches, antigravityRuleMatches, codexRuleMatches);
//   - every "codex-gap:" sample (a hit Codex's prefix rules cannot express) matches the entry's Claude Code
//     and Antigravity rules and no Codex rule, so the gap stays known.
// Antigravity keeps its rules in the user's settings only (no workspace file): the user adds the list's
// Antigravity entries once, so they are checked here against the samples, not against a file.

// requiredDangerIDs are the architect's entries: one is removed only with the architect.
var requiredDangerIDs = []string{
	"rm-recursive", "compose-down-volumes", "docker-volume-rm", "docker-system-prune", "docker-rm-force",
	"git-reset-hard", "git-push", "git-clean", "git-discard-changes", "git-branch-force-delete",
	"git-stash-drop", "git-rebase", "git-history-rewrite", "sudo", "recursive-owner-mode", "mkfs", "dd",
	"destructive-sql",
}

type dangerEntry struct {
	id                         string
	claude, antigravity, codex []string
	hits, misses, codexGaps    []string
}

// parseDangerList reads the ```text block of DANGEROUS_COMMANDS.md: "key: value" lines, entries start at "id:".
func parseDangerList(doc string) ([]dangerEntry, error) {
	_, rest, ok := strings.Cut(doc, "```text\n")
	if !ok {
		return nil, fmt.Errorf("no ```text block")
	}
	block, _, ok := strings.Cut(rest, "```")
	if !ok {
		return nil, fmt.Errorf("the ```text block is not closed")
	}
	var out []dangerEntry
	for i, line := range strings.Split(block, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, value, ok := strings.Cut(line, ": ")
		if !ok || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("block line %d: want \"key: value\": %q", i+1, line)
		}
		if key == "id" {
			out = append(out, dangerEntry{id: value})
			continue
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("block line %d: %q before the first id", i+1, line)
		}
		e := &out[len(out)-1]
		switch key {
		case "claude":
			e.claude = append(e.claude, value)
		case "antigravity":
			e.antigravity = append(e.antigravity, value)
		case "codex":
			e.codex = append(e.codex, value)
		case "codex-gap":
			e.codexGaps = append(e.codexGaps, value)
		case "hit":
			e.hits = append(e.hits, value)
		case "miss":
			e.misses = append(e.misses, value)
		default:
			return nil, fmt.Errorf("block line %d: unknown key %q", i+1, key)
		}
	}
	return out, nil
}

// claudeRuleMatches models Claude Code's Bash rule (docs: code.claude.com/docs/en/permissions): "*"
// matches any text, spaces included, anywhere in the rule; without "*" the rule is one exact command; a
// trailing " *" also matches the bare command; ":*" at the end is a trailing wildcard.
func claudeRuleMatches(rule, command string) bool {
	body, ok := strings.CutPrefix(rule, "Bash(")
	if !ok || !strings.HasSuffix(body, ")") {
		return false
	}
	body = strings.TrimSuffix(body, ")")
	if b, ok := strings.CutSuffix(body, ":*"); ok {
		body = b + " *"
	}
	if !strings.Contains(body, "*") {
		return command == body
	}
	if bare, ok := strings.CutSuffix(body, " *"); ok && command == bare {
		return true
	}
	parts := strings.Split(body, "*")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.MustCompile(`^` + strings.Join(parts, `.*`) + `$`).MatchString(command)
}

// antigravityRuleMatches models Antigravity's command rule (docs: antigravity.google/docs/permissions):
// command(a b) matches when the command's leading words are a and b; command(regex:p) matches word by
// word, each word of p an anchored regular expression ^(?:word)$ against the command's word at that place.
func antigravityRuleMatches(rule, command string) bool {
	body, ok := strings.CutPrefix(rule, "command(")
	if !ok || !strings.HasSuffix(body, ")") {
		return false
	}
	body = strings.TrimSuffix(body, ")")
	words := strings.Fields(command)
	pattern, isRegex := strings.CutPrefix(body, "regex:")
	ruleWords := strings.Fields(pattern)
	if len(ruleWords) == 0 || len(ruleWords) > len(words) {
		return false
	}
	for i, rw := range ruleWords {
		if isRegex {
			re, err := regexp.Compile(`^(?:` + rw + `)$`)
			if err != nil || !re.MatchString(words[i]) {
				return false
			}
		} else if words[i] != rw {
			return false
		}
	}
	return true
}

// codexPattern is a parsed "codex:" rule: the prefix_rule pattern, one list of alternatives per word.
type codexPattern [][]string

// parseCodexPattern reads a "codex:" value, the JSON form of Codex's prefix_rule pattern: a non-empty list
// whose elements are a word or a non-empty list of alternative words (the first element a word).
func parseCodexPattern(raw string) (codexPattern, error) {
	var elems []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &elems); err != nil {
		return nil, fmt.Errorf("not a JSON list: %v", err)
	}
	if len(elems) == 0 {
		return nil, fmt.Errorf("an empty pattern")
	}
	out := make(codexPattern, 0, len(elems))
	for i, el := range elems {
		var word string
		if err := json.Unmarshal(el, &word); err == nil && word != "" {
			out = append(out, []string{word})
			continue
		}
		var alts []string
		if err := json.Unmarshal(el, &alts); err != nil || len(alts) == 0 || i == 0 {
			return nil, fmt.Errorf("element %d: want a word (the first element always) or a list of words", i+1)
		}
		for _, a := range alts {
			if a == "" {
				return nil, fmt.Errorf("element %d: an empty alternative", i+1)
			}
		}
		out = append(out, alts)
	}
	return out, nil
}

// codexRuleMatches models Codex's prefix_rule (docs: learn.chatgpt.com/docs/agent-configuration/rules): the
// pattern is an exact prefix of the command's words; an element that is a list matches any one of its words.
func codexRuleMatches(pattern codexPattern, command string) bool {
	words := strings.Fields(command)
	if len(pattern) == 0 || len(pattern) > len(words) {
		return false
	}
	for i, alts := range pattern {
		if !slices.Contains(alts, words[i]) {
			return false
		}
	}
	return true
}

// dangerFindings checks a parsed list: the required entries, each entry complete, the samples against
// every agent's rules. It returns one line per problem.
func dangerFindings(entries []dangerEntry, required []string) []string {
	var out []string
	var claude, antigravity []string
	var codex []codexPattern
	entryCodex := map[string][]codexPattern{}
	seen := map[string]bool{}
	for _, e := range entries {
		if seen[e.id] {
			out = append(out, "duplicate id "+e.id)
		}
		seen[e.id] = true
		if len(e.claude) == 0 || len(e.antigravity) == 0 || len(e.codex) == 0 || len(e.hits) == 0 {
			out = append(out, e.id+": needs at least one claude rule, one antigravity rule, one codex rule and one hit")
		}
		claude = append(claude, e.claude...)
		antigravity = append(antigravity, e.antigravity...)
		for _, raw := range e.codex {
			p, err := parseCodexPattern(raw)
			if err != nil {
				out = append(out, e.id+": codex rule "+raw+": "+err.Error())
				continue
			}
			codex = append(codex, p)
			entryCodex[e.id] = append(entryCodex[e.id], p)
		}
	}
	for _, id := range required {
		if !seen[id] {
			out = append(out, "required entry "+id+" is missing (removed only with the architect)")
		}
	}
	for _, rule := range antigravity {
		if strings.HasPrefix(rule, "command(regex:") {
			for _, w := range strings.Fields(strings.TrimSuffix(strings.TrimPrefix(rule, "command(regex:"), ")")) {
				if _, err := regexp.Compile(w); err != nil {
					out = append(out, "antigravity rule "+rule+": bad regular expression "+w)
				}
			}
		}
	}
	anyMatch := func(rules []string, match func(string, string) bool, command string) bool {
		for _, r := range rules {
			if match(r, command) {
				return true
			}
		}
		return false
	}
	anyCodex := func(patterns []codexPattern, command string) bool {
		for _, p := range patterns {
			if codexRuleMatches(p, command) {
				return true
			}
		}
		return false
	}
	for _, e := range entries {
		for _, h := range e.hits {
			if !anyMatch(e.claude, claudeRuleMatches, h) {
				out = append(out, e.id+": no Claude Code rule of the entry asks for "+quote(h))
			}
			if !anyMatch(e.antigravity, antigravityRuleMatches, h) {
				out = append(out, e.id+": no Antigravity rule of the entry asks for "+quote(h))
			}
			if !anyCodex(entryCodex[e.id], h) {
				out = append(out, e.id+": no Codex rule of the entry asks for "+quote(h)+" (if a prefix rule cannot express it, list it as a codex-gap)")
			}
		}
		for _, g := range e.codexGaps {
			if !anyMatch(e.claude, claudeRuleMatches, g) || !anyMatch(e.antigravity, antigravityRuleMatches, g) {
				out = append(out, e.id+": the codex-gap "+quote(g)+" must still match a Claude Code and an Antigravity rule of the entry")
			}
			if anyCodex(codex, g) {
				out = append(out, e.id+": the codex-gap "+quote(g)+" matches a Codex rule now: make it a hit")
			}
		}
		for _, m := range e.misses {
			if anyMatch(claude, claudeRuleMatches, m) {
				out = append(out, e.id+": a Claude Code rule asks for the harmless "+quote(m))
			}
			if anyMatch(antigravity, antigravityRuleMatches, m) {
				out = append(out, e.id+": an Antigravity rule asks for the harmless "+quote(m))
			}
			if anyCodex(codex, m) {
				out = append(out, e.id+": a Codex rule asks for the harmless "+quote(m))
			}
		}
	}
	return out
}

// settingsAskFindings compares .claude/settings.json's permissions.ask with the list's Claude rules.
func settingsAskFindings(settings []byte, entries []dangerEntry) []string {
	var parsed struct {
		Permissions struct {
			Ask []string `json:"ask"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(settings, &parsed); err != nil {
		return []string{".claude/settings.json: " + err.Error()}
	}
	want := map[string]bool{}
	for _, e := range entries {
		for _, r := range e.claude {
			want[r] = true
		}
	}
	got := map[string]bool{}
	for _, r := range parsed.Permissions.Ask {
		got[r] = true
	}
	var out []string
	for r := range want {
		if !got[r] {
			out = append(out, "missing from .claude/settings.json permissions.ask: "+r)
		}
	}
	for r := range got {
		if !want[r] {
			out = append(out, "in .claude/settings.json permissions.ask but not in DANGEROUS_COMMANDS.md: "+r)
		}
	}
	sort.Strings(out)
	return out
}

// codexRuleLine is one rule of .codex/rules/dangerous.rules as ai-kit/sync.sh writes it.
var codexRuleLine = regexp.MustCompile(`^prefix_rule\(pattern = (\[.*\]), decision = "([a-z]+)", justification = "([a-z0-9-]+): [^"]*"\)$`)

// codexRulesFindings compares Codex's rules file with the list's Codex rules: every "codex:" pattern once,
// under its entry's id, with decision "prompt"; nothing else but comments and blank lines.
func codexRulesFindings(rules []byte, entries []dangerEntry) []string {
	norm := func(raw string) string {
		var v any
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return "invalid " + raw
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	want := map[string]int{}
	for _, e := range entries {
		for _, raw := range e.codex {
			want[e.id+" "+norm(raw)]++
		}
	}
	got := map[string]int{}
	var out []string
	for i, line := range strings.Split(string(rules), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := codexRuleLine.FindStringSubmatch(line)
		if m == nil {
			out = append(out, fmt.Sprintf(".codex/rules/dangerous.rules line %d is not a generated rule: %s", i+1, line))
			continue
		}
		if m[2] != "prompt" {
			out = append(out, fmt.Sprintf(".codex/rules/dangerous.rules line %d: decision %q, want \"prompt\"", i+1, m[2]))
		}
		got[m[3]+" "+norm(m[1])]++
	}
	for k, n := range want {
		if got[k] != n {
			out = append(out, "missing from .codex/rules/dangerous.rules: "+k)
		}
	}
	for k, n := range got {
		if want[k] != n {
			out = append(out, "in .codex/rules/dangerous.rules but not in DANGEROUS_COMMANDS.md: "+k)
		}
	}
	sort.Strings(out)
	return out
}

func TestDangerousCommands_ListAndSettings(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	base := agentKitBase(root)
	if base == "" {
		t.Log("no AI kit here (a public clone): only the fixture tests run")
		return
	}
	doc, err := os.ReadFile(filepath.Join(base, "DANGEROUS_COMMANDS.md"))
	if err != nil {
		t.Fatalf("the kit has no DANGEROUS_COMMANDS.md (the commands that always wait for the user): %v", err)
	}
	entries, err := parseDangerList(string(doc))
	if err != nil {
		t.Fatalf("DANGEROUS_COMMANDS.md: %v", err)
	}
	fix := "edit DANGEROUS_COMMANDS.md"
	if filepath.Base(base) == "ai-kit" {
		fix += ", then run ai-kit/sync.sh"
	}
	if f := dangerFindings(entries, requiredDangerIDs); len(f) > 0 {
		t.Errorf("the dangerous-command list (%s):\n%s", fix, strings.Join(f, "\n"))
	}
	settings, err := os.ReadFile(filepath.Join(base, ".claude", "settings.json"))
	if err != nil {
		t.Fatalf("the kit has no .claude/settings.json (Claude Code's ask rules): %v", err)
	}
	if f := settingsAskFindings(settings, entries); len(f) > 0 {
		t.Errorf("Claude Code's ask rules are the list's (%s):\n%s", fix, strings.Join(f, "\n"))
	}
	rules, err := os.ReadFile(filepath.Join(base, ".codex", "rules", "dangerous.rules"))
	if err != nil {
		t.Fatalf("the kit has no .codex/rules/dangerous.rules (Codex's rules): %v", err)
	}
	if f := codexRulesFindings(rules, entries); len(f) > 0 {
		t.Errorf("Codex's rules are the list's (%s):\n%s", fix, strings.Join(f, "\n"))
	}
	t.Logf("%d entries", len(entries))
}

// The matchers follow the agents' documented examples; the checks see a missing entry, a rule that does
// not ask and a rule that asks too much.
func TestDangerousCommands_MatcherFixtures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		rule, command string
		want          bool
	}{
		// Claude Code's documented examples.
		{"Bash(git log * main)", "git log --oneline main", true},
		{"Bash(git log * main)", "git push origin main", false},
		{"Bash(git * main)", "git push origin main", true},
		{"Bash(ls *)", "ls", true},
		{"Bash(ls *)", "lsof", false},
		{"Bash(ls*)", "lsof", true},
		{"Bash(git reset --hard)", "git reset --hard HEAD~1", false},
		{"Bash(git reset --hard:*)", "git reset --hard HEAD~1", true},
		{"Bash(* --version)", "node --version", true},
		// Antigravity's documented examples.
		{"command(git)", "git status", true},
		{"command(git)", "gitk", false},
		{"command(rm -rf)", "rm -rf build", true},
		{"command(regex:npm run (build.*))", "npm run build:prod", true},
		{"command(regex:npm run (build.*))", "npm run test", false},
		{"command(regex:curl .*)", "curl https://example.com", true},
	} {
		var got bool
		if strings.HasPrefix(tc.rule, "Bash(") {
			got = claudeRuleMatches(tc.rule, tc.command)
		} else {
			got = antigravityRuleMatches(tc.rule, tc.command)
		}
		if got != tc.want {
			t.Errorf("%s on %q: got %v, want %v", tc.rule, tc.command, got, tc.want)
		}
	}

	// Codex's documented examples (learn.chatgpt.com/docs/agent-configuration/rules).
	for _, tc := range []struct {
		pattern, command string
		want             bool
	}{
		{`["gh", "pr", "view"]`, "gh pr view 7888", true},
		{`["gh", "pr", "view"]`, "gh pr view --repo openai/codex", true},
		{`["gh", "pr", "view"]`, "gh pr view 7888 --json title,body,comments", true},
		{`["gh", "pr", "view"]`, "gh pr --repo openai/codex view 7888", false},
		{`["gh", "pr", ["view", "list"]]`, "gh pr list", true},
		{`["gh", "pr", ["view", "list"]]`, "gh pr merge 1", false},
		{`["gh", "pr", "view"]`, "gh pr", false},
	} {
		p, err := parseCodexPattern(tc.pattern)
		if err != nil {
			t.Fatalf("%s: %v", tc.pattern, err)
		}
		if got := codexRuleMatches(p, tc.command); got != tc.want {
			t.Errorf("%s on %q: got %v, want %v", tc.pattern, tc.command, got, tc.want)
		}
	}
	for _, bad := range []string{`[]`, `"git"`, `[["git", "gh"], "push"]`, `["git", []]`, `["git", ""]`, `["git", 1]`} {
		if _, err := parseCodexPattern(bad); err == nil {
			t.Errorf("parseCodexPattern(%s) accepted", bad)
		}
	}

	good := "```text\nid: a\nclaude: Bash(x *)\nantigravity: command(x)\ncodex: [\"x\"]\nhit: x y\nmiss: z\n```\n"
	entries, err := parseDangerList(good)
	if err != nil {
		t.Fatal(err)
	}
	if f := dangerFindings(entries, []string{"a"}); len(f) != 0 {
		t.Errorf("a good list reported: %v", f)
	}
	if f := dangerFindings(entries, []string{"a", "b"}); len(f) != 1 || !strings.Contains(f[0], "required entry b") {
		t.Errorf("a missing required entry: %v", f)
	}
	weak, _ := parseDangerList(strings.Replace(good, "Bash(x *)", "Bash(x)", 1))
	if f := dangerFindings(weak, []string{"a"}); len(f) != 1 || !strings.Contains(f[0], "no Claude Code rule") {
		t.Errorf("a rule that does not ask: %v", f)
	}
	broad, _ := parseDangerList(strings.Replace(good, "command(x)", "command(regex:.*)", 1))
	if f := dangerFindings(broad, []string{"a"}); len(f) != 1 || !strings.Contains(f[0], "Antigravity rule asks for the harmless") {
		t.Errorf("a rule that asks too much: %v", f)
	}
	if _, err := parseDangerList("```text\nid: a\nclaud: Bash(x)\n```\n"); err == nil {
		t.Error("an unknown key is an error")
	}
	if f := settingsAskFindings([]byte(`{"permissions":{"ask":["Bash(x *)","Bash(extra)"]}}`), entries); len(f) != 1 || !strings.Contains(f[0], "Bash(extra)") {
		t.Errorf("settings with an extra rule: %v", f)
	}
	if f := settingsAskFindings([]byte(`{"permissions":{"ask":[]}}`), entries); len(f) != 1 || !strings.Contains(f[0], "missing") {
		t.Errorf("settings without the rule: %v", f)
	}

	// Codex: a missing rule, a rule that does not ask, a rule that asks too much, an honest and a stale gap.
	noCodex, _ := parseDangerList(strings.Replace(good, "codex: [\"x\"]\n", "", 1))
	if f := dangerFindings(noCodex, []string{"a"}); len(f) != 2 || !strings.Contains(f[0], "one codex rule") || !strings.Contains(f[1], "no Codex rule") {
		t.Errorf("an entry without a Codex rule: %v", f)
	}
	weakCodex, _ := parseDangerList(strings.Replace(good, `codex: ["x"]`, `codex: ["x", "z"]`, 1))
	if f := dangerFindings(weakCodex, []string{"a"}); len(f) != 1 || !strings.Contains(f[0], "no Codex rule") {
		t.Errorf("a Codex rule that does not ask: %v", f)
	}
	broadCodex, _ := parseDangerList(strings.Replace(good, `codex: ["x"]`, "codex: [\"x\"]\ncodex: [\"z\"]", 1))
	if f := dangerFindings(broadCodex, []string{"a"}); len(f) != 1 || !strings.Contains(f[0], "Codex rule asks for the harmless") {
		t.Errorf("a Codex rule that asks too much: %v", f)
	}
	gap := strings.Replace(good, "miss: z\n", "miss: z\ncodex-gap: q x\n", 1)
	gap = strings.Replace(gap, "Bash(x *)", "Bash(*x*)", 1)
	gap = strings.Replace(gap, "command(x)", "command(regex:(q|x))", 1)
	honest, _ := parseDangerList(gap)
	if f := dangerFindings(honest, []string{"a"}); len(f) != 0 {
		t.Errorf("an honest codex-gap reported: %v", f)
	}
	stale, _ := parseDangerList(strings.Replace(gap, `codex: ["x"]`, "codex: [\"x\"]\ncodex: [\"q\", \"x\"]", 1))
	if f := dangerFindings(stale, []string{"a"}); len(f) != 1 || !strings.Contains(f[0], "matches a Codex rule now") {
		t.Errorf("a codex-gap Codex now covers: %v", f)
	}
	uncovered, _ := parseDangerList(strings.Replace(gap, "Bash(*x*)", "Bash(x *)", 1))
	if f := dangerFindings(uncovered, []string{"a"}); len(f) != 1 || !strings.Contains(f[0], "must still match") {
		t.Errorf("a codex-gap no Claude Code rule covers: %v", f)
	}

	// The generated rules file: exact, every decision "prompt", nothing hand-written.
	line := `prefix_rule(pattern = ["x"], decision = "prompt", justification = "a: wait (DANGEROUS_COMMANDS.md)")`
	if f := codexRulesFindings([]byte("# generated\n"+line+"\n"), entries); len(f) != 0 {
		t.Errorf("a good rules file reported: %v", f)
	}
	if f := codexRulesFindings([]byte("# generated\n"), entries); len(f) != 1 || !strings.Contains(f[0], "missing") {
		t.Errorf("a rules file without the rule: %v", f)
	}
	extra := strings.Replace(line, `["x"]`, `["y"]`, 1)
	if f := codexRulesFindings([]byte(line+"\n"+extra+"\n"), entries); len(f) != 1 || !strings.Contains(f[0], "not in DANGEROUS_COMMANDS.md") {
		t.Errorf("a rules file with an extra rule: %v", f)
	}
	allow := strings.Replace(line, `"prompt"`, `"allow"`, 1)
	if f := codexRulesFindings([]byte(allow+"\n"), entries); len(f) != 1 || !strings.Contains(f[0], `decision "allow"`) {
		t.Errorf("a rule that allows: %v", f)
	}
	if f := codexRulesFindings([]byte(line+"\nprefix_rule(pattern = [\"y\"])\n"), entries); len(f) != 1 || !strings.Contains(f[0], "not a generated rule") {
		t.Errorf("a hand-written rule: %v", f)
	}
}
