package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ModesAll is the -mode keyword for every serving mode that can run here (a keyword, not a Mode).
const ModesAll = "all"

// aliases are modes that stand for a fixed list of serving modes (hybrid = http,bot). An alias is
// registered by the module that owns the modes it names, so removing the module removes the alias.
var aliases = map[Mode][]Mode{}

func registerAlias(m Mode, to ...Mode) {
	if _, dup := aliases[m]; dup {
		panic(fmt.Sprintf("run mode alias %s registered twice", m))
	}
	aliases[m] = to
}

// Selection is a parsed -mode value: the modes to start, hybrid expanded, in start order.
type Selection struct {
	// Value is the -mode value as given.
	Value string
	// Modes are the modes to start (task-worker first, http last); a one-shot mode stands alone.
	Modes []Mode
	// List is true for a comma list or all: several modes in one process, local development only.
	// An alias (hybrid) is not a list.
	List bool
	// All is true for -mode all: a mode whose own check refuses is skipped instead of refused.
	All bool
}

// SkippedMode is a mode that -mode all left out, and why (its check's refusal).
type SkippedMode struct {
	Mode   Mode
	Reason string
}

// ModeStop is one serving mode's place in the shutdown: lower ranks stop first, each within its bound.
type ModeStop struct {
	Mode  Mode
	Rank  int
	Bound time.Duration
}

// ServingModes returns the registered modes that serve until stopped (never a one-shot mode, never an
// alias), in stop order (http first). They are what -mode all may start.
func ServingModes() []Mode {
	var modes []Mode
	for m, r := range runners {
		if !r.dbOnly {
			modes = append(modes, m)
		}
	}
	slices.SortFunc(modes, func(a, b Mode) int { return runners[a].stopRank - runners[b].stopRank })
	return modes
}

// StopPlan returns every serving mode's stop rank and bound, in stop order.
func StopPlan() []ModeStop {
	modes := ServingModes()
	plan := make([]ModeStop, 0, len(modes))
	for _, m := range modes {
		plan = append(plan, ModeStop{Mode: m, Rank: runners[m].stopRank, Bound: runners[m].stopBound})
	}
	return plan
}

// startOrder sorts modes into start order: the reverse of the stop order (task-worker first, http last).
func startOrder(modes []Mode) {
	slices.SortFunc(modes, func(a, b Mode) int { return runners[b].stopRank - runners[a].stopRank })
}

func joinModes(modes []Mode) string {
	parts := make([]string, len(modes))
	for i, m := range modes {
		parts[i] = string(m)
	}
	return strings.Join(parts, ",")
}

// ParseModes reads a -mode value: one mode, a comma list of serving modes (in any order), all, or an
// alias (hybrid). It refuses, naming the item, an empty item, a duplicate, an unknown mode, all or an
// alias inside a list, and a one-shot mode inside a list. Nothing is opened.
func ParseModes(value string) (Selection, error) {
	sel := Selection{Value: value}
	if value == ModesAll {
		sel.Modes, sel.List, sel.All = ServingModes(), true, true
		if len(sel.Modes) == 0 {
			return Selection{}, errors.New("-mode all: this build has no serving mode")
		}
		startOrder(sel.Modes)
		return sel, nil
	}
	items := strings.Split(value, ",")
	list := len(items) > 1
	seen := map[Mode]bool{}
	for _, item := range items {
		m := Mode(item)
		switch {
		case item == "":
			return Selection{}, fmt.Errorf("-mode %q has an empty item", value)
		case item == ModesAll:
			return Selection{}, fmt.Errorf("-mode %q: all stands alone, never in a list", value)
		case aliases[m] != nil:
			if list {
				return Selection{}, fmt.Errorf("-mode %q: %s is %s: use %s", value, m, joinModes(aliases[m]), joinModes(aliases[m]))
			}
			for _, to := range aliases[m] {
				if r, ok := runners[to]; !ok || r.dbOnly {
					return Selection{}, fmt.Errorf("-mode %s needs the %s mode, which this build does not have", m, to)
				}
			}
			sel.Modes = append(sel.Modes, aliases[m]...)
			continue
		}
		r, ok := runners[m]
		if !ok {
			return Selection{}, fmt.Errorf("unknown run mode %q (available: %s; a comma list of serving modes; or all)", item, joinModes(Modes()))
		}
		if r.dbOnly && list {
			return Selection{}, fmt.Errorf("-mode %q: %s is a one-shot command: run it alone", value, m)
		}
		if seen[m] {
			return Selection{}, fmt.Errorf("-mode %q names %s twice", value, m)
		}
		seen[m] = true
		sel.Modes = append(sel.Modes, m)
	}
	sel.List = list
	startOrder(sel.Modes)
	return sel, nil
}

// validate re-checks a Selection a caller may have built by hand: registered modes, no duplicate, a
// one-shot mode alone.
func (s Selection) validate() error {
	if len(s.Modes) == 0 {
		return fmt.Errorf("-mode %q selects no mode", s.Value)
	}
	seen := map[Mode]bool{}
	for _, m := range s.Modes {
		r, ok := runners[m]
		switch {
		case !ok:
			return fmt.Errorf("unknown run mode %q (available: %s)", m, joinModes(Modes()))
		case r.dbOnly && len(s.Modes) > 1:
			return fmt.Errorf("%s is a one-shot command: run it alone", m)
		case seen[m]:
			return fmt.Errorf("-mode %q names %s twice", s.Value, m)
		}
		seen[m] = true
	}
	return nil
}
