// Package deploy checks the docker files: one exact PostgreSQL image everywhere, the PostgreSQL 18
// data path, UTC in every service.
package deploy_test

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// PostgresImage is THE PostgreSQL image of every compose file: an exact minor, never a floating
// tag. Raise it here and in every compose file together.
const PostgresImage = "postgres:18.7-alpine"

// pg18DataPath is where the 18 image keeps its data (in its 18/docker subfolder); a mount on the
// old /var/lib/postgresql/data is refused by the image.
const (
	pg18DataPath = "/var/lib/postgresql"
	oldDataPath  = "/var/lib/postgresql/data"
)

type composeFile struct {
	Services map[string]struct {
		Image       string   `yaml:"image"`
		Volumes     []string `yaml:"volumes"`
		Tmpfs       []string `yaml:"tmpfs"`
		Environment any      `yaml:"environment"`
	} `yaml:"services"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// postgresProblems returns the problems of one parsed compose file's PostgreSQL services.
func postgresProblems(name string, cf composeFile, want string) (problems []string, postgresServices int) {
	for svc, s := range cf.Services {
		if !strings.HasPrefix(s.Image, "postgres") {
			continue
		}
		postgresServices++
		if s.Image != want {
			problems = append(problems, name+" "+svc+": image "+s.Image+", want "+want)
		}
		for _, m := range append(append([]string{}, s.Volumes...), s.Tmpfs...) {
			target := m
			if parts := strings.Split(m, ":"); len(parts) >= 2 && !strings.HasPrefix(m, "/") {
				target = parts[1]
			} else if strings.HasPrefix(m, "/") {
				target = strings.SplitN(m, ":", 2)[0]
			}
			if target == oldDataPath || strings.HasPrefix(target, oldDataPath+"/") {
				problems = append(problems, name+" "+svc+": mounts "+oldDataPath+" (the 18 image keeps its data under "+pg18DataPath+")")
			}
		}
	}
	sort.Strings(problems)
	return problems, postgresServices
}

func TestPostgresImage_OneExactTagEverywhere(t *testing.T) {
	root := repoRoot(t)
	files, err := filepath.Glob(filepath.Join(root, "docker", "*.yml"))
	if err != nil || len(files) < 2 {
		t.Fatalf("compose files: %v %v", files, err)
	}
	if !regexp.MustCompile(`^postgres:\d+\.\d+-alpine$`).MatchString(PostgresImage) {
		t.Fatalf("PostgresImage %s is not an exact minor", PostgresImage)
	}
	total := 0
	for _, p := range files {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var cf composeFile
		if err := yaml.Unmarshal(raw, &cf); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		problems, n := postgresProblems(filepath.Base(p), cf, PostgresImage)
		total += n
		for _, pr := range problems {
			t.Error(pr)
		}
	}
	if total < 3 {
		t.Fatalf("only %d PostgreSQL services found (dev, test, server): the scan is blind", total)
	}
}

// Every compose service runs in UTC (TZ=UTC in its environment, or the x-app anchor's).
func TestCompose_EveryServiceIsUTC(t *testing.T) {
	root := repoRoot(t)
	files, _ := filepath.Glob(filepath.Join(root, "docker", "*.yml"))
	for _, p := range files {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var cf composeFile
		if err := yaml.Unmarshal(raw, &cf); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		for svc, s := range cf.Services {
			env, ok := s.Environment.(map[string]any)
			if !ok || env["TZ"] != "UTC" {
				t.Errorf("%s %s: environment TZ must be UTC", filepath.Base(p), svc)
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "docker", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^ENV .*\bTZ=UTC\b`).Match(raw) {
		t.Error("the Dockerfile must set TZ=UTC")
	}
	if regexp.MustCompile(`(?m)^COPY\s+\.?/?env\b`).Match(raw) {
		t.Error("the Dockerfile must never copy env/ into the image")
	}
}

// The test server keeps its socket folder in RAM, as its data: in the container's own layer a crash leaves an
// empty lock file there, and every later start fails on it.
func TestPostgresTest_SocketFolderInRAM(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "docker-compose.local.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var cf composeFile
	if err := yaml.Unmarshal(raw, &cf); err != nil {
		t.Fatal(err)
	}
	for _, m := range cf.Services["postgres-test"].Tmpfs {
		if strings.HasPrefix(m, "/run/postgresql:") {
			return
		}
	}
	t.Error("docker-compose.local.yml: postgres-test must mount /run/postgresql as a tmpfs")
}

// The check sees a second tag, a floating tag and the old data path, and accepts the right shape.
func TestPostgresImage_FindsPlantedProblems(t *testing.T) {
	src := `
services:
  a:
    image: postgres:18.7-alpine
    volumes: ["./.volumes/postgresql:/var/lib/postgresql"]
  b:
    image: postgres:18-alpine
  c:
    image: postgres:18.7-alpine
    volumes: ["./.volumes/pg:/var/lib/postgresql/data"]
  d:
    image: postgres:18.7-alpine
    tmpfs: ["/var/lib/postgresql:size=2g,uid=70"]
  r:
    image: redis:7.4-alpine
`
	var cf composeFile
	if err := yaml.Unmarshal([]byte(src), &cf); err != nil {
		t.Fatal(err)
	}
	problems, n := postgresProblems("x.yml", cf, PostgresImage)
	want := []string{
		"x.yml b: image postgres:18-alpine, want " + PostgresImage,
		"x.yml c: mounts " + oldDataPath + " (the 18 image keeps its data under " + pg18DataPath + ")",
	}
	if n != 4 || strings.Join(problems, "\n") != strings.Join(want, "\n") {
		t.Fatalf("n=%d problems:\n%s\nwant:\n%s", n, strings.Join(problems, "\n"), strings.Join(want, "\n"))
	}
}
