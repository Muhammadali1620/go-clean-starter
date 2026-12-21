package tests

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

// The AI kit's agent files (AGENTS.md "Agent-specific notes"). They live in ai-kit/ in the template
// (git-ignored, linked or copied into the root by ai-kit/sync.sh) and at the root of a project made by
// scripts/new-project.sh. So:
//   - AGENTS.md, the one source of the rules for every agent, is at most agentsRulesMaxBytes and plain
//     ASCII: Antigravity cuts a rule file above 24,000 bytes; the cap keeps a margin;
//   - CLAUDE.md is thin: at most claudeThinMaxBytes and it imports AGENTS.md (a line "@AGENTS.md");
//   - every Claude Code command (.claude/commands/<name>.md) is byte for byte the Antigravity workflow
//     .agent/workflows/<name>.md, and its body is the Codex skill .agents/skills/<name>/SKILL.md (front
//     matter "name" and the same "description"; learn.chatgpt.com/docs/build-skills) kept explicit-only by
//     agents/openai.yaml; and the reverse; every agent file obeys the per-file cap, a workflow
//     Antigravity's 12,000-character cap (antigravity.google/docs/ide/workflows), a skill's description
//     the skills standard's 1,024 characters;
//   - the commands architect and kit-help exist, and AGENTS.md has the kit-help line;
//   - in the template, the kit's ignore block covers the root's agent files even as symlinks, and none
//     of them is public.

const (
	agentsRulesMaxBytes   = 20000
	claudeThinMaxBytes    = 1000
	workflowMaxChars      = 12000
	skillDescriptionChars = 1024
)

// requiredCommands are the commands every agent has (AGENTS.md "Agent-specific notes").
var requiredCommands = []string{"architect", "kit-help"}

// skillPolicy is every generated skill's agents/openai.yaml: Codex never picks the skill by itself.
const skillPolicy = "policy:\n  allow_implicit_invocation: false\n"

// commandFrontMatter is a command file: a front matter of exactly one description line, then the body.
var commandFrontMatter = regexp.MustCompile(`(?s)\A---\n(description: ([^\n]+))\n---\n(.*)\z`)

// skillName is the skills standard's name: lower-case letters and digits, single hyphens, at most 64.
var skillName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// skillText returns the Codex skill ai-kit/sync.sh makes from a command, or an error naming what is wrong.
func skillText(name string, command []byte) (string, error) {
	m := commandFrontMatter.FindSubmatch(command)
	if m == nil {
		return "", fmt.Errorf("front matter is not exactly one line \"description: ...\"")
	}
	if !skillName.MatchString(name) || len(name) > 64 {
		return "", fmt.Errorf("the name is not lower-case letters, digits and single hyphens, at most 64")
	}
	if n := utf8.RuneCount(m[2]); n > skillDescriptionChars {
		return "", fmt.Errorf("the description is %d characters, over %d", n, skillDescriptionChars)
	}
	if d := string(m[2]); strings.Contains(d, ": ") || strings.Contains(d, " #") || strings.ContainsAny(d[:1], "-?:,[]{}#&*!|>'\"%@`") ||
		d != strings.TrimSpace(d) {
		return "", fmt.Errorf("the description is not plain YAML text (no \": \", \" #\", no leading quote or sign)")
	}
	return "---\nname: " + name + "\n" + string(m[1]) + "\n---\n" + string(m[3]), nil
}

// kitIgnoreBlockStart and kitIgnoreBlockEnd delimit the template's private block in .gitignore
// (scripts/new-project.sh removes it).
const (
	kitIgnoreBlockStart = "# >>> ai-kit"
	kitIgnoreBlockEnd   = "# <<< ai-kit"
)

// privateRootPaths are the template root's kit paths: never public while the block is in .gitignore.
var privateRootPaths = []string{"ai-kit", "AGENTS.md", "CLAUDE.md", "GEMINI.md", "DANGEROUS_COMMANDS.md", ".agent", ".agents", ".codex",
	"planning", ".claude/commands", ".claude/settings.json"}

// agentKitBase returns where the kit's agent files are: ai-kit/ in the template, the root in a project
// that has the kit (planning/, AGENTS.md or CLAUDE.md), "" when there is no kit (a public clone).
func agentKitBase(root string) string {
	if isDir(filepath.Join(root, "ai-kit")) {
		return filepath.Join(root, "ai-kit")
	}
	for _, p := range []string{"planning", "AGENTS.md", "CLAUDE.md"} {
		if _, err := os.Stat(filepath.Join(root, p)); err == nil {
			return root
		}
	}
	return ""
}

// checkRulesSize returns an error naming the size when raw is over limit bytes.
func checkRulesSize(name string, raw []byte, limit int) error {
	if len(raw) > limit {
		return fmt.Errorf("%s is %d bytes (%d characters), over the %d-byte limit: move long explanations to CONTRIBUTING.md",
			name, len(raw), utf8.RuneCount(raw), limit)
	}
	return nil
}

// nonASCIILines returns "line N" for every line of raw with a byte above 0x7F.
func nonASCIILines(raw []byte) []string {
	var out []string
	for i, line := range bytes.Split(raw, []byte("\n")) {
		for _, b := range line {
			if b > 0x7F {
				out = append(out, "line "+itoa(i+1))
				break
			}
		}
	}
	return out
}

// hasImportLine reports whether raw has a line that is exactly "@AGENTS.md".
func hasImportLine(raw []byte) bool {
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "@AGENTS.md" {
			return true
		}
	}
	return false
}

// mdNames returns the *.md file names directly in dir (none when dir is missing).
func mdNames(dir string) map[string]bool {
	names := map[string]bool{}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	for _, p := range paths {
		names[filepath.Base(p)] = true
	}
	return names
}

// skillNames returns the folder names under dir as "<name>.md" (none when dir is missing).
func skillNames(dir string) map[string]bool {
	names := map[string]bool{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			names[e.Name()+".md"] = true
		}
	}
	return names
}

// commandSyncFindings compares base/.claude/commands with base/.agent/workflows (the same names, the same
// bytes) and with base/.agents/skills (a folder per command: SKILL.md made from the command, and the
// explicit-only agents/openai.yaml).
func commandSyncFindings(base string) []string {
	commands := filepath.Join(base, ".claude", "commands")
	workflows := filepath.Join(base, ".agent", "workflows")
	skills := filepath.Join(base, ".agents", "skills")
	all := mdNames(commands)
	for n := range mdNames(workflows) {
		all[n] = true
	}
	for n := range skillNames(skills) {
		all[n] = true
	}
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []string
	for _, n := range names {
		c, cErr := os.ReadFile(filepath.Join(commands, n))
		w, wErr := os.ReadFile(filepath.Join(workflows, n))
		switch {
		case cErr != nil && wErr == nil:
			out = append(out, ".agent/workflows/"+n+" has no .claude/commands/"+n)
		case cErr == nil && wErr != nil:
			out = append(out, ".claude/commands/"+n+" has no .agent/workflows/"+n)
		case cErr == nil && !bytes.Equal(c, w):
			out = append(out, ".claude/commands/"+n+" and .agent/workflows/"+n+" differ")
		}
		if cErr != nil {
			if skillNames(skills)[n] {
				out = append(out, ".agents/skills/"+strings.TrimSuffix(n, ".md")+" has no .claude/commands/"+n)
			}
			continue
		}
		name := strings.TrimSuffix(n, ".md")
		want, err := skillText(name, c)
		if err != nil {
			out = append(out, ".claude/commands/"+n+": "+err.Error())
			continue
		}
		if got, err := os.ReadFile(filepath.Join(skills, name, "SKILL.md")); err != nil {
			out = append(out, ".claude/commands/"+n+" has no .agents/skills/"+name+"/SKILL.md")
		} else if string(got) != want {
			out = append(out, ".claude/commands/"+n+" and .agents/skills/"+name+"/SKILL.md differ")
		}
		if got, err := os.ReadFile(filepath.Join(skills, name, "agents", "openai.yaml")); err != nil || string(got) != skillPolicy {
			out = append(out, ".agents/skills/"+name+"/agents/openai.yaml is not the explicit-only policy")
		}
	}
	return out
}

// kitIgnoreBlock returns the lines of .gitignore's kit block, and whether the block is there.
func kitIgnoreBlock(gitignore string) ([]string, bool) {
	var block []string
	in, found := false, false
	for _, line := range strings.Split(gitignore, "\n") {
		switch {
		case strings.HasPrefix(line, kitIgnoreBlockStart):
			in, found = true, true
		case strings.HasPrefix(line, kitIgnoreBlockEnd):
			in = false
		case in:
			block = append(block, line)
		}
	}
	return block, found
}

// publicPaths returns what git would publish in dir: tracked files plus new files not ignored.
func publicPaths(t *testing.T, dir string) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "ls-files", "-co", "--exclude-standard", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files in %s: %v", dir, err)
	}
	var paths []string
	for _, p := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// privatePathFindings returns the public paths that are, or sit under, a private root path.
func privatePathFindings(public []string) []string {
	var out []string
	for _, p := range public {
		for _, private := range privateRootPaths {
			if p == private || strings.HasPrefix(p, private+"/") {
				out = append(out, p)
			}
		}
	}
	return out
}

func TestAgentFiles_RulesSize(t *testing.T) {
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
	raw, err := os.ReadFile(filepath.Join(base, "AGENTS.md"))
	if err != nil {
		t.Fatalf("the kit has no AGENTS.md (the rules for every agent): %v", err)
	}
	if err := checkRulesSize("AGENTS.md", raw, agentsRulesMaxBytes); err != nil {
		t.Error(err)
	}
	if lines := nonASCIILines(raw); len(lines) > 0 {
		t.Errorf("AGENTS.md is plain ASCII (bytes = characters for the size limit); non-ASCII on %s", strings.Join(lines, ", "))
	}
	// Every other agent file obeys the same per-file cap.
	for _, dir := range []string{".agent", ".agents", ".codex", filepath.Join(".claude", "commands")} {
		_ = filepath.WalkDir(filepath.Join(base, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Error(err)
				return nil
			}
			rel, _ := filepath.Rel(base, p)
			if err := checkRulesSize(filepath.ToSlash(rel), raw, agentsRulesMaxBytes); err != nil {
				t.Error(err)
			}
			if strings.Contains(filepath.ToSlash(rel), "/workflows/") && utf8.RuneCount(raw) > workflowMaxChars {
				t.Errorf("%s is %d characters, over Antigravity's %d-character workflow cap", filepath.ToSlash(rel),
					utf8.RuneCount(raw), workflowMaxChars)
			}
			return nil
		})
	}
	t.Logf("AGENTS.md: %d bytes of %d", len(raw), agentsRulesMaxBytes)
}

func TestAgentFiles_SizeLimitFixtures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		size int
		ok   bool
	}{{agentsRulesMaxBytes - 1, true}, {agentsRulesMaxBytes, true}, {agentsRulesMaxBytes + 1, false}} {
		err := checkRulesSize("AGENTS.md", bytes.Repeat([]byte("a"), tc.size), agentsRulesMaxBytes)
		if (err == nil) != tc.ok {
			t.Errorf("%d bytes: got %v, want ok=%v", tc.size, err, tc.ok)
		}
		if err != nil && !strings.Contains(err.Error(), itoa(tc.size)+" bytes") {
			t.Errorf("the error names the size: %v", err)
		}
	}
	if got := nonASCIILines([]byte("plain\nnot \xe2\x80\x94 plain\n")); len(got) != 1 || got[0] != "line 2" {
		t.Errorf("non-ASCII lines: %v", got)
	}
}

func TestAgentFiles_ClaudeIsThin(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	base := agentKitBase(root)
	if base == "" {
		t.Log("no AI kit here (a public clone)")
		return
	}
	raw, err := os.ReadFile(filepath.Join(base, "CLAUDE.md"))
	if err != nil {
		t.Fatalf("the kit has no CLAUDE.md: %v", err)
	}
	if len(raw) > claudeThinMaxBytes {
		t.Errorf("CLAUDE.md is %d bytes, over %d: the rules belong in AGENTS.md", len(raw), claudeThinMaxBytes)
	}
	if !hasImportLine(raw) {
		t.Error(`CLAUDE.md does not import the rules: it needs a line "@AGENTS.md"`)
	}
	if hasImportLine([]byte("# Claude Code\n\nSee AGENTS.md.\n")) || !hasImportLine([]byte("x\n@AGENTS.md\n")) {
		t.Error("hasImportLine misreads its fixtures")
	}
}

func TestAgentFiles_CommandsInSync(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if base := agentKitBase(root); base != "" {
		if f := commandSyncFindings(base); len(f) > 0 {
			fix := "copy each .claude/commands/<name>.md to .agent/workflows/<name>.md and make its .agents/skills/<name>/ as ai-kit/sync.sh does"
			if filepath.Base(base) == "ai-kit" {
				fix = "run ai-kit/sync.sh"
			}
			t.Errorf("Claude Code commands, Antigravity workflows and Codex skills are one text (%s):\n%s", fix, strings.Join(f, "\n"))
		}
	}
	// The comparison sees a missing twin, a one-byte difference, an orphan skill and a skill edited by hand.
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := "---\ndescription: d\n---\nbody\n"
	write(".claude/commands/a.md", cmd)
	write(".agent/workflows/a.md", cmd)
	write(".agents/skills/a/SKILL.md", "---\nname: a\ndescription: d\n---\nbody\n")
	write(".agents/skills/a/agents/openai.yaml", skillPolicy)
	if f := commandSyncFindings(dir); len(f) != 0 {
		t.Errorf("equal files reported: %v", f)
	}
	write(".agent/workflows/a.md", "---\ndescription: d\n---\nBody\n")
	write(".agents/skills/a/SKILL.md", "---\nname: a\ndescription: d\n---\nBody\n")
	write(".claude/commands/b.md", cmd)
	write(".agent/workflows/c.md", "only there\n")
	write(".agents/skills/d/SKILL.md", "only a skill\n")
	write(".claude/commands/e.md", "no front matter\n")
	write(".agent/workflows/e.md", "no front matter\n")
	write(".claude/commands/f.md", "---\ndescription: Run: now\n---\nx\n")
	write(".agent/workflows/f.md", "---\ndescription: Run: now\n---\nx\n")
	want := []string{
		".claude/commands/a.md and .agent/workflows/a.md differ",
		".claude/commands/a.md and .agents/skills/a/SKILL.md differ",
		".claude/commands/b.md has no .agent/workflows/b.md",
		".claude/commands/b.md has no .agents/skills/b/SKILL.md",
		".agents/skills/b/agents/openai.yaml is not the explicit-only policy",
		".agent/workflows/c.md has no .claude/commands/c.md",
		".agents/skills/d has no .claude/commands/d.md",
		`.claude/commands/e.md: front matter is not exactly one line "description: ..."`,
		`.claude/commands/f.md: the description is not plain YAML text (no ": ", " #", no leading quote or sign)`,
	}
	if got := commandSyncFindings(dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The commands every agent has, and the AGENTS.md line that makes kit-help work where a command file is not
// installed.
func TestAgentFiles_RequiredCommands(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	base := agentKitBase(root)
	if base == "" {
		t.Log("no AI kit here (a public clone)")
		return
	}
	for _, name := range requiredCommands {
		if _, err := os.Stat(filepath.Join(base, ".claude", "commands", name+".md")); err != nil {
			t.Errorf("the kit has no .claude/commands/%s.md (every agent's %s): %v", name, name, err)
		}
	}
}

// kitHelpLineFindings returns what the AGENTS.md kit-help line misses: a line naming kit-help, the two
// guides and the guide's "Teaching order" section by its title and number.
func kitHelpLineFindings(agents string) []string {
	var block string
	for _, item := range strings.Split(agents, "\n- ") {
		if strings.HasPrefix(item, "`kit-help`") {
			block = item
		}
	}
	if block == "" {
		return []string{"AGENTS.md has no bullet starting with `kit-help`"}
	}
	var out []string
	for _, want := range []string{"planning/KIT_GUIDE.md", "planning/KIT_GUIDE.ru.md", "ai-kit/planning/", `"Teaching order (for the agent)"`,
		"section " + kitGuideTeachingSection} {
		if !strings.Contains(block, want) {
			out = append(out, "the AGENTS.md kit-help bullet does not name "+want)
		}
	}
	return out
}

func TestAgentFiles_KitHelpLine(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	if base := agentKitBase(root); base != "" {
		raw, err := os.ReadFile(filepath.Join(base, "AGENTS.md"))
		if err != nil {
			t.Fatal(err)
		}
		if f := kitHelpLineFindings(string(raw)); len(f) > 0 {
			t.Errorf("kit-help must work in every agent, also without a command file:\n%s", strings.Join(f, "\n"))
		}
	}
	good := "- x\n- `kit-help` (typed): read `planning/KIT_GUIDE.ru.md` or `planning/KIT_GUIDE.md` (template: `ai-kit/planning/`)\n" +
		"  and follow \"Teaching order (for the agent)\" (section 10).\n- y\n"
	if f := kitHelpLineFindings(good); len(f) != 0 {
		t.Errorf("a good line reported: %v", f)
	}
	if f := kitHelpLineFindings(strings.Replace(good, "`kit-help`", "`kit_help`", 1)); len(f) != 1 || !strings.Contains(f[0], "no bullet") {
		t.Errorf("a missing line: %v", f)
	}
	if f := kitHelpLineFindings(strings.Replace(good, "Teaching order", "Order", 1)); len(f) != 1 || !strings.Contains(f[0], "Teaching order") {
		t.Errorf("a line without the section: %v", f)
	}
}

// The template's kit block ignores the root's agent files whether they are files, folders or symlinks
// (a pattern with a trailing slash matches a folder, never a symlink to one).
func TestAgentFiles_IgnoreBlockCoversLinks(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	gitignore, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		t.Fatal(err)
	}
	block, found := kitIgnoreBlock(string(gitignore))
	if !found {
		t.Log("no kit block in .gitignore (a project: its agent files are committed)")
		return
	}
	for _, mode := range []string{"files", "links"} {
		dir := t.TempDir()
		git := func(args ...string) {
			if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		git("init", "-q")
		mustWrite := func(rel, body string) {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		mustWrite(".gitignore", strings.Join(block, "\n")+"\n")
		mustWrite("public.txt", "public\n")
		mustWrite("ai-kit/AGENTS.md", "rules\n")
		mustWrite("ai-kit/CLAUDE.md", "@AGENTS.md\n")
		mustWrite("ai-kit/.agent/workflows/a.md", "a\n")
		mustWrite("ai-kit/.claude/commands/a.md", "a\n")
		mustWrite("ai-kit/.agents/skills/a/SKILL.md", "a\n")
		mustWrite("ai-kit/.codex/rules/dangerous.rules", "r\n")
		mustWrite("ai-kit/.claude/settings.json", "{}\n")
		mustWrite("ai-kit/DANGEROUS_COMMANDS.md", "list\n")
		mustWrite("planning/STATE.md", "state\n")
		links := map[string]string{
			"AGENTS.md": "ai-kit/AGENTS.md", "CLAUDE.md": "ai-kit/CLAUDE.md", ".agent": "ai-kit/.agent",
			".agents": "ai-kit/.agents", ".codex": "ai-kit/.codex",
			".claude/commands": "../ai-kit/.claude/commands", ".claude/settings.json": "../ai-kit/.claude/settings.json",
			"DANGEROUS_COMMANDS.md": "ai-kit/DANGEROUS_COMMANDS.md",
		}
		for rel, target := range links {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if mode == "links" {
				if err := os.Symlink(target, p); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := exec.Command("cp", "-R", filepath.Join(filepath.Dir(p), filepath.FromSlash(target)), p).Run(); err != nil {
				t.Fatalf("cp %s: %v", rel, err)
			}
		}
		public := publicPaths(t, dir)
		if f := privatePathFindings(public); len(f) > 0 {
			t.Errorf("%s: the kit block of .gitignore leaves these public: %v", mode, f)
		}
		if strings.Join(public, ",") != ".gitignore,public.txt" {
			t.Errorf("%s: public paths %v, want only .gitignore and public.txt", mode, public)
		}
	}
}

// In the template, the root's agent files (links or copies made by ai-kit/sync.sh) are private and,
// when present, the kit's own text.
func TestAgentFiles_TemplateRootPrivate(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	kit := filepath.Join(root, "ai-kit")
	if !isDir(kit) {
		t.Log("not the template with its kit: nothing to check")
		return
	}
	if f := privatePathFindings(publicPaths(t, root)); len(f) > 0 {
		t.Errorf("kit files the template would publish (keep them in .gitignore's ai-kit block):\n%s", strings.Join(f, "\n"))
	}
	for _, rel := range []string{"AGENTS.md", "CLAUDE.md", "DANGEROUS_COMMANDS.md", ".agent", ".agents", ".codex", ".claude/commands", ".claude/settings.json"} {
		rootPath := filepath.Join(root, filepath.FromSlash(rel))
		if _, err := os.Stat(rootPath); err != nil {
			t.Logf("the root has no %s (run ai-kit/sync.sh to link the kit)", rel)
			continue
		}
		_ = filepath.WalkDir(filepath.Join(kit, filepath.FromSlash(rel)), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			sub, _ := filepath.Rel(kit, p)
			want, err := os.ReadFile(p)
			if err != nil {
				t.Error(err)
				return nil
			}
			got, err := os.ReadFile(filepath.Join(root, sub))
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("the root's %s is not ai-kit/%s (run ai-kit/sync.sh)", filepath.ToSlash(sub), filepath.ToSlash(sub))
			}
			return nil
		})
	}
}
