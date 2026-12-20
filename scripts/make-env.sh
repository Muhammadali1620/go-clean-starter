#!/usr/bin/env bash
# Writes env/.env for this computer when it is absent (scripts/new-project.sh runs it; run it by hand in a fresh
# checkout):
#
#   scripts/make-env.sh [<project folder>] [--app-port N]
#
# The file is env/.env.example with:
#   - DB_HOST=localhost and DB_PORT = the dev database port docker/docker-compose.local.yml publishes;
#   - REDIS_HOST=localhost and REDIS_PORT = the Redis port it publishes;
#   - PORT = --app-port (default 8080), and the localhost origin of CORS_ALLOW_ORIGINS that follows it;
#   - random local values (48 hex characters from /dev/urandom) for POSTGRES_PASSWORD, JWT_SECRET and
#     DEV_PASSWORD, and for REDIS_PASSWORD only when the local Redis requires one (its compose command passes
#     --requirepass "$${REDIS_PASSWORD...}"); otherwise REDIS_PASSWORD stays empty.
#
# An existing env/.env is never overwritten (the script says so and exits 0). The new file is mode 600 and is
# never printed: the values go to awk through its environment, never on a command line.
set -euo pipefail

usage() {
	echo "usage: scripts/make-env.sh [<project folder>] [--app-port N]" >&2
	exit 2
}
fail() {
	echo "make-env: $*" >&2
	exit 1
}

DIR=''
APP_PORT=8080
while [[ $# -gt 0 ]]; do
	case $1 in
	--app-port)
		[[ $# -ge 2 ]] || usage
		APP_PORT=$2
		shift 2
		;;
	-*) usage ;;
	*)
		[[ -z $DIR ]] || usage
		DIR=$1
		shift
		;;
	esac
done
[[ -n $DIR ]] || DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
if ! [[ $APP_PORT =~ ^[0-9]{2,5}$ ]] || ((10#$APP_PORT < 1 || 10#$APP_PORT > 65535)); then
	echo "make-env: invalid --app-port: $APP_PORT" >&2
	exit 2
fi

TARGET=$DIR/env/.env
EXAMPLE=$DIR/env/.env.example
COMPOSE=$DIR/docker/docker-compose.local.yml
if [[ -e $TARGET || -L $TARGET ]]; then
	echo "make-env: env/.env exists: left as it is"
	exit 0
fi
[[ -f $EXAMPLE ]] || fail "no env/.env.example in $DIR"
[[ -f $COMPOSE ]] || fail "no docker/docker-compose.local.yml in $DIR"

# The first published PostgreSQL port is the dev database (the test database comes after it).
db_port=$(grep -oE '"127\.0\.0\.1:[0-9]+:5432"' "$COMPOSE" | head -n 1 | cut -d: -f2 || true)
redis_port=$(grep -oE '"127\.0\.0\.1:[0-9]+:6379"' "$COMPOSE" | head -n 1 | cut -d: -f2 || true)
[[ -n $db_port ]] || fail "docker/docker-compose.local.yml publishes no PostgreSQL port on 127.0.0.1"
[[ -n $redis_port ]] || fail "docker/docker-compose.local.yml publishes no Redis port on 127.0.0.1"
redis_requires=''
if grep -qF -- '--requirepass \"$${REDIS_PASSWORD' "$COMPOSE"; then
	redis_requires=x
fi

secret() { od -An -N24 -tx1 /dev/urandom | tr -d ' \n'; }

umask 077
tmp=$(mktemp "$DIR/env/.env.make-env.XXXXXX")
trap 'rm -f "$tmp"' EXIT
pg_password=$(secret)
jwt_secret=$(secret)
dev_password=$(secret)
redis_password=''
[[ -z $redis_requires ]] || redis_password=$(secret)
for s in "$pg_password" "$jwt_secret" "$dev_password" ${redis_requires:+"$redis_password"}; do
	[[ ${#s} -eq 48 ]] || fail "could not read random bytes from /dev/urandom"
done
MK_DB_PORT=$db_port MK_REDIS_PORT=$redis_port MK_APP_PORT=$((10#$APP_PORT)) \
	MK_POSTGRES_PASSWORD=$pg_password MK_JWT_SECRET=$jwt_secret MK_DEV_PASSWORD=$dev_password \
	MK_REDIS_PASSWORD=$redis_password MK_REDIS_SET=$redis_requires \
	awk '
	BEGIN {
		v["DB_HOST"] = "localhost"; v["DB_PORT"] = ENVIRON["MK_DB_PORT"]
		v["REDIS_HOST"] = "localhost"; v["REDIS_PORT"] = ENVIRON["MK_REDIS_PORT"]
		v["PORT"] = ENVIRON["MK_APP_PORT"]
		v["POSTGRES_PASSWORD"] = ENVIRON["MK_POSTGRES_PASSWORD"]
		v["JWT_SECRET"] = ENVIRON["MK_JWT_SECRET"]
		v["DEV_PASSWORD"] = ENVIRON["MK_DEV_PASSWORD"]
		if (ENVIRON["MK_REDIS_SET"] != "") v["REDIS_PASSWORD"] = ENVIRON["MK_REDIS_PASSWORD"]
	}
	{
		eq = index($0, "=")
		key = eq > 0 ? substr($0, 1, eq - 1) : ""
		if (key in v) {
			print key "=" v[key]
			seen[key] = 1
			next
		}
		if (key == "CORS_ALLOW_ORIGINS") {
			gsub(/http:\/\/localhost:8080/, "http://localhost:" v["PORT"])
		}
		print
	}
	END {
		for (k in v) if (!(k in seen)) { print "make-env: env/.env.example has no " k "= line" > "/dev/stderr"; bad = 1 }
		exit bad
	}' "$EXAMPLE" >"$tmp"
# ln never replaces an existing file: a second run racing this one cannot overwrite it.
ln "$tmp" "$TARGET" || fail "env/.env appeared meanwhile: left as it is"
chmod 600 "$TARGET"
secrets="POSTGRES_PASSWORD, JWT_SECRET, DEV_PASSWORD"
[[ -z $redis_requires ]] || secrets="$secrets, REDIS_PASSWORD"
echo "make-env: env/.env written (mode 600): localhost, database port $db_port, Redis port $redis_port, app port $((10#$APP_PORT)); random $secrets"
