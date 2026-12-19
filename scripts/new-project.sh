#!/usr/bin/env bash
# Starts a new project from this template, with the private AI kit when it is present:
#
#   scripts/new-project.sh <target folder> <go module> [--name <short>] [--db-port N] [--test-port N]
#
#   1. copies the template's files (tracked, plus new files not ignored; never .git, env/.env*,
#      secrets, firebase-adminsdk.json, .volumes, tmp, ai-kit);
#   2. copies the kit into place when ai-kit/ exists: ai-kit/AGENTS.md -> AGENTS.md (the rules for
#      every agent), ai-kit/CLAUDE.md -> CLAUDE.md (Claude Code's thin file importing AGENTS.md),
#      ai-kit/DANGEROUS_COMMANDS.md -> DANGEROUS_COMMANDS.md (the commands that wait for the user),
#      ai-kit/planning (without the template's own task history) -> planning,
#      ai-kit/.claude -> .claude (Claude Code's commands and ask rules), ai-kit/.agent -> .agent (Antigravity's
#      workflows); never ai-kit/sync.sh or the private word list;
#   3. renames the module (new_project -> <go module>) and the placeholder names (the compose
#      project, the container and binary names -> <short>, the API title), and the dev and test
#      database ports when given (in AGENTS.md too);
#   4. removes the kit's block from .gitignore (a project commits its planning);
#   5. gofmt, go build ./..., git init (no commit).
#
# <short> defaults to the module's last element, lower-cased, non [a-z0-9_] replaced by _.
set -euo pipefail

usage() {
	echo "usage: scripts/new-project.sh <target folder> <go module> [--name <short>] [--db-port N] [--test-port N]" >&2
	exit 2
}

[[ $# -ge 2 ]] || usage
TARGET=$1
MODULE=$2
shift 2
SHORT=""
DB_PORT=""
TEST_PORT=""
while [[ $# -gt 0 ]]; do
	case $1 in
	--name) SHORT=${2:-}; shift 2 ;;
	--db-port) DB_PORT=${2:-}; shift 2 ;;
	--test-port) TEST_PORT=${2:-}; shift 2 ;;
	*) usage ;;
	esac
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
for p in "$DB_PORT" "$TEST_PORT"; do
	if [[ -n $p ]] && ! [[ $p =~ ^[0-9]{2,5}$ ]]; then
		echo "new-project: invalid port: $p" >&2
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
	mkdir -p "$TARGET/planning/tasks" "$TARGET/.claude" "$TARGET/.agent"
	find "$SRC/ai-kit/planning" -maxdepth 1 -type f -name '*.md' -exec cp {} "$TARGET/planning/" \;
	cp "$SRC/ai-kit/planning/tasks/TEMPLATE.md" "$TARGET/planning/tasks/TEMPLATE.md"
	cp -R "$SRC/ai-kit/.claude/." "$TARGET/.claude/"
	rm -f "$TARGET/.claude/settings.local.json"
	cp -R "$SRC/ai-kit/.agent/." "$TARGET/.agent/"
	echo "new-project: AI kit copied (AGENTS.md, CLAUDE.md, DANGEROUS_COMMANDS.md, planning/, .claude/, .agent/)"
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
if [[ -n $DB_PORT ]]; then
	sed -i "s/5443/$DB_PORT/g" "$TARGET/docker/docker-compose.local.yml" "$TARGET/env/.env.example" \
		"$TARGET/tests/internal/testutil/env_testutil.go"
	for f in AGENTS.md CLAUDE.md; do
		if [[ -f $TARGET/$f ]]; then sed -i "s/5443/$DB_PORT/g" "$TARGET/$f"; fi
	done
fi
if [[ -n $TEST_PORT ]]; then
	sed -i "s/5445/$TEST_PORT/g" "$TARGET/docker/docker-compose.local.yml" "$TARGET/tests/internal/testutil/env_testutil.go" \
		"$TARGET/scripts/test.sh"
	for f in AGENTS.md CLAUDE.md; do
		if [[ -f $TARGET/$f ]]; then sed -i "s/5445/$TEST_PORT/g" "$TARGET/$f"; fi
	done
fi

# --- 4. The kit's ignore block goes: a project commits its planning. --------------------------------------
sed -i '/^# >>> ai-kit/,/^# <<< ai-kit/d' "$TARGET/.gitignore"

# --- 5. Format, build, git. --------------------------------------------------------------------------
(
	cd "$TARGET"
	gofmt -w $(find . -name '*.go' -not -path './.git/*')
	go build ./...
	git init -q
)
cat <<EON
new-project: done in $TARGET (module $MODULE, name $SHORT)
Next:
  cd $TARGET
  cp env/.env.example env/.env        # fill in the secrets
  docker compose -f docker/docker-compose.local.yml up -d
  go run ./cmd/migrator up
  scripts/test.sh
EON
