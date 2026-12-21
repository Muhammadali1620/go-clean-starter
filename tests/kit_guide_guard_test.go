package tests

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The kit guides (AGENTS.md "Agent-specific notes", the kit-help line): planning/KIT_GUIDE.md, the English
// source, and planning/KIT_GUIDE.ru.md, its Russian copy (ai-kit/planning/ in the template). So:
//   - both have the same numbered "##" and "###" headings in the same order (the numbers are compared, not
//     the words), every such heading is numbered, and both have the same code spans: the inline ones and the
//     command lines of the fenced blocks without their "#" comments;
//   - the English one is at most kitGuideMaxBytes, the Russian one at most kitGuideRuMaxBytes;
//   - the last "##" section of both is kitGuideTeachingSection, in English "Teaching order (for the agent)",
//     and the kit-help command names it by that number (the AGENTS.md line: TestAgentFiles_KitHelpLine);
//   - every "./ops <command>" they name is a command of ./ops help's table;
//   - every repository path they name exists: kit paths in the kit, "ai-kit/..." in the template only, the
//     rest in the root (guidePathOf says which spans are paths: a span's first word only, so a path inside
//     a command is checked where it also stands alone).

const (
	kitGuideMaxBytes   = 20000
	kitGuideRuMaxBytes = 40000
	// kitGuideTeachingSection is the number of the section kit-help follows, in both guides.
	kitGuideTeachingSection = "10"
	kitGuideTeachingTitle   = "## " + kitGuideTeachingSection + ". Teaching order (for the agent)"
)

var (
	guideHeading     = regexp.MustCompile(`^(#{2,3}) (\d+(?:\.\d+)?)[. ]`)
	guideAnyHeading  = regexp.MustCompile(`^#{2,3} `)
	guideInlineSpan  = regexp.MustCompile("`([^`]+)`")
	guideLineComment = regexp.MustCompile(`\s+#.*$`)
	guideOpsCommand  = regexp.MustCompile(`\./ops[ \t]+([a-z][a-z0-9-]*)`)
	opsHelpRow       = regexp.MustCompile(`^#   ([a-z][a-z0-9-]*)\s`)
	guideFileName    = regexp.MustCompile(`^[A-Za-z0-9_.-]+\.(md|sh|json|yml|yaml|toml|rules)$`)
)

// guideFacts is what the parity check compares.
type guideFacts struct {
	headings   []string // "## 4", "### 4.1"
	unnumbered []string // "##" or "###" headings without a number
	spans      []string // inline code spans and fenced command lines, in order
}

func parseGuide(text string) guideFacts {
	var f guideFacts
	fenced := false
	for i, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			if cmd := strings.TrimSpace(guideLineComment.ReplaceAllString(line, "")); cmd != "" {
				f.spans = append(f.spans, cmd)
			}
			continue
		}
		if m := guideHeading.FindStringSubmatch(line); m != nil {
			f.headings = append(f.headings, m[1]+" "+m[2])
		} else if guideAnyHeading.MatchString(line) {
			f.unnumbered = append(f.unnumbered, fmt.Sprintf("line %d: %s", i+1, line))
		}
		for _, m := range guideInlineSpan.FindAllStringSubmatch(line, -1) {
			f.spans = append(f.spans, m[1])
		}
	}
	return f
}

// guideParityFindings compares the English source with the Russian copy.
func guideParityFindings(en, ru guideFacts) []string {
	var out []string
	for _, u := range en.unnumbered {
		out = append(out, "KIT_GUIDE.md: a heading without a number, "+u)
	}
	for _, u := range ru.unnumbered {
		out = append(out, "KIT_GUIDE.ru.md: a heading without a number, "+u)
	}
	if !slices.Equal(en.headings, ru.headings) {
		out = append(out, fmt.Sprintf("the numbered headings differ:\n  KIT_GUIDE.md:    %s\n  KIT_GUIDE.ru.md: %s",
			strings.Join(en.headings, ", "), strings.Join(ru.headings, ", ")))
	}
	set := func(spans []string) map[string]bool {
		m := map[string]bool{}
		for _, s := range spans {
			m[s] = true
		}
		return m
	}
	enSet, ruSet := set(en.spans), set(ru.spans)
	var only []string
	for s := range enSet {
		if !ruSet[s] {
			only = append(only, "a code span only in KIT_GUIDE.md: "+quote(s))
		}
	}
	for s := range ruSet {
		if !enSet[s] {
			only = append(only, "a code span only in KIT_GUIDE.ru.md: "+quote(s))
		}
	}
	sort.Strings(only)
	return append(out, only...)
}

// guideTeachingFindings checks that kit-help can find its section: the last "##" section of both guides is
// kitGuideTeachingSection, with kitGuideTeachingTitle in English, and the command names that number.
func guideTeachingFindings(en, ru guideFacts, enText, command string) []string {
	var out []string
	last := func(f guideFacts) string {
		h := ""
		for _, x := range f.headings {
			if strings.HasPrefix(x, "## ") {
				h = x
			}
		}
		return h
	}
	for name, f := range map[string]guideFacts{"KIT_GUIDE.md": en, "KIT_GUIDE.ru.md": ru} {
		if got := last(f); got != "## "+kitGuideTeachingSection {
			out = append(out, name+": the last section is "+quote(got)+", want the teaching order, ## "+kitGuideTeachingSection)
		}
	}
	if !slices.Contains(strings.Split(enText, "\n"), kitGuideTeachingTitle) {
		out = append(out, "KIT_GUIDE.md has no heading "+quote(kitGuideTeachingTitle))
	}
	if !strings.Contains(command, `"Teaching order (for the agent)" (section `+kitGuideTeachingSection+`)`) {
		out = append(out, "the kit-help command does not name \"Teaching order (for the agent)\" (section "+kitGuideTeachingSection+")")
	}
	sort.Strings(out)
	return out
}

// opsHelpCommands returns the commands of ./ops help's table (the ops file's header, as tests/ops reads it),
// and the ones its "HOW TO USE" lines name (./ops help).
func opsHelpCommands(root string) (map[string]bool, error) {
	raw, err := os.ReadFile(filepath.Join(root, "ops"))
	if err != nil {
		return nil, err
	}
	src := string(raw)
	start, end := strings.Index(src, "#   COMMAND "), strings.Index(src, "# ops NEVER DOES THESE")
	if start < 0 || end < start {
		return nil, fmt.Errorf("ops: no help table")
	}
	out := map[string]bool{}
	for _, l := range strings.Split(src[start:end], "\n") {
		if m := opsHelpRow.FindStringSubmatch(l); m != nil {
			out[m[1]] = true
		}
	}
	for _, m := range guideOpsCommand.FindAllStringSubmatch(src[:start], -1) {
		out[m[1]] = true
	}
	return out, nil
}

// guideOpsFindings returns every "./ops <command>" of a guide that ./ops does not have.
func guideOpsFindings(name, text string, known map[string]bool) []string {
	var out []string
	for _, m := range guideOpsCommand.FindAllStringSubmatch(text, -1) {
		if !known[m[1]] {
			out = append(out, name+": ./ops has no command "+quote(m[1]))
		}
	}
	return out
}

// guidePathOf returns the repository path a code span names, if it names one: the span's first word when
// it has a "/" or a file extension, and is not ./ops, an agent command (/plan, $architect), a home path, a
// flag or a folder outside the repository. A "<placeholder>" element cuts the path to its folder.
func guidePathOf(span string) (string, bool) {
	word, _, _ := strings.Cut(span, " ")
	for _, prefix := range []string{"./ops", "/", "$", "~", "-", "../", "http"} {
		if strings.HasPrefix(word, prefix) {
			return "", false
		}
	}
	if !strings.Contains(word, "/") && !guideFileName.MatchString(word) {
		return "", false
	}
	if i := strings.Index(word, "<"); i >= 0 {
		word = word[:strings.LastIndex(word[:i], "/")+1]
		if word == "" {
			return "", false
		}
	}
	return strings.TrimSuffix(word, "/"), true
}

// guideMadeAtRunTime are paths a guide names that exist only once a script made them (never in a clone).
var guideMadeAtRunTime = map[string]bool{"env/.env": true}

// guideKitRoots are the first path elements that live in the kit (ai-kit/ in the template).
var guideKitRoots = map[string]bool{"planning": true, "AGENTS.md": true, "CLAUDE.md": true, "DANGEROUS_COMMANDS.md": true,
	".claude": true, ".agent": true, ".agents": true, ".codex": true}

// guidePathFindings returns every path of the spans that does not exist (exists answers for one path).
func guidePathFindings(name string, spans []string, exists func(string) bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range spans {
		p, ok := guidePathOf(s)
		if !ok || seen[p] || guideMadeAtRunTime[p] {
			continue
		}
		seen[p] = true
		if !exists(p) {
			out = append(out, name+": the path "+quote(p)+" does not exist")
		}
	}
	return out
}

// guidePathExists resolves a guide path in the template (base = root/ai-kit) or a project (base = root).
func guidePathExists(root, base string) func(string) bool {
	stat := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}
	return func(p string) bool {
		first, _, _ := strings.Cut(p, "/")
		switch {
		case first == "ai-kit":
			return base == root || stat(filepath.Join(root, filepath.FromSlash(p))) // a project has no ai-kit/
		case guideKitRoots[first]:
			return stat(filepath.Join(base, filepath.FromSlash(p)))
		case !strings.Contains(p, "/"):
			return stat(filepath.Join(root, p)) || stat(filepath.Join(base, p)) || stat(filepath.Join(base, "planning", p))
		}
		return stat(filepath.Join(root, filepath.FromSlash(p)))
	}
}

// readGuides returns both guides of the kit, or ok=false when there is no kit (a public clone).
func readGuides(t *testing.T) (root, base, en, ru string, ok bool) {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	base = agentKitBase(root)
	if base == "" {
		t.Log("no AI kit here (a public clone): only the fixture tests run")
		return "", "", "", "", false
	}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(base, "planning", name))
		if err != nil {
			t.Fatalf("the kit has no planning/%s: %v", name, err)
		}
		return string(raw)
	}
	return root, base, read("KIT_GUIDE.md"), read("KIT_GUIDE.ru.md"), true
}

func TestKitGuide_Parity(t *testing.T) {
	t.Parallel()
	_, base, en, ru, ok := readGuides(t)
	if !ok {
		return
	}
	if f := guideParityFindings(parseGuide(en), parseGuide(ru)); len(f) > 0 {
		t.Errorf("KIT_GUIDE.ru.md is the Russian copy of KIT_GUIDE.md: the same numbered sections and code spans:\n%s",
			strings.Join(f, "\n"))
	}
	command, err := os.ReadFile(filepath.Join(base, ".claude", "commands", "kit-help.md"))
	if err != nil {
		t.Fatalf("the kit has no .claude/commands/kit-help.md: %v", err)
	}
	if f := guideTeachingFindings(parseGuide(en), parseGuide(ru), en, string(command)); len(f) > 0 {
		t.Errorf("kit-help follows the guides' teaching order:\n%s", strings.Join(f, "\n"))
	}
	if err := checkRulesSize("KIT_GUIDE.md", []byte(en), kitGuideMaxBytes); err != nil {
		t.Error(err)
	}
	if err := checkRulesSize("KIT_GUIDE.ru.md", []byte(ru), kitGuideRuMaxBytes); err != nil {
		t.Error(err)
	}
	t.Logf("KIT_GUIDE.md %d bytes of %d, KIT_GUIDE.ru.md %d bytes of %d, %d headings, %d code spans",
		len(en), kitGuideMaxBytes, len(ru), kitGuideRuMaxBytes, len(parseGuide(en).headings), len(parseGuide(en).spans))
}

func TestKitGuide_OpsCommandsExist(t *testing.T) {
	t.Parallel()
	root, _, en, ru, ok := readGuides(t)
	if !ok {
		return
	}
	known, err := opsHelpCommands(root)
	if err != nil {
		t.Fatal(err)
	}
	f := append(guideOpsFindings("KIT_GUIDE.md", en, known), guideOpsFindings("KIT_GUIDE.ru.md", ru, known)...)
	if len(f) > 0 {
		t.Errorf("the guides name ops commands that do not exist (./ops help lists them):\n%s", strings.Join(f, "\n"))
	}
	t.Logf("%d ./ops commands named, %d known", len(guideOpsCommand.FindAllString(en, -1)), len(known))
}

func TestKitGuide_PathsExist(t *testing.T) {
	t.Parallel()
	root, base, en, ru, ok := readGuides(t)
	if !ok {
		return
	}
	exists := guidePathExists(root, base)
	f := append(guidePathFindings("KIT_GUIDE.md", parseGuide(en).spans, exists),
		guidePathFindings("KIT_GUIDE.ru.md", parseGuide(ru).spans, exists)...)
	if len(f) > 0 {
		t.Errorf("the guides name paths that do not exist:\n%s", strings.Join(f, "\n"))
	}
	n := 0
	for _, s := range parseGuide(en).spans {
		if _, ok := guidePathOf(s); ok {
			n++
		}
	}
	if n < 10 {
		t.Fatalf("only %d path spans found in KIT_GUIDE.md: the check is blind", n)
	}
	t.Logf("%d path spans checked", n)
}

// The worker's setup (ROLE.md section 3): planning/AGENT_SETUP.md holds the facts per agent and the decision
// table the architect proposes from. ROLE.md and both guides link it; it has a section for each agent and the
// decision table, and stays within agentSetupMaxBytes.

const agentSetupMaxBytes = 12000

// agentSetupLink is how ROLE.md and the guides name the file.
const agentSetupLink = "planning/AGENT_SETUP.md"

// agentSetupSections are words each of which some "##" heading of AGENT_SETUP.md contains.
var agentSetupSections = []string{"Claude Code", "Antigravity", "Codex", "decision table"}

// agentSetupFindings returns what is missing: a link in ROLE.md or a guide, a section of AGENT_SETUP.md, or
// room under its size cap.
func agentSetupFindings(role, en, ru, setup string) []string {
	var out []string
	for _, f := range []struct{ name, text string }{{"ROLE.md", role}, {"KIT_GUIDE.md", en}, {"KIT_GUIDE.ru.md", ru}} {
		if !strings.Contains(f.text, agentSetupLink) {
			out = append(out, f.name+" does not link "+agentSetupLink)
		}
	}
	var headings []string
	for _, line := range strings.Split(setup, "\n") {
		if strings.HasPrefix(line, "## ") {
			headings = append(headings, strings.ToLower(line))
		}
	}
	for _, want := range agentSetupSections {
		if !slices.ContainsFunc(headings, func(h string) bool { return strings.Contains(h, strings.ToLower(want)) }) {
			out = append(out, "AGENT_SETUP.md has no \"##\" section on "+quote(want))
		}
	}
	if len(setup) > agentSetupMaxBytes {
		out = append(out, fmt.Sprintf("AGENT_SETUP.md is %d bytes, over its %d-byte cap", len(setup), agentSetupMaxBytes))
	}
	sort.Strings(out)
	return out
}

func TestKitGuide_AgentSetupLinked(t *testing.T) {
	t.Parallel()
	_, base, en, ru, ok := readGuides(t)
	if !ok {
		return
	}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(base, "planning", name))
		if err != nil {
			t.Fatalf("the kit has no planning/%s: %v", name, err)
		}
		return string(raw)
	}
	role, setup := read("ROLE.md"), read("AGENT_SETUP.md")
	if f := agentSetupFindings(role, en, ru, setup); len(f) > 0 {
		t.Errorf("the architect proposes the worker's setup from planning/AGENT_SETUP.md:\n%s", strings.Join(f, "\n"))
	}
	t.Logf("AGENT_SETUP.md %d bytes of %d", len(setup), agentSetupMaxBytes)
}

// agentSetupFindings sees each missing link, a missing section and an oversized file.
func TestKitGuide_AgentSetupFixtures(t *testing.T) {
	t.Parallel()
	link := "see `" + agentSetupLink + "`\n"
	setup := "# S\n\n## 1. Which agent\n\n## 2. Claude Code\n\n## 3. Antigravity\n\n## 4. Codex\n\n## 5. The decision table\n"
	if f := agentSetupFindings(link, link, link, setup); len(f) != 0 {
		t.Errorf("a good kit reported: %v", f)
	}
	for i, name := range []string{"ROLE.md", "KIT_GUIDE.md", "KIT_GUIDE.ru.md"} {
		texts := []string{link, link, link}
		texts[i] = "no link here\n"
		if f := agentSetupFindings(texts[0], texts[1], texts[2], setup); len(f) != 1 || !strings.HasPrefix(f[0], name+" ") {
			t.Errorf("%s without the link: %v", name, f)
		}
	}
	for _, section := range agentSetupSections {
		cut := strings.Replace(strings.ToLower(setup), strings.ToLower(section), "x", 1)
		if f := agentSetupFindings(link, link, link, cut); len(f) != 1 || !strings.Contains(f[0], quote(section)) {
			t.Errorf("AGENT_SETUP.md without %q: %v", section, f)
		}
	}
	if f := agentSetupFindings(link, link, link, setup+strings.Repeat("x", agentSetupMaxBytes)); len(f) != 1 ||
		!strings.Contains(f[0], "cap") {
		t.Errorf("an oversized AGENT_SETUP.md: %v", f)
	}
}

// The parsers see a missing section, a differing code span, an unknown ops command and a missing path.
func TestKitGuide_Fixtures(t *testing.T) {
	t.Parallel()
	en := "# T\n\n## 1. One\n\n`planning/A.md` and `./ops dev all`\n\n```bash\n./ops test   # all\n```\n\n### 1.1 Sub\n\n## 2. Two\n"
	ru := "# Т\n\n## 1. Один\n\n`planning/A.md` и `./ops dev all`\n\n```bash\n./ops test   # все\n```\n\n### 1.1 Под\n\n## 2. Два\n"
	if f := guideParityFindings(parseGuide(en), parseGuide(ru)); len(f) != 0 {
		t.Errorf("a faithful copy reported: %v", f)
	}
	if f := guideParityFindings(parseGuide(en), parseGuide(strings.Replace(ru, "### 1.1 Под\n", "", 1))); len(f) != 1 ||
		!strings.Contains(f[0], "headings differ") {
		t.Errorf("a missing section: %v", f)
	}
	if f := guideParityFindings(parseGuide(en), parseGuide(strings.Replace(ru, "./ops test", "./ops check", 1))); len(f) != 2 {
		t.Errorf("a differing fenced command: %v", f)
	}
	if f := guideParityFindings(parseGuide(en), parseGuide(strings.Replace(ru, "## 2. Два", "## Два", 1))); len(f) != 2 ||
		!strings.Contains(strings.Join(f, "\n"), "without a number") {
		t.Errorf("an unnumbered heading: %v", f)
	}

	tEn := en + "\n## 10. Teaching order (for the agent)\n"
	tRu := ru + "\n## 10. Порядок обучения (для агента)\n"
	cmd := `follow "Teaching order (for the agent)" (section 10)`
	if f := guideTeachingFindings(parseGuide(tEn), parseGuide(tRu), tEn, cmd); len(f) != 0 {
		t.Errorf("a good teaching section reported: %v", f)
	}
	if f := guideTeachingFindings(parseGuide(tEn), parseGuide(ru), tEn, cmd); len(f) != 1 || !strings.Contains(f[0], "KIT_GUIDE.ru.md") {
		t.Errorf("a Russian guide without section 10: %v", f)
	}
	if f := guideTeachingFindings(parseGuide(tEn), parseGuide(tRu), tEn, strings.Replace(cmd, "10", "9", 1)); len(f) != 1 || !strings.Contains(f[0], "command") {
		t.Errorf("a command naming another section: %v", f)
	}
	if f := guideOpsFindings("g", "see ./ops\nstatus", map[string]bool{}); len(f) != 0 {
		t.Errorf("./ops at a line end is not a command: %v", f)
	}

	known := map[string]bool{"dev": true, "test": true}
	if f := guideOpsFindings("g", en, known); len(f) != 0 {
		t.Errorf("known ops commands reported: %v", f)
	}
	if f := guideOpsFindings("g", en+"\n`./ops nosuch`\n", known); len(f) != 1 || !strings.Contains(f[0], `"nosuch"`) {
		t.Errorf("an unknown ops command: %v", f)
	}

	for span, want := range map[string]string{
		"planning/tasks/<ID>.md": "planning/tasks", "planning/": "planning", "AGENTS.md": "AGENTS.md",
		"scripts/new-project.sh ../a b/c": "scripts/new-project.sh", ".codex/rules/dangerous.rules": ".codex/rules/dangerous.rules",
		"./ops dev": "", "/plan Read planning/tasks/<ID>.md and make a plan.": "", "$architect": "", "~/.codex/rules/": "",
		"--name": "", "../my-service-lane2": "", "git status --short": "", "kit-help": "", "<ID>.md": "",
	} {
		got, ok := guidePathOf(span)
		if got != want || ok != (want != "") {
			t.Errorf("guidePathOf(%q) = %q, %v; want %q", span, got, ok, want)
		}
	}
	exists := func(p string) bool { return p == "planning/A.md" }
	if f := guidePathFindings("g", parseGuide(en).spans, exists); len(f) != 0 {
		t.Errorf("an existing path reported: %v", f)
	}
	if f := guidePathFindings("g", parseGuide(en+"`planning/NOPE.md`\n`env/.env`\n").spans, exists); len(f) != 1 ||
		!strings.Contains(f[0], "planning/NOPE.md") {
		t.Errorf("a missing path: %v", f)
	}
}
