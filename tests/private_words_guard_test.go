package tests

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Private words and a neutral kit. The template is public; its AI kit (ai-kit/, git-ignored, or
// AGENTS.md + CLAUDE.md + planning/ + .claude/ + .agent/ + .agents/ + .codex/ in a project made by
// scripts/new-project.sh)
// is reusable. So:
//   - no public tracked text file (git ls-files -co --exclude-standard) contains a word of the
//     private list (ai-kit/private-words.txt or planning/private-words.txt: one word or phrase per
//     line, matched case-insensitively), when such a list exists;
//   - the kit's reusable files never name a person: no person markers ("the friend", "my friend")
//     and no personal pronouns (he, she, him, her, his, hers, himself, herself): "the user" instead;
//     nor a private word.
// The kit's task history (planning/tasks/ except TEMPLATE.md) is project history, outside the rule.

var (
	personPronoun = regexp.MustCompile(`(?i)\b(he|she|him|her|his|hers|himself|herself)\b`)
	personMarkers = []string{"the friend", "my friend", "our friend"}
)

// privateWordsGuardFile is this file: it spells the public markers, so it is never scanned.
const privateWordsGuardFile = "tests/private_words_guard_test.go"

// textFindings returns "line: why" findings of one text against the private words and, for kit
// files, the neutrality rules.
func textFindings(text string, private []string, kit bool) []string {
	var out []string
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lower := strings.ToLower(line)
		for _, w := range private {
			if strings.Contains(lower, w) {
				out = append(out, lineRef(i)+"private word "+quote(w))
			}
		}
		if !kit {
			continue
		}
		for _, m := range personMarkers {
			if strings.Contains(lower, m) {
				out = append(out, lineRef(i)+"person marker "+quote(m))
			}
		}
		for _, m := range personPronoun.FindAllString(line, -1) {
			out = append(out, lineRef(i)+"personal pronoun "+quote(strings.ToLower(m)))
		}
	}
	return out
}

func lineRef(i int) string { return "line " + itoa(i+1) + ": " }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func quote(s string) string { return `"` + s + `"` }

// readPrivateWords reads a private list: one word or phrase per line, # comments, lower-cased.
func readPrivateWords(path string) ([]string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var words []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		w := strings.ToLower(strings.TrimSpace(sc.Text()))
		if w != "" && !strings.HasPrefix(w, "#") {
			words = append(words, w)
		}
	}
	return words, true
}

// kitFiles returns the kit's reusable files under root: ai-kit/ in the template, or AGENTS.md,
// CLAUDE.md, GEMINI.md, planning/*.md, planning/tasks/TEMPLATE.md, .claude/**, .agent/**, .agents/** and
// .codex/** in a project.
func kitFiles(root string) []string {
	var base string
	switch {
	case isDir(filepath.Join(root, "ai-kit")):
		base = filepath.Join(root, "ai-kit")
	case isDir(filepath.Join(root, "planning")):
		base = root
	default:
		return nil
	}
	var files []string
	add := func(p string) {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			files = append(files, p)
		}
	}
	for _, name := range kitRootFiles {
		add(filepath.Join(base, name))
	}
	mds, _ := filepath.Glob(filepath.Join(base, "planning", "*.md"))
	for _, p := range mds {
		add(p)
	}
	add(filepath.Join(base, "planning", "tasks", "TEMPLATE.md"))
	for _, dir := range kitRootDirs {
		_ = filepath.WalkDir(filepath.Join(base, dir), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && d.Name() != "settings.local.json" {
				add(p)
			}
			return nil
		})
	}
	sort.Strings(files)
	return files
}

// kitRootFiles and kitRootDirs are the kit's agent files at a project's root (in ai-kit/ in the
// template): the rules every agent reads and the agents' own folders.
var (
	kitRootFiles = []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md", "DANGEROUS_COMMANDS.md"}
	kitRootDirs  = []string{".claude", ".agent", ".agents", ".codex"}
)

// isKitPath reports whether a project's path (slash-separated, relative to the root) is a kit file.
func isKitPath(rel string) bool {
	for _, name := range kitRootFiles {
		if rel == name {
			return true
		}
	}
	for _, dir := range append([]string{"planning"}, kitRootDirs...) {
		if strings.HasPrefix(rel, dir+"/") {
			return true
		}
	}
	return false
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func TestPrivateWordsGuard_PublicFilesAndNeutralKit(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	var private []string
	for _, p := range []string{filepath.Join(root, "ai-kit", "private-words.txt"), filepath.Join(root, "planning", "private-words.txt")} {
		if words, ok := readPrivateWords(p); ok {
			private = append(private, words...)
		}
	}
	if len(private) == 0 {
		t.Log("no private word list (ai-kit/private-words.txt or planning/private-words.txt): only the kit neutrality rules run")
	}

	out, err := exec.Command("git", "-C", root, "ls-files", "-co", "--exclude-standard", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	var findings []string
	publicFiles := 0
	for _, rel := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if rel == "" || rel == privateWordsGuardFile {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue // deleted in the working tree
		}
		if bytes.IndexByte(raw[:min(len(raw), 8000)], 0) >= 0 {
			continue // binary
		}
		publicFiles++
		if isKitPath(rel) {
			continue // a project's committed kit is checked below with the kit rules
		}
		for _, f := range textFindings(string(raw), private, false) {
			findings = append(findings, rel+" "+f)
		}
	}
	if publicFiles < 50 {
		t.Fatalf("only %d tracked text files read: the scan is blind", publicFiles)
	}
	kit := kitFiles(root)
	for _, p := range kit {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, p)
		for _, f := range textFindings(string(raw), private, true) {
			findings = append(findings, filepath.ToSlash(rel)+" "+f)
		}
	}
	t.Logf("%d public files, %d kit files, %d private words", publicFiles, len(kit), len(private))
	if len(findings) > 0 {
		t.Fatalf("private words in public files, or a kit file that names a person (write \"the user\", no pronouns):\n%s",
			strings.Join(findings, "\n"))
	}
}

func TestPrivateWordsGuard_FindsPlantedWords(t *testing.T) {
	t.Parallel()
	private := []string{"secretproject"}
	got := textFindings("ok line\nThe SecretProject API\n", private, false)
	if len(got) != 1 || got[0] != `line 2: private word "secretproject"` {
		t.Fatalf("public findings: %v", got)
	}
	got = textFindings("Ask the user.\nThen he said yes, as the friend wanted.\nThe header is fine.\n", nil, true)
	want := []string{`line 2: person marker "the friend"`, `line 2: personal pronoun "he"`}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("kit findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := textFindings("He said so.", nil, false); len(got) != 0 {
		t.Fatalf("pronouns are a kit rule only: %v", got)
	}
}

// kitFiles and isKitPath cover every agent's files, in the template (ai-kit/) and in a project.
func TestPrivateWordsGuard_KitFilesCoverAgentFiles(t *testing.T) {
	t.Parallel()
	files := []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md", "DANGEROUS_COMMANDS.md", "planning/ROLE.md",
		"planning/tasks/TEMPLATE.md", ".claude/commands/x.md", ".claude/settings.json", ".agent/workflows/x.md", ".agent/rules/r.md",
		".agents/skills/x/SKILL.md", ".agents/skills/x/agents/openai.yaml", ".codex/rules/dangerous.rules"}
	for _, layout := range []string{"template", "project"} {
		root := t.TempDir()
		base := root
		if layout == "template" {
			base = filepath.Join(root, "ai-kit")
		}
		for _, rel := range append(files, "planning/tasks/T1.md", ".claude/settings.local.json") {
			p := filepath.Join(base, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		var got []string
		for _, p := range kitFiles(root) {
			rel, _ := filepath.Rel(base, p)
			got = append(got, filepath.ToSlash(rel))
		}
		want := append([]string(nil), files...)
		sort.Strings(want)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: kitFiles:\n%s\nwant:\n%s", layout, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	for _, rel := range files {
		if !isKitPath(rel) {
			t.Errorf("isKitPath(%q) = false", rel)
		}
	}
	for _, rel := range []string{"README.md", "docs/AGENTS.md", "internal/planning/x.go", "agent/x.md"} {
		if isKitPath(rel) {
			t.Errorf("isKitPath(%q) = true", rel)
		}
	}
}
