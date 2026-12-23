#!/usr/bin/env bash
# Starts a new project from this template, with the private AI kit when it is present:
#
#   scripts/new-project.sh <target folder> <go module> [--name <short>]
#                          [--db-port N] [--test-port N] [--redis-port N] [--app-port N]
#
#   0. refuses a port something listens on right now (each of the four, given or default: the T_*_PORT values
#      below), naming it: a new project must not share the template's (or another project's) ports;
#   1. copies the template's files (tracked, plus new files not ignored; never .git, env/.env*,
#      secrets, firebase-adminsdk.json, .volumes, tmp, ai-kit). The tracked .vscode/tasks.json and
#      .vscode/scripts/ come along (every task runs ./ops); .vscode/settings.json stays personal;
#   2. copies the kit into place when ai-kit/ exists: ai-kit/AGENTS.md -> AGENTS.md (the rules for
#      every agent), ai-kit/CLAUDE.md -> CLAUDE.md (Claude Code's thin file importing AGENTS.md),
#      ai-kit/DANGEROUS_COMMANDS.md -> DANGEROUS_COMMANDS.md (the commands that wait for the user),
#      ai-kit/planning (without the template's own task history; the kit guides KIT_GUIDE.md and
#      KIT_GUIDE.ru.md and the agent setup facts AGENT_SETUP.md as they are) -> planning, ai-kit/.claude ->
#      .claude (Claude Code's commands and ask rules), ai-kit/.agent -> .agent (Antigravity's workflows),
#      ai-kit/.agents -> .agents (Codex's skills) and ai-kit/.codex -> .codex (Codex's rules); never
#      ai-kit/sync.sh or the private word list;
#   3. renames the module (new_project -> <go module>) and the placeholder names (the compose
#      project, the container, database, image and backup names -> <short>, the API title), and the four
#      ports: the dev and test databases, Redis and the app (the app port only where it is local: the
#      server's PORT stays 8080), in the compose file, env/.env.example, the test harness, scripts/test.sh,
#      README.md, CONTRIBUTING.md, AGENTS.md, the facts of planning/ROLE.md, and in the copy of this script and
#      of its test's port list (the new project's gate runs that test);
#   4. removes the kit's block from .gitignore (a project commits its planning);
#   5. writes env/.env (scripts/make-env.sh: localhost, the ports, random local secrets, mode 600; never
#      printed);
#   6. gofmt, go build ./..., git init (no commit).
#
# <short> defaults to the module's last element, lower-cased, non [a-z0-9_] replaced by _.
set -euo pipefail

usage() {
	echo "usage: scripts/new-project.sh <target folder> <go module> [--name <short>] [--db-port N] [--test-port N] [--redis-port N] [--app-port N]" >&2
	exit 2
}

[[ $# -ge 2 ]] || usage
TARGET=$1
MODULE=$2
shift 2
SHORT=""
# The template's ports (the defaults) and the new project's.
T_DB_PORT=5443 T_TEST_PORT=5445 T_REDIS_PORT=6389 T_APP_PORT=8080
DB_PORT=$T_DB_PORT TEST_PORT=$T_TEST_PORT REDIS_PORT=$T_REDIS_PORT APP_PORT=$T_APP_PORT
while [[ $# -gt 0 ]]; do
	[[ $# -ge 2 ]] || usage
	case $1 in
	--name) SHORT=$2 ;;
	--db-port) DB_PORT=$2 ;;
	--test-port) TEST_PORT=$2 ;;
	--redis-port) REDIS_PORT=$2 ;;
	--app-port) APP_PORT=$2 ;;
	*) usage ;;
	esac
	shift 2
done

SRC=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

if ! [[ $MODULE =~ ^[A-Za-z0-9][A-Za-z0-9._~/-]*[A-Za-z0-9]$ ]] || [[ $MODULE == *//* ]]; then
	echo "new-project: invalid Go module path: $MODULE" >&2
	exit 2
fi
if [[ $MODULE == *new_project* ]]; then
	echo "new-project: the module path must not contain the placeholder new_project" >&2
	exit 2
fi
if [[ -z $SHORT ]]; then
	SHORT=$(basename "$MODULE" | tr '[:upper:]' '[:lower:]' | sed 's/[^a-z0-9_]/_/g')
fi
if ! [[ $SHORT =~ ^[a-z][a-z0-9_]*$ ]] || [[ $SHORT == *new_project* ]]; then
	echo "new-project: invalid short name: $SHORT (lower case letters, digits and _; a letter first)" >&2
	exit 2
fi
# Each port: digits, 1024..65535, all four different; then nothing may listen on any of them right now (bash's
# /dev/tcp, no other probing).
port_in_use() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
seen_ports=" "
for pair in "--db-port $DB_PORT" "--test-port $TEST_PORT" "--redis-port $REDIS_PORT" "--app-port $APP_PORT"; do
	flag=${pair%% *} p=${pair#* }
	if ! [[ $p =~ ^[1-9][0-9]{3,4}$ ]] || ((p < 1024 || p > 65535)); then
		echo "new-project: invalid port for $flag: $p (1024..65535)" >&2
		exit 2
	fi
	if [[ $seen_ports == *" $p "* ]]; then
		echo "new-project: port $p is given twice ($flag): the four ports must differ" >&2
		exit 2
	fi
	seen_ports="$seen_ports$p "
done
for pair in "--db-port $DB_PORT" "--test-port $TEST_PORT" "--redis-port $REDIS_PORT" "--app-port $APP_PORT"; do
	flag=${pair%% *} p=${pair#* }
	if port_in_use "$p"; then
		echo "new-project: port $p ($flag) is in use: something listens on it now. Pass another: $flag N" >&2
		exit 2
	fi
done
if [[ -e $TARGET ]] && [[ -n $(ls -A "$TARGET" 2>/dev/null) ]]; then
	echo "new-project: $TARGET exists and is not empty" >&2
	exit 2
fi
mkdir -p "$TARGET"
TARGET=$(cd "$TARGET" && pwd)
case $TARGET in
"$SRC" | "$SRC"/*)
	echo "new-project: the target must be outside the template" >&2
	exit 2
	;;
esac

# --- 1. The template's files. ------------------------------------------------------------------------
denied() {
	case $1 in
	.git/* | ai-kit/* | ai-kit | AGENTS.md | CLAUDE.md | GEMINI.md | DANGEROUS_COMMANDS.md | planning/* | .claude/* | .agent | .agent/*) return 0 ;;
	.agents | .agents/* | .codex | .codex/*) return 0 ;;
	env/.env.example) return 1 ;;
	.env* | */.env* | secrets/* | */secrets/* | firebase-adminsdk.json | */firebase-adminsdk.json) return 0 ;;
	*.pem | *.key | *.p12 | *.pfx | *.crt) return 0 ;;
	.volumes/* | */.volumes/* | tmp/* | */tmp/* | uploads/*) return 0 ;;
	esac
	return 1
}
copied=0
while IFS= read -r -d '' rel; do
	[[ -f $SRC/$rel && ! -L $SRC/$rel ]] || continue
	if denied "$rel"; then
		continue
	fi
	mkdir -p "$TARGET/$(dirname "$rel")"
	cp -p "$SRC/$rel" "$TARGET/$rel"
	copied=$((copied + 1))
done < <(git -C "$SRC" ls-files -co --exclude-standard -z)
echo "new-project: copied $copied files"

# --- 2. The AI kit. ----------------------------------------------------------------------------------
if [[ -d $SRC/ai-kit ]]; then
	cp "$SRC/ai-kit/AGENTS.md" "$TARGET/AGENTS.md"
	cp "$SRC/ai-kit/CLAUDE.md" "$TARGET/CLAUDE.md"
	cp "$SRC/ai-kit/DANGEROUS_COMMANDS.md" "$TARGET/DANGEROUS_COMMANDS.md"
	mkdir -p "$TARGET/planning/tasks" "$TARGET/.claude" "$TARGET/.agent" "$TARGET/.agents" "$TARGET/.codex"
	find "$SRC/ai-kit/planning" -maxdepth 1 -type f -name '*.md' -exec cp {} "$TARGET/planning/" \;
	cp "$SRC/ai-kit/planning/tasks/TEMPLATE.md" "$TARGET/planning/tasks/TEMPLATE.md"
	cp -R "$SRC/ai-kit/.claude/." "$TARGET/.claude/"
	rm -f "$TARGET/.claude/settings.local.json"
	cp -R "$SRC/ai-kit/.agent/." "$TARGET/.agent/"
	for codex in .agents .codex; do # Codex's skills and rules: an older kit checkout may not have them yet
		if [[ -d $SRC/ai-kit/$codex ]]; then
			cp -R "$SRC/ai-kit/$codex/." "$TARGET/$codex/"
		else
			echo "new-project: WARNING: the kit has no $codex/ (an older kit): update the kit and run ai-kit/sync.sh, then copy it" >&2
		fi
	done
	echo "new-project: AI kit copied (AGENTS.md, CLAUDE.md, DANGEROUS_COMMANDS.md, planning/, .claude/, .agent/, .agents/, .codex/)"
else
	echo "new-project: no ai-kit/ folder: the project starts without the AI kit"
fi

# --- 3. Names. ---------------------------------------------------------------------------------------
TITLE=$(echo "$SHORT" | awk -F_ '{for (i = 1; i <= NF; i++) printf "%s%s", toupper(substr($i, 1, 1)), substr($i, 2); print ""}')
while IFS= read -r -d '' f; do
	grep -Iq . "$f" 2>/dev/null || continue # text files only
	sed -i \
		-e "s#\"new_project/#\"$MODULE/#g" \
		-e "s#^module new_project\$#module $MODULE#" \
		-e "s#new_project_#${SHORT}_#g" \
		-e "s#name: new_project#name: $SHORT#g" \
		-e "s#NewProject API#$TITLE API#g" \
		-e "s#new_project#$SHORT#g" \
		"$f"
done < <(find "$TARGET" -type f -not -path "$TARGET/.git/*" -print0)
# The ports, in two steps so a new port equal to another template port is never replaced again: each template
# port (as a whole number, never inside a longer one) becomes a token, then each token the new port. The tokens
# are never spelled here: this script is one of the files, and its copy must keep its own code.
token() { printf '@@%s@@' "$1"; }
SELF_FILES="scripts/new-project.sh tests/tools/template_ports_test.go"
DB_FILES="docker/docker-compose.local.yml env/.env.example tests/internal/testutil/env_testutil.go tests/internal/testutil/lanes_test.go tests/internal/testutil/lanes_internal_test.go README.md CONTRIBUTING.md AGENTS.md CLAUDE.md DANGEROUS_COMMANDS.md $SELF_FILES"
TEST_FILES="docker/docker-compose.local.yml tests/internal/testutil/env_testutil.go tests/internal/testutil/lanes_internal_test.go scripts/test.sh README.md CONTRIBUTING.md AGENTS.md CLAUDE.md $SELF_FILES"
REDIS_FILES="docker/docker-compose.local.yml env/.env.example README.md AGENTS.md CLAUDE.md $SELF_FILES"
# The app port is local only (env/.env gets it from make-env.sh): the server needs 8080, so docker/, ops and
# env/.env.example keep it.
APP_FILES="README.md AGENTS.md CLAUDE.md tests/tools/template_ports_test.go"
port_files() { # FROM TO FILE...: every whole FROM becomes TO in the files that exist
	local from=$1 to=$2 f
	shift 2
	for f in "$@"; do
		if [[ -f $TARGET/$f ]]; then
			# Twice: two FROMs one character apart ("5443,5443") share the separator.
			sed -i -E -e "s/(^|[^0-9])$from([^0-9]|\$)/\1$to\2/g" -e "s/(^|[^0-9])$from([^0-9]|\$)/\1$to\2/g" "$TARGET/$f"
		fi
	done
}
# shellcheck disable=SC2086 # the file lists are plain words
{
	port_files "$T_DB_PORT" "$(token DB_PORT)" $DB_FILES
	port_files "$T_TEST_PORT" "$(token TEST_PORT)" $TEST_FILES
	port_files "$T_REDIS_PORT" "$(token REDIS_PORT)" $REDIS_FILES
	port_files "$T_APP_PORT" "$(token APP_PORT)" $APP_FILES
	# In the copy of this script only its default; every other 8080 there is the server's.
	sed -i "s/^\(T_DB_PORT=.* T_APP_PORT=\)$T_APP_PORT\$/\1$(token APP_PORT)/" "$TARGET/scripts/new-project.sh"
	for f in $DB_FILES $TEST_FILES $REDIS_FILES $APP_FILES; do
		if [[ -f $TARGET/$f ]]; then
			sed -i -e "s/$(token DB_PORT)/$DB_PORT/g" -e "s/$(token TEST_PORT)/$TEST_PORT/g" \
				-e "s/$(token REDIS_PORT)/$REDIS_PORT/g" -e "s/$(token APP_PORT)/$APP_PORT/g" "$TARGET/$f"
		fi
	done
}
# The facts of planning/ROLE.md: the local environment.
if [[ -f $TARGET/planning/ROLE.md ]]; then
	env_fact="- **Environment.** Local containers \`${SHORT}_db_local\` (dev PostgreSQL, 127.0.0.1:$DB_PORT), \`${SHORT}_db_test\`"
	env_fact="$env_fact (test PostgreSQL, 127.0.0.1:$TEST_PORT), \`${SHORT}_redis_local\` (Redis, 127.0.0.1:$REDIS_PORT); the API on"
	env_fact="$env_fact :$APP_PORT under air (\`./ops dev\`); secrets in env/.env (mode 600, never committed)."
	FACT=$env_fact awk '$0 == "- **Environment.** Container names, ports, where secrets live." { print ENVIRON["FACT"]; next } { print }' \
		"$TARGET/planning/ROLE.md" >"$TARGET/planning/ROLE.md.new"
	mv "$TARGET/planning/ROLE.md.new" "$TARGET/planning/ROLE.md"
fi

# --- 4. The kit's ignore block goes: a project commits its planning. --------------------------------------
sed -i '/^# >>> ai-kit/,/^# <<< ai-kit/d' "$TARGET/.gitignore"

# --- 5. env/.env for this computer (never printed). ---------------------------------------------------
bash "$TARGET/scripts/make-env.sh" "$TARGET" --app-port "$APP_PORT"

# --- 6. Format, build, git. --------------------------------------------------------------------------
(
	cd "$TARGET"
	gofmt -w $(find . -name '*.go' -not -path './.git/*')
	go build ./...
	git init -q
)
cat <<EON
new-project: done in $TARGET (module $MODULE, name $SHORT)
Ports: dev database $DB_PORT, test database $TEST_PORT, Redis $REDIS_PORT, app $APP_PORT
Next:
  cd $TARGET
  ./ops db-up                          # the dev and test databases and Redis
  ./ops migrate
  ./ops dev                            # the API with hot reload (./ops dev all: every part in one process)
  ./ops test
EON
