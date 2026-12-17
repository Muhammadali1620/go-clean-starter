package deploy_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gitEnv(home string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "LANG=C", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=ops test", "GIT_AUTHOR_EMAIL=ops@test.invalid",
		"GIT_COMMITTER_NAME=ops test", "GIT_COMMITTER_EMAIL=ops@test.invalid",
	}
}

func gitIn(t *testing.T, dir, home string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(home)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// copyRepoFiles copies the repository's tracked and new (not ignored) files into dst.
func copyRepoFiles(t *testing.T, dst string) {
	t.Helper()
	root := repoRoot(t)
	cmd := exec.Command("git", "ls-files", "-co", "--exclude-standard", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	require.NoError(t, err)
	for _, rel := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		src := filepath.Join(root, rel)
		info, err := os.Lstat(src)
		if os.IsNotExist(err) { // deleted in the working tree
			continue
		}
		require.NoError(t, err)
		if !info.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(src)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dst, rel)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dst, rel), b, info.Mode().Perm()))
	}
}

// setupGitLines returns the git commands of step 2 of ./ops server-setup, as printed, with the clone folder.
func setupGitLines(t *testing.T, origin, home string) []string {
	t.Helper()
	cmd := exec.Command(filepath.Join(origin, "ops"), "server-setup")
	cmd.Env = gitEnv(home)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "git ") || strings.HasPrefix(l, "cd ") {
			lines = append(lines, l)
		}
	}
	require.Len(t, lines, 4, "clone, cd, sparse-checkout, checkout")
	return lines
}

// TestServerFolder_SparseClone: the server's folder is a partial, sparse clone made by the exact commands ./ops
// server-setup prints: only ops, docker/ and .gitignore are on disk, and no code blob is ever downloaded, not by the
// clone and not by a later git pull.
func TestServerFolder_SparseClone(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	require.NoError(t, os.MkdirAll(home, 0o755))
	origin := filepath.Join(base, "origin")
	copyRepoFiles(t, origin)
	gitIn(t, base, home, "init", "-q", "-b", "main", origin)
	gitIn(t, origin, home, "add", "-A")
	gitIn(t, origin, home, "commit", "-q", "-m", "snapshot")
	gitIn(t, origin, home, "config", "uploadpack.allowFilter", "true")
	gitIn(t, origin, home, "config", "uploadpack.allowAnySHA1InWant", "true")
	gitIn(t, origin, home, "remote", "add", "origin", "file://"+origin)

	lines := setupGitLines(t, origin, home)
	var server string
	for _, l := range lines {
		if strings.HasPrefix(l, "cd ") {
			server = filepath.Join(base, strings.TrimPrefix(l, "cd "))
			continue
		}
		dir := server
		if strings.HasPrefix(l, "git clone ") {
			dir = base
		}
		cmd := exec.Command("bash", "-c", l)
		cmd.Dir = dir
		cmd.Env = gitEnv(home)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s: %s", l, out)
	}

	wantFiles := func() []string {
		var want []string
		for _, f := range strings.Split(gitIn(t, origin, home, "ls-files"), "\n") {
			if f == "ops" || f == ".gitignore" || strings.HasPrefix(f, "docker/") {
				want = append(want, f)
			}
		}
		sort.Strings(want)
		return want
	}
	onDisk := func() []string {
		var got []string
		require.NoError(t, filepath.WalkDir(server, func(p string, d fs.DirEntry, err error) error {
			require.NoError(t, err)
			rel, _ := filepath.Rel(server, p)
			if d.IsDir() {
				if rel == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			got = append(got, filepath.ToSlash(rel))
			return nil
		}))
		sort.Strings(got)
		return got
	}
	require.Contains(t, wantFiles(), "ops")
	require.Contains(t, wantFiles(), "docker/docker-compose.yml")
	require.Contains(t, wantFiles(), "docker/proxy/Caddyfile")
	assert.Equal(t, wantFiles(), onDisk(), "only ops, docker/ and .gitignore are checked out")
	info, err := os.Stat(filepath.Join(server, "ops"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode().Perm()&0o111, "ops is executable in the server folder")

	noCodeBlobs := func() {
		t.Helper()
		goBlobs := map[string]string{}
		for _, l := range strings.Split(gitIn(t, origin, home, "ls-tree", "-r", "HEAD"), "\n") {
			// "<mode> blob <oid>\t<path>"
			f := strings.SplitN(l, "\t", 2)
			meta := strings.Fields(f[0])
			if strings.HasSuffix(f[1], ".go") {
				goBlobs[meta[2]] = f[1]
			}
		}
		require.NotEmpty(t, goBlobs)
		missing := map[string]bool{}
		present := map[string]bool{}
		for _, l := range strings.Split(gitIn(t, server, home, "rev-list", "--objects", "--missing=print", "HEAD"), "\n") {
			if strings.HasPrefix(l, "?") {
				missing[l[1:]] = true
			} else if l != "" {
				present[strings.Fields(l)[0]] = true
			}
		}
		for oid, path := range goBlobs {
			assert.False(t, present[oid], "the code blob %s was downloaded", path)
			assert.True(t, missing[oid], "the code blob %s is known only as missing", path)
		}
	}
	noCodeBlobs()

	// A later update: git pull brings the new compose file, still without code.
	require.NoError(t, os.WriteFile(filepath.Join(origin, "docker", "docker-compose.yml"), []byte("# changed\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(origin, "cmd", "app", "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644))
	gitIn(t, origin, home, "commit", "-q", "-am", "update")
	// The exact line ./ops server-update runs (a plain pull prints a diffstat, which downloads the changed code).
	b, err := os.ReadFile(filepath.Join(origin, "ops"))
	require.NoError(t, err)
	m := regexp.MustCompile(`(?m)^\s*run git (pull [^|]+?) \|\|`).FindStringSubmatch(string(b))
	require.NotNil(t, m, "the git pull line of server-update")
	var pullArgs []string
	for _, w := range strings.Fields(m[1]) {
		if !regexp.MustCompile(`^[0-9]*[<>]`).MatchString(w) { // a shell redirection (9<&-: the lock fd), not a git word
			pullArgs = append(pullArgs, w)
		}
	}
	assert.Equal(t, []string{"pull", "--ff-only", "--no-stat"}, pullArgs)
	assert.Contains(t, m[1], "9<&-", "git never inherits the backup lock")
	gitIn(t, server, home, pullArgs...)
	b, err = os.ReadFile(filepath.Join(server, "docker", "docker-compose.yml"))
	require.NoError(t, err)
	assert.Equal(t, "# changed\n", string(b))
	assert.Equal(t, wantFiles(), onDisk())
	noCodeBlobs()
}
