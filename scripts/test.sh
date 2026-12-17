#!/usr/bin/env bash
# The safe test gate. Runs the tests so that they can never freeze the machine:
#   - one gate per machine and user, SHARED by every project built from this template (the lock is
#     $XDG_RUNTIME_DIR/go-test-gate.lock): a second gate, from any project or worktree, waits and names
#     the holder. Every command and subshell the gate starts closes the lock's descriptor (9>&-), so no
#     test process (nor a detached child of one, nor tee) can hold the gate after the script ends;
#   - a hard memory ceiling on the whole test process tree (systemd user scope, no swap): an overrun kills
#     the test run, not the desktop;
#   - lower CPU weight and nice level (ionice too, where the I/O scheduler honours it);
#   - the tests' own throwaway PostgreSQL (<project>_db_test), never the dev server;
#   - no Go build cache trim inside a run: Go trims the shared cache at the end of any go build/test once
#     a day, and a trim during a run deletes files the run already looked up. A trim that would come due
#     within 12 hours runs here, before the first compile (Go's own trim; the cache stays warm);
#   - every package's lane wait outside its run time: cmd/go kills a test binary at its -timeout + 1 min
#     from the binary's start, lane wait included, while the binary's own alarm starts after the wait. So
#     cmd/go gets the test timeout + 60 min and the binary keeps its own alarm through
#     -args -test.timeout=T (T = 45m, or the -timeout given after --);
#   - one folder per run outside the repository, removed at the end (APP_TEST_BUILD_CACHE: helper
#     binaries a test builds once per run).
#
# Usage:
#   scripts/test.sh                 the full gate: go test ./... -race -count=1 -timeout 105m
#                                   -args -test.timeout=45m (each binary's own alarm: 45 min)
#   scripts/test.sh quick [BASE]    only the test packages whose dependencies changed against BASE (default
#                                   main) plus the working tree; the full gate stays the definition of done
#   scripts/test.sh -- ARGS         extra go test arguments (e.g. -run X, -v, -json); package patterns among
#                                   them (./tests/api, ./tests/...) replace ./... instead of adding to it;
#                                   -timeout T sets the binaries' alarm (h/m/s units; cmd/go gets T + 60m);
#                                   always size it to the run (-timeout 5m for a few tests), so a hang never
#                                   holds the shared gate for 45 minutes; -args is the script's own and refused
#
# Environment (all optional):
#   APP_TEST_MEMORY_MAX   memory ceiling of the test tree (default 5.5G)
#   APP_TEST_MEMORY_HIGH  throttling threshold below it (default 5000M)
#   APP_TEST_CPU_WEIGHT   cgroup CPU weight of the test tree (default 20; desktop apps have 100)
#   APP_TEST_DRY_RUN=1    print the go test command it would run and stop
#   APP_TEST_RUN_BASE     where the run folders go (default /var/tmp/go-test-runs-UID/<project>; never
#                         inside the repository: tests write .go files into their temporary folders)
#   APP_TEST_GATE_DIR     the folder of the shared gate lock (default $XDG_RUNTIME_DIR; tests only)
#   APP_TEST_LANES, APP_TEST_LANES_SHARE, APP_TEST_LANES_STALL, APP_TEST_LANES_CAP, APP_TEST_DB_HOST,
#   APP_TEST_DB_PORT: see CONTRIBUTING.md "Tests".
set -uo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$ROOT" || exit 1

MODE=full
BASE=main
EXTRA=()
if [[ ${1:-} == quick ]]; then
	MODE=quick
	shift
	if [[ $# -gt 0 && $1 != -- ]]; then
		BASE=$1
		shift
	fi
fi
if [[ ${1:-} == -- ]]; then
	shift
	EXTRA=("$@")
elif [[ $# -gt 0 ]]; then
	echo "usage: scripts/test.sh [quick [BASE]] [-- go test args]" >&2
	exit 2
fi

MEMORY_MAX=${APP_TEST_MEMORY_MAX:-5.5G}
MEMORY_HIGH=${APP_TEST_MEMORY_HIGH:-5000M}
CPU_WEIGHT=${APP_TEST_CPU_WEIGHT:-20}

# The project name (the compose project, renamed by scripts/new-project.sh) and the Go module.
PROJECT=$(sed -n 's/^name:[[:space:]]*//p' docker/docker-compose.local.yml | head -n 1)
if [[ -z $PROJECT ]]; then
	echo "test gate: no compose project name in docker/docker-compose.local.yml" >&2
	exit 2
fi
MODULE=$(sed -n 's/^module[[:space:]]*//p' go.mod | head -n 1)

# --- 0. One gate per machine and user, shared by every project built from this template and every
# worktree: two projects' gates never run at once. From here on every command but the lock holder
# (flock ... 9) closes fd 9 (9>&-), and every command or process substitution closes it first
# ($(exec cmd 9>&-) or $(exec 9>&-; ...)): a subshell that only waits for its command would hold the lock
# as long as that command runs. ---------------------------------------------------------------------------
GATE_DIR=${APP_TEST_GATE_DIR:-${XDG_RUNTIME_DIR:-/tmp/go-test-gate-$(id -u)}}
mkdir -p "$GATE_DIR"
GATE="$GATE_DIR/go-test-gate.lock"
HOLDER="$GATE.holder"
exec 9>"$GATE"
if ! flock -n 9; then
	echo "waiting for the test gate held by $(exec 9>&-; cat "$HOLDER" 2>/dev/null || echo 'an unknown process')"
	while ! flock -w 30 9; do
		echo "still waiting for the test gate held by $(exec 9>&-; cat "$HOLDER" 2>/dev/null || echo 'an unknown process')"
	done
fi
printf 'pid %s (project %s, worktree %s, %s gate, since %s)\n' "$$" "$PROJECT" "$ROOT" "$MODE" "$(exec date '+%F %T' 9>&-)" >"$HOLDER"
trap 'rm -f "$HOLDER" 9>&-' EXIT
TS=$(exec date +%Y%m%d-%H%M%S 9>&-)

# --- 0b. The run's folder: outside the repository. Only one gate runs at a time (the
# lock above), so any run folder still there belongs to a gate that was killed: removed first. ---------
RUN_BASE=$(exec 9>&-; realpath -m -- "${APP_TEST_RUN_BASE:-/var/tmp/go-test-runs-$(id -u)/$PROJECT}")
ROOT_REAL=$(exec realpath -- "$ROOT" 9>&-)
case $RUN_BASE in
"$ROOT_REAL" | "$ROOT_REAL"/*)
	echo "APP_TEST_RUN_BASE must be outside the repository" >&2
	exit 2
	;;
esac
RUN_DIR="$RUN_BASE/run-$TS-$$"
RUN_ENV=("APP_TEST_BUILD_CACHE=$RUN_DIR/bin")
trap 'rm -f "$HOLDER" 9>&-; rm -rf "$RUN_DIR" 9>&-' EXIT

# --- 0c. The Go build cache trim: see the top. trim.txt holds the time of Go's last trim; Go trims at
# the end of a go build/test once it is 24 h old. When it is 12 h old or more (or unreadable, or in the
# future), it is set to 0 under Go's own file lock and a go command that compiles nothing (go build -n)
# runs the trim now; then the next trim is at least 12 h away, well past this run. -------------------------
TRIM_FRESH=$((12 * 3600))
if [[ ${APP_TEST_DRY_RUN:-} != 1 ]]; then
	if ! GC=$(exec go env GOCACHE 9>&-); then
		echo "test gate: go env GOCACHE failed" >&2
		exit 1
	fi
	if [[ -n $GC && $GC != off ]]; then
		TRIM_FILE=$GC/trim.txt
		NOW=$(exec date +%s 9>&-)
		PREV=$(exec tr -d '[:space:]' <"$TRIM_FILE" 2>/dev/null 9>&-)
		# at most 12 digits, read as decimal (a leading zero is no octal)
		if ! [[ $PREV =~ ^[0-9]{1,12}$ ]] || ((NOW - 10#$PREV >= TRIM_FRESH || 10#$PREV - NOW > 3600)); then
			mkdir -p "$GC" 9>&-
			if ! flock -w 30 "$TRIM_FILE" bash -c 'printf 0 >"$1"' trim "$TRIM_FILE" 9>&-; then
				echo "test gate: cannot lock $TRIM_FILE" >&2
				exit 1
			fi
			if ! go build -n errors >/dev/null 2>&1 9>&-; then
				# put the previous time back, or the next go command anywhere would trim at once
				flock -w 30 "$TRIM_FILE" bash -c 'printf %s "$2" >"$1"' trim "$TRIM_FILE" "$PREV" 9>&-
				echo "test gate: go build -n errors failed (the Go build cache trim)" >&2
				exit 1
			fi
			LAST=$(exec tr -d '[:space:]' <"$TRIM_FILE" 2>/dev/null 9>&-)
			if ! [[ $LAST =~ ^[0-9]{1,12}$ ]] || ((10#$LAST < NOW)); then
				echo "test gate: the Go build cache trim did not run before the gate ($TRIM_FILE)" >&2
				exit 1
			fi
			echo "test gate: ran Go's build cache trim before the run (the last one was 12 h ago or more)"
		fi
	fi
fi

# --- 1. The test server. -----------------------------------------------------------------------------------
if [[ -z ${APP_TEST_DB_HOST:-}${APP_TEST_DB_PORT:-} ]]; then
	if ! docker exec "${PROJECT}_db_test" pg_isready -q -U postgres >/dev/null 2>&1 9>&-; then
		echo "the test PostgreSQL (${PROJECT}_db_test, port 5445) is not running; start it with:" >&2
		echo "  docker compose -f docker/docker-compose.local.yml up -d postgres-test" >&2
		exit 1
	fi
fi

# --- 2. What to run. ---------------------------------------------------------------------------------------
PKGS=(./...)
FLAGS=()
GIVEN_PKGS=()
for a in "${EXTRA[@]}"; do
	case $a in
	./* | "$MODULE"/*) GIVEN_PKGS+=("$a") ;;
	*) FLAGS+=("$a") ;;
	esac
done
if [[ ${#GIVEN_PKGS[@]} -gt 0 ]]; then
	if [[ $MODE == quick ]]; then
		echo "quick mode chooses its own packages; do not pass any" >&2
		exit 2
	fi
	PKGS=("${GIVEN_PKGS[@]}")
fi
if [[ $MODE == quick ]]; then
	if ! git rev-parse --verify --quiet "$BASE" >/dev/null 9>&-; then
		echo "quick: unknown base $BASE" >&2
		exit 2
	fi
	mapfile -t CHANGED_FILES < <(
		exec 9>&-
		{
			git diff --name-only "$BASE"...HEAD
			git diff --name-only HEAD
			git ls-files -o --exclude-standard
		} | sort -u
	)
	FULL=0
	declare -A CHANGED_PKGS=()
	for f in "${CHANGED_FILES[@]}"; do
		case $f in
		*.go)
			case $f in
			tests/internal/*) FULL=1 ;;
			*) CHANGED_PKGS["$MODULE/$(exec dirname "$f" 9>&-)"]=1 ;;
			esac
			;;
		*) FULL=1 ;; # go.mod, migrations, docker files, scripts, docs, env examples: guards read them
		esac
	done
	if [[ $FULL == 1 ]]; then
		echo "quick: a non-Go file or the harness changed: running every test package"
		PKGS=(./tests/...)
	else
		PKGS=()
		if [[ ${#CHANGED_PKGS[@]} -gt 0 ]]; then
			for p in $(exec go list ./tests/... 9>&-); do
				while read -r dep; do
					dep=${dep%% *}
					dep=${dep%_test}
					if [[ -n ${CHANGED_PKGS[$dep]:-} ]]; then
						PKGS+=("$p")
						break
					fi
				done < <(exec go list -deps -test "$p" 9>&-)
			done
		fi
		if [[ ${#PKGS[@]} -eq 0 ]]; then
			echo "quick: no test package depends on the changes against $BASE"
			exit 0
		fi
		echo "quick: ${PKGS[*]}"
	fi
fi

# --- 2b. The timeouts (see the top): the binaries' alarm T from -timeout (default 45m); cmd/go gets
# T + LANE_WAIT_BUDGET, so a package's lane wait never eats its run time. cmd/go's aliases -test.timeout count
# too. A zero duration (no alarm) passes as -timeout 0.
LANE_WAIT_BUDGET_S=$((60 * 60))
TEST_TIMEOUT=45m
REST=()
i=0
while ((i < ${#FLAGS[@]})); do
	a=${FLAGS[i]}
	case $a in
	-timeout | --timeout | -test.timeout | --test.timeout)
		TEST_TIMEOUT=${FLAGS[i + 1]:-}
		i=$((i + 2))
		continue
		;;
	-timeout=* | --timeout=* | -test.timeout=* | --test.timeout=*) TEST_TIMEOUT=${a#*=} ;;
	-args | --args)
		echo "scripts/test.sh passes -args itself (the binaries' -test.timeout); give test flags before it" >&2
		exit 2
		;;
	*) REST+=("$a") ;;
	esac
	i=$((i + 1))
done
# seconds of a Go duration made of h/m/s parts (30m, 90s, 1h30m); anything else fails
duration_seconds() {
	local d=$1 total=0
	[[ $d =~ ^([0-9]+[hms])+$ ]] || return 1
	while [[ $d =~ ^([0-9]+)([hms])(.*)$ ]]; do
		case ${BASH_REMATCH[2]} in
		h) total=$((total + 10#${BASH_REMATCH[1]} * 3600)) ;;
		m) total=$((total + 10#${BASH_REMATCH[1]} * 60)) ;;
		s) total=$((total + 10#${BASH_REMATCH[1]})) ;;
		esac
		d=${BASH_REMATCH[3]}
	done
	echo "$total"
}
if [[ $TEST_TIMEOUT == 0 ]] || { T_S=$(exec 9>&-; duration_seconds "$TEST_TIMEOUT") && ((T_S == 0)); }; then
	TIMEOUT_ARGS=(-timeout 0 "${REST[@]}") # any zero duration: no alarm, no kill
elif T_S=$(exec 9>&-; duration_seconds "$TEST_TIMEOUT"); then
	GO_S=$((T_S + LANE_WAIT_BUDGET_S))
	if ((GO_S % 60 == 0)); then GO_TIMEOUT=$((GO_S / 60))m; else GO_TIMEOUT=${GO_S}s; fi
	TIMEOUT_ARGS=(-timeout "$GO_TIMEOUT" "${REST[@]}" -args "-test.timeout=$TEST_TIMEOUT")
else
	echo "scripts/test.sh: -timeout must be a duration in h/m/s units (e.g. 5m, 90s, 1h30m), got '$TEST_TIMEOUT'" >&2
	exit 2
fi

# --- 3. Run under the ceiling. -----------------------------------------------------------------------------
OUT="$ROOT/tmp/test-runs"
mkdir -p "$OUT" 9>&-
LOG="$OUT/$TS.log"
STATS=$(exec mktemp -d 9>&-)
UNIT="go-test-$PROJECT-$TS-$$"
GO_TEST=(go test "${PKGS[@]}" -race -count=1 "${TIMEOUT_ARGS[@]}")

if [[ ${APP_TEST_DRY_RUN:-} == 1 ]]; then
	echo "dry run: ${RUN_ENV[*]} ${GO_TEST[*]}"
	echo "  ceiling MemoryMax=$MEMORY_MAX MemoryHigh=$MEMORY_HIGH MemorySwapMax=0 CPUWeight=$CPU_WEIGHT"
	exit 0
fi
rm -rf "$RUN_BASE"/run-[0-9]*-[0-9]*-[0-9]* 9>&-
mkdir -p "$RUN_DIR/bin" 9>&- || exit 1
export "${RUN_ENV[@]}"

PRIO=(nice -n 10)
if command -v ionice >/dev/null 2>&1; then
	PRIO+=(ionice -c 2 -n 7)
fi

# The inner shell reads the scope's own memory counters before the scope ends.
INNER='"$@"; code=$?
cg=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)
cat "$cg/memory.peak" >"$STATS/peak" 2>/dev/null
grep -E "^(high|max|oom_kill) " "$cg/memory.events" >"$STATS/events" 2>/dev/null
exit $code'

START=$(exec date +%s 9>&-)
if systemd-run --user --scope --quiet -p MemoryMax=64M true >/dev/null 2>&1 9>&-; then
	echo "test gate: ${GO_TEST[*]}"
	echo "  ceiling MemoryMax=$MEMORY_MAX MemoryHigh=$MEMORY_HIGH MemorySwapMax=0 CPUWeight=$CPU_WEIGHT; log $LOG"
	echo "  run folder $RUN_DIR (${RUN_ENV[*]})"
	STATS=$STATS systemd-run --user --scope --quiet --unit="$UNIT" \
		-p MemoryMax="$MEMORY_MAX" -p MemoryHigh="$MEMORY_HIGH" -p MemorySwapMax=0 -p CPUWeight="$CPU_WEIGHT" \
		-E STATS="$STATS" -- "${PRIO[@]}" bash -c "$INNER" inner "${GO_TEST[@]}" 9>&- 2>&1 | tee "$LOG" 9>&-
	CODE=${PIPESTATUS[0]}
else
	echo "WARNING: no memory ceiling (systemd-run --user unavailable): running with lower priority only"
	echo "test gate: ${GO_TEST[*]}; log $LOG"
	"${PRIO[@]}" "${GO_TEST[@]}" 9>&- 2>&1 | tee "$LOG" 9>&-
	CODE=${PIPESTATUS[0]}
fi
END=$(exec date +%s 9>&-)

# --- 4. Summary. -------------------------------------------------------------------------------------------
echo
echo "== test gate summary ($MODE) =="
grep -E '^(ok|FAIL|---)[[:space:]]' "$LOG" 9>&- | grep -v 'no test files' 9>&- | sed 's/^/  /' 9>&-
echo "  wall time: $((END - START)) s, exit $CODE"
if [[ -s $STATS/peak ]]; then
	echo "  memory peak of the test tree: $(($(exec cat "$STATS/peak" 9>&-) / 1024 / 1024)) MiB (ceiling $MEMORY_MAX)"
	echo "  memory events: $(exec tr '\n' ' ' <"$STATS/events" 9>&-)"
fi
OOM=$(
	exec 9>&-
	grep -E '^oom_kill ' "$STATS/events" 2>/dev/null | awk '{print $2}'
)
if [[ ${OOM:-0} -gt 0 ]] || { [[ ! -s $STATS/peak && $CODE -ne 0 ]] &&
	journalctl --user -u "$UNIT.scope" --no-pager -q 2>/dev/null 9>&- | grep -qi oom 9>&-; }; then
	echo "  the test run was killed by its memory ceiling ($MEMORY_MAX): lower -p or APP_TEST_LANES, never the ceiling"
	[[ $CODE -eq 0 ]] && CODE=1
fi
rm -rf "$STATS" 9>&-
exit "$CODE"
