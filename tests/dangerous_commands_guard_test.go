package tests

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Dangerous commands (AGENTS.md "Running environment"; the kit's DANGEROUS_COMMANDS.md). The kit's list is
// the one source of the commands that always wait for the user's yes, whatever the agent's mode:
//   - every entry the architect decided (requiredDangerIDs) is there, with at least one Claude Code rule,
//     one Antigravity rule and one sample command;
//   - Claude Code's .claude/settings.json "permissions.ask" holds exactly the list's Claude rules;
//   - every "hit:" sample matches a rule of each agent and no "miss:" sample matches any, as each agent's
//     docs describe matching (claudeRuleMatches, antigravityRuleMatches).
// Antigravity keeps its rules in the user's settings only (no workspace file): the user adds the list's
// Antigravity entries once, so they are checked here against the samples, not against a file.

// requiredDangerIDs are the architect's entries (TPL4): one is removed only with the architect.
var requiredDangerIDs = []string{
	"rm-recursive", "compose-down-volumes", "docker-volume-rm", "docker-system-prune", "docker-rm-force",
	"git-reset-hard", "git-push", "git-clean", "git-discard-changes", "git-branch-force-delete",
	"git-stash-drop", "git-rebase", "git-history-rewrite", "sudo", "recursive-owner-mode", "mkfs", "dd",
	"destructive-sql",
}

type dangerEntry struct {
	id                  string
	claude, antigravity []string
	hits, misses        []string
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

// dangerFindings checks a parsed list: the required entries, each entry complete, the samples against
// both agents' rules. It returns one line per problem.
func dangerFindings(entries []dangerEntry, required []string) []string {
	var out []string
	var claude, antigravity []string
	seen := map[string]bool{}
	for _, e := range entries {
		if seen[e.id] {
			out = append(out, "duplicate id "+e.id)
		}
		seen[e.id] = true
		if len(e.claude) == 0 || len(e.antigravity) == 0 || len(e.hits) == 0 {
			out = append(out, e.id+": needs at least one claude rule, one antigravity rule and one hit")
		}
		claude = append(claude, e.claude...)
		antigravity = append(antigravity, e.antigravity...)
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
	for _, e := range entries {
		for _, h := range e.hits {
			if !anyMatch(e.claude, claudeRuleMatches, h) {
				out = append(out, e.id+": no Claude Code rule of the entry asks for "+quote(h))
			}
			if !anyMatch(e.antigravity, antigravityRuleMatches, h) {
				out = append(out, e.id+": no Antigravity rule of the entry asks for "+quote(h))
			}
		}
		for _, m := range e.misses {
			if anyMatch(claude, claudeRuleMatches, m) {
				out = append(out, e.id+": a Claude Code rule asks for the harmless "+quote(m))
			}
			if anyMatch(antigravity, antigravityRuleMatches, m) {
				out = append(out, e.id+": an Antigravity rule asks for the harmless "+quote(m))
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

	good := "```text\nid: a\nclaude: Bash(x *)\nantigravity: command(x)\nhit: x y\nmiss: z\n```\n"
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
}
