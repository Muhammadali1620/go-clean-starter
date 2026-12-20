package tests

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"new_project/internal/app"
)

// The run-modes guard: -mode all is every serving mode registered in THIS tree (removing a module removes its
// mode, with no list to edit), never a one-shot command or an alias; ./ops lists the same serving modes; every
// serving mode declares its place in the shutdown. It runs in every tree tests/modularity strips.

func TestRunModesGuard_AllFollowsTheRegistry(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	present := func(file string) bool {
		_, err := os.Stat(filepath.Join(root, "internal", "app", file))
		return err == nil
	}
	serving := app.ServingModes()
	for mode, file := range map[app.Mode]string{
		app.ModeHTTP:       "http_runner.go",
		app.ModeBot:        "bot_runner.go",
		app.ModeTaskWorker: "worker_runner.go",
		app.ModeScheduler:  "scheduler_runner.go",
	} {
		if got, want := slices.Contains(serving, mode), present(file); got != want {
			t.Errorf("serving mode %s registered = %v, but internal/app/%s present = %v", mode, got, file, want)
		}
	}
	if got, want := slices.Contains(app.Modes(), app.ModeHybrid), present("bot_runner.go"); got != want {
		t.Errorf("hybrid available = %v, bot module present = %v", got, want)
	}
	sel, err := app.ParseModes(app.ModesAll)
	if err != nil {
		t.Fatal(err)
	}
	if !sameModes(sel.Modes, serving) {
		t.Errorf("all = %v, the serving modes = %v", sel.Modes, serving)
	}
	for _, m := range sel.Modes {
		if m.OneShot() {
			t.Errorf("all holds the one-shot command %s", m)
		}
		if m == app.ModeHybrid {
			t.Error("all holds the alias hybrid")
		}
	}
	for _, m := range app.Modes() {
		if m.OneShot() && slices.Contains(serving, m) {
			t.Errorf("the one-shot command %s is a serving mode", m)
		}
	}
}

// ops' APP_SERVING_MODES (with its module blocks) is the app's list; its aliases are the app's.
func TestRunModesGuard_OpsListsTheServingModes(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "ops"))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{}
	assign := regexp.MustCompile(`^(APP_SERVING_MODES|APP_ALIASES|CAREFUL_MODES)=(?:"([^"]*)"|'([^']*)')$`)
	for _, line := range strings.Split(string(raw), "\n") {
		m := assign.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		value := m[2] + m[3]
		for name, v := range vars {
			value = strings.ReplaceAll(value, "$"+name, v)
		}
		vars[m[1]] = strings.TrimSpace(value)
	}
	var opsModes []app.Mode
	for _, f := range strings.Fields(vars["APP_SERVING_MODES"]) {
		opsModes = append(opsModes, app.Mode(f))
	}
	if !sameModes(opsModes, app.ServingModes()) {
		t.Errorf("ops APP_SERVING_MODES = %v, the app's serving modes = %v", opsModes, app.ServingModes())
	}
	for _, c := range strings.Fields(vars["CAREFUL_MODES"]) {
		if !slices.Contains(opsModes, app.Mode(c)) {
			t.Errorf("ops CAREFUL_MODES names %s, which is not a serving mode", c)
		}
	}
	aliases := map[string]bool{}
	for _, a := range strings.Fields(vars["APP_ALIASES"]) {
		name, to, ok := strings.Cut(a, "=")
		if !ok {
			t.Fatalf("ops APP_ALIASES entry %q is not name=modes", a)
		}
		aliases[name] = true
		sel, err := app.ParseModes(name)
		if err != nil {
			t.Errorf("ops alias %s: the app refuses it: %v", name, err)
			continue
		}
		var want []app.Mode
		for _, m := range strings.Split(to, ",") {
			want = append(want, app.Mode(m))
		}
		if !sameModes(sel.Modes, want) {
			t.Errorf("ops alias %s = %v, the app's = %v", name, want, sel.Modes)
		}
	}
	for _, m := range app.Modes() {
		sel, err := app.ParseModes(string(m))
		if err != nil {
			t.Fatal(err)
		}
		isAlias := !slices.Equal(sel.Modes, []app.Mode{m})
		if isAlias != aliases[string(m)] {
			t.Errorf("the app's alias %s and ops' APP_ALIASES disagree", m)
		}
	}
}

// Every serving mode has a stop rank of its own and a stop bound; http stops first, task-worker (it drains)
// last.
func TestRunModesGuard_EveryServingModeDeclaresItsStop(t *testing.T) {
	plan := app.StopPlan()
	var modes []app.Mode
	ranks := map[int]app.Mode{}
	for _, s := range plan {
		modes = append(modes, s.Mode)
		if s.Rank <= 0 || s.Bound <= 0 {
			t.Errorf("mode %s: stop rank %d and bound %s must both be set", s.Mode, s.Rank, s.Bound)
		}
		if other, dup := ranks[s.Rank]; dup {
			t.Errorf("modes %s and %s share the stop rank %d", other, s.Mode, s.Rank)
		}
		ranks[s.Rank] = s.Mode
	}
	if !sameModes(modes, app.ServingModes()) {
		t.Errorf("the stop plan covers %v, the serving modes are %v", modes, app.ServingModes())
	}
	for i := 1; i < len(plan); i++ {
		if plan[i-1].Rank >= plan[i].Rank {
			t.Errorf("the stop plan is not in rank order: %v", plan)
		}
	}
	if len(plan) == 0 || plan[0].Mode != app.ModeHTTP {
		t.Errorf("http must stop first (no new request enqueues work): %v", plan)
	}
	if slices.Contains(modes, app.ModeTaskWorker) && plan[len(plan)-1].Mode != app.ModeTaskWorker {
		t.Errorf("task-worker must stop last (it drains): %v", plan)
	}
}

func sameModes(a, b []app.Mode) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}
