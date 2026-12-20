package tests

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Module boundaries (MODULARITY.md). Each optional module, and each optional infrastructure
// client, may be imported only by its own folder and by the files listed for it: the generated
// container, the module's own app and route registry files, and the harness seam. Everything
// else reaches a module through interfaces (the rate limiter's AccessTokenValidator, the
// TaskDistributor, the PushSender) or not at all. The core (internal/core) never imports a module
// except through those files. With the boundary held, removing a module means deleting its folder
// and the listed files (tests/modularity builds the tree each way). tests/ outside the harness may
// import anything: a module's tests are removed with it.

type moduleBoundary struct {
	Import  string   // the module's import path below the module root (a prefix)
	Allowed []string // repository-relative path prefixes that may import it (folders end in /)
}

var moduleBoundaries = []moduleBoundary{
	{"internal/modules/auth", []string{"internal/modules/auth/", "internal/modules/access/", "internal/core/container/",
		"internal/core/server/routes_auth.go", "internal/core/server/routes_media.go",
		"tests/internal/testutil/auth_seam_testutil.go",
		// >>> module: ws
		"internal/modules/ws/",
		// <<< module: ws
	}},
	{"internal/modules/access", []string{"internal/modules/access/", "internal/core/container/",
		"internal/core/server/routes_access.go", "internal/core/server/routes_media.go", "internal/app/superadmin_runner.go"}},
	{"internal/modules/media", []string{"internal/modules/media/", "internal/core/container/", "internal/core/server/routes_media.go"}},
	{"internal/bot", []string{"internal/bot/", "internal/core/container/", "internal/core/server/routes_bot.go", "internal/app/bot_runner.go"}},
	{"internal/worker", []string{"internal/worker/", "internal/core/container/", "internal/app/deps_worker.go",
		"internal/app/worker_runner.go", "internal/app/scheduler_runner.go", "internal/core/server/routes_worker.go",
		"tests/internal/testutil/deps_worker_testutil.go"}},
	{"internal/providers/firebase", []string{"internal/providers/firebase/", "internal/core/container/",
		"internal/app/deps_firebase.go", "tests/internal/testutil/deps_firebase_testutil.go"}},
	// >>> module: alert
	// The error handler's one call sits in its own block of error_handler.go.
	{"internal/modules/alert", []string{"internal/modules/alert/", "internal/core/server/error_handler.go",
		"internal/app/alert_runner.go", "internal/app/backups_alert.go"}},
	// <<< module: alert
	// >>> module: ws
	{"internal/modules/ws", []string{"internal/modules/ws/", "internal/core/container/", "internal/core/server/routes_ws.go",
		"internal/app/ws_runner.go"}},
	// <<< module: ws
	// >>> module: backups
	{"internal/modules/backups", []string{"internal/modules/backups/", "internal/app/backups_runner.go",
		"internal/app/backups_alert.go"}},
	// <<< module: backups
}

// externalBoundaries are third-party clients of optional infrastructure, with the files allowed to
// import them.
var externalBoundaries = []moduleBoundary{
	{"github.com/redis/go-redis/v9", []string{"internal/core/database/redis.go", "internal/repositories/cache_redis_repository.go",
		"internal/repositories/pubsub_redis_repository.go", "internal/core/container/", "internal/app/deps_redis.go", "tests/internal/testutil/deps_redis_testutil.go"}},
	{"github.com/hibiken/asynq", []string{"internal/worker/", "internal/app/deps_worker.go", "internal/app/worker_runner.go",
		"internal/app/scheduler_runner.go", "tests/internal/testutil/deps_worker_testutil.go"}},
	{"github.com/go-telegram/bot", []string{"internal/bot/", "internal/app/bot_runner.go"}},
	{"firebase.google.com/go/v4", []string{"internal/providers/firebase/"}},
	// >>> module: ws
	{"github.com/coder/websocket", []string{"internal/modules/ws/"}},
	// <<< module: ws
}

// boundaryViolations returns "file imports path" for every import outside its allowed files.
// imports maps a repository-relative file to its import paths; module is the Go module path.
func boundaryViolations(imports map[string][]string, module string) []string {
	var out []string
	check := func(file, path string, b moduleBoundary, full string) {
		if path != full && !strings.HasPrefix(path, full+"/") {
			return
		}
		for _, a := range b.Allowed {
			if file == a || (strings.HasSuffix(a, "/") && strings.HasPrefix(file, a)) {
				return
			}
		}
		out = append(out, file+" imports "+path)
	}
	for file, paths := range imports {
		harness := strings.HasPrefix(file, "tests/internal/")
		if strings.HasPrefix(file, "tests/") && !harness {
			continue
		}
		for _, path := range paths {
			for _, b := range moduleBoundaries {
				check(file, path, b, module+"/"+b.Import)
			}
			for _, b := range externalBoundaries {
				check(file, path, b, b.Import)
			}
		}
	}
	sort.Strings(out)
	return out
}

func TestModuleBoundaryGuard_ImportsStayInsideTheirModules(t *testing.T) {
	t.Parallel()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	imports := map[string][]string{}
	for _, dir := range []string{"cmd", "internal", "tests"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && skippedDirs[d.Name()] {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			for _, imp := range f.Imports {
				path, _ := strconv.Unquote(imp.Path.Value)
				imports[filepath.ToSlash(rel)] = append(imports[filepath.ToSlash(rel)], path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(imports) < 40 {
		t.Fatalf("only %d files read: the walk is blind", len(imports))
	}
	if v := boundaryViolations(imports, guardModule); len(v) > 0 {
		t.Fatalf("a module is imported outside its boundary (MODULARITY.md; go through the module's interface, or list the file here with a reason):\n%s",
			strings.Join(v, "\n"))
	}
}

// The guard sees a core package and a utility importing modules, a runner importing a client it
// does not own, and accepts the listed files and the module's own folder.
func TestModuleBoundaryGuard_FindsPlantedImports(t *testing.T) {
	t.Parallel()
	const m = "example.com/app"
	imports := map[string][]string{
		"internal/core/utils/x.go":           {m + "/internal/modules/auth"},
		"internal/core/server/router.go":     {m + "/internal/bot"},
		"internal/app/http_runner.go":        {"github.com/hibiken/asynq"},
		"internal/modules/media/x.go":        {m + "/internal/modules/access"},
		"internal/modules/auth/x.go":         {m + "/internal/modules/auth/sub"},
		"internal/core/container/gen.go":     {m + "/internal/modules/auth", m + "/internal/bot"},
		"internal/core/server/routes_bot.go": {m + "/internal/bot"},
		"tests/api/x_test.go":                {m + "/internal/modules/auth"},
		"tests/internal/testutil/app.go":     {m + "/internal/modules/auth"},
	}
	got := boundaryViolations(imports, m)
	want := []string{
		"internal/app/http_runner.go imports github.com/hibiken/asynq",
		"internal/core/server/router.go imports " + m + "/internal/bot",
		"internal/core/utils/x.go imports " + m + "/internal/modules/auth",
		"internal/modules/media/x.go imports " + m + "/internal/modules/access",
		"tests/internal/testutil/app.go imports " + m + "/internal/modules/auth",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("violations:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
