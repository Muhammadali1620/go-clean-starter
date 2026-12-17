#!/bin/sh
# The production database backup (the backups module; docs/server_deploy.md "Backups"). POSIX sh: it runs under
# busybox (the postgres:18.7-alpine and rclone/rclone images) and dash (the host tests). Only ./ops and
# docker/docker-compose.yml start it; never run it by hand on the server.
#
# Modes (the first argument):
#   in the backup service (postgres image, the same as the database: rule 7):
#     loop                   the daily dump at BACKUP_TIME in BACKUP_TZ, with retries
#     now                    one dump + check now (one try)
#     restore <src> new|main restore local/<name> or restore/<name> into a NEW database, or into an EMPTY main one
#   in the backup-copy service (rclone image):
#     copy-loop              copies each new good dump to the remote offsite: (crypt), with retries
#     copy-now               one copy now (one try)
#     list | names | check   the remote list (names only for "names"; check = config + list)
#     fetch <name>           decrypts one remote dump into restore/<name>
#   pure helpers (no files touched; the host tests call them):
#     plan-local <keep>              names on stdin -> the names local retention removes
#     plan-remote <daily> <monthly>  names on stdin -> the names remote retention removes
#     due <now HHMM> <time HH:MM> <last day> <today>   exit 0 when the daily run is due
#     redact                         stdin -> stdout with every value of our variables hidden
#
# Rules:
#   - no env value is ever put on a command line, printed or written to a status file: values reach pg_dump,
#     psql and rclone only through their environment (PG*, RCLONE_CONFIG_OFFSITE_*); their error output goes
#     through redact; a status line holds the time, the step, the result, a class and the file name;
#   - a dump is a backup only after its check (size, pg_restore --list, a full pg_restore read); a failed or
#     half-written file is deleted at once and never counted or copied;
#   - retention runs only after a new good dump (locally) or a new good copy (remotely), and removes only names
#     of our own pattern;
#   - the dump holds a flock on /backup (docker/backup on the host); ./ops holds the same lock during
#     server-update, server-migrate, server-migrate-down and server-restore;
#   - the status folder is written by both services (the dump and the copy): every file through a temp file of the
#     writer's own, then renamed; the history under its own bounded lock (see status()).

set -u

LOCK_DIR=/backup
DATA=/backups
LOCAL=$DATA/local
STATE=$DATA/state
STATUS=$DATA/status
RESTORE_DIR=$DATA/restore
REMOTE=offsite:
PAT='db-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]T[0-9][0-9][0-9][0-9][0-9][0-9]Z.dump'

if command -v awk >/dev/null 2>&1; then AWK=awk; else AWK="busybox awk"; fi

say() { printf '%s\n' "$*" >&2; }

# --- Pure helpers -------------------------------------------------------------------------------------------------

# valid_names keeps only names of our own pattern (one per line), each once.
valid_names() {
	while IFS= read -r n; do
		# shellcheck disable=SC2254 # PAT is a pattern on purpose
		case $n in $PAT) printf '%s\n' "$n" ;; esac
	done | sort -u
}

# plan_local KEEP: the names to remove so that the newest KEEP stay.
plan_local() {
	valid_names | sort -r | tail -n +"$(($1 + 1))"
}

# plan_remote DAILY MONTHLY: the names to remove so that the newest DAILY stay, plus the first dump of each of the
# newest MONTHLY months that have one.
plan_remote() {
	valid_names | $AWK -v d="$1" -v m="$2" '
		{ n[NR] = $0; mon = substr($0, 4, 6); if (!(mon in first)) { first[mon] = $0; months[++nm] = mon } }
		END {
			for (i = NR - d + 1; i <= NR; i++) if (i >= 1) keep[n[i]] = 1
			for (j = nm; j >= 1 && j > nm - m; j--) keep[first[months[j]]] = 1
			for (i = 1; i <= NR; i++) if (!(n[i] in keep)) print n[i]
		}'
}

# is_due NOW_HHMM TIME_HH:MM LAST_DAY TODAY
is_due() {
	[ "$3" != "$4" ] || return 1
	t=$(printf '%s' "$2" | tr -d :)
	[ "$1" -ge "$t" ]
}

# redact hides every value (3 characters or more) of the variables this script may hold, by literal search. The
# longest value goes first and leaves a marker byte, so a value that contains a shorter one (a password that starts
# with the database name) is hidden whole; the markers become [hidden] at the end.
redact() {
	$AWK 'BEGIN {
			for (k in ENVIRON) if (k ~ /^(PG|POSTGRES_|RCLONE_|BACKUP_|REDIS_)/ && length(ENVIRON[k]) >= 3) v[++n] = ENVIRON[k]
			for (i = 2; i <= n; i++) { x = v[i]; for (j = i - 1; j >= 1 && length(v[j]) < length(x); j--) v[j + 1] = v[j]; v[j + 1] = x }
			mark = sprintf("%c", 1)
		}
		{
			line = $0
			for (i = 1; i <= n; i++) {
				out = ""; s = line
				while ((p = index(s, v[i])) > 0) { out = out substr(s, 1, p - 1) mark; s = substr(s, p + length(v[i])) }
				line = out s
			}
			gsub(mark, "[hidden]", line)
			print line
		}'
}

# --- Settings (names in errors, never values) ---------------------------------------------------------------------

CLASS=''

int_in() { # NAME VALUE MIN MAX
	# No leading zero: sh arithmetic reads 08 as a bad octal number (and 010 as 8).
	case $2 in '' | *[!0-9]* | 0[0-9]*) say "backup: $1 must be a whole number from $3 to $4 (no leading zero)" && return 1 ;; esac
	[ ${#2} -le 5 ] && [ "$2" -ge "$3" ] && [ "$2" -le "$4" ] && return 0
	say "backup: $1 must be a whole number from $3 to $4"
	return 1
}

check_dump_config() {
	BACKUP_TIME=${BACKUP_TIME-04:00}
	BACKUP_TZ=${BACKUP_TZ-}
	BACKUP_KEEP_LOCAL=${BACKUP_KEEP_LOCAL-7}
	BACKUP_RETRIES=${BACKUP_RETRIES-3}
	BACKUP_RETRY_MINUTES=${BACKUP_RETRY_MINUTES-15}
	ok=0
	case $BACKUP_TIME in
	[01][0-9]:[0-5][0-9] | 2[0-3]:[0-5][0-9]) ;;
	*) say "backup: BACKUP_TIME must look like 04:00 (HH:MM)" && ok=1 ;;
	esac
	case $BACKUP_TZ in
	UTC) ;;
	'') say "backup: BACKUP_TZ is not set (like UTC or Europe/Berlin); the container's own zone is never used" && ok=1 ;;
	*..* | *[!A-Za-z0-9_+/-]* | /*) say "backup: BACKUP_TZ is not a time zone name" && ok=1 ;;
	*) [ -f "/usr/share/zoneinfo/$BACKUP_TZ" ] || { say "backup: BACKUP_TZ is not a time zone this container knows" && ok=1; } ;;
	esac
	int_in BACKUP_KEEP_LOCAL "$BACKUP_KEEP_LOCAL" 1 1000 || ok=1
	int_in BACKUP_RETRIES "$BACKUP_RETRIES" 0 20 || ok=1
	int_in BACKUP_RETRY_MINUTES "$BACKUP_RETRY_MINUTES" 0 1440 || ok=1
	for v in PGHOST PGUSER PGDATABASE PGPASSWORD; do
		eval "x=\${$v-}"
		[ -n "$x" ] || { say "backup: $v is not set" && ok=1; }
	done
	return $ok
}

check_copy_config() {
	BACKUP_RETRIES=${BACKUP_RETRIES-3}
	BACKUP_RETRY_MINUTES=${BACKUP_RETRY_MINUTES-15}
	BACKUP_REMOTE_KEEP_DAILY=${BACKUP_REMOTE_KEEP_DAILY-30}
	BACKUP_REMOTE_KEEP_MONTHLY=${BACKUP_REMOTE_KEEP_MONTHLY-12}
	ok=0
	int_in BACKUP_RETRIES "$BACKUP_RETRIES" 0 20 || ok=1
	int_in BACKUP_RETRY_MINUTES "$BACKUP_RETRY_MINUTES" 0 1440 || ok=1
	int_in BACKUP_REMOTE_KEEP_DAILY "$BACKUP_REMOTE_KEEP_DAILY" 1 1000 || ok=1
	int_in BACKUP_REMOTE_KEEP_MONTHLY "$BACKUP_REMOTE_KEEP_MONTHLY" 0 120 || ok=1
	[ $ok -eq 0 ] || { CLASS=CONFIG && return 1; }
	# The copy is encrypted. The remote is always offsite: and must be rclone's crypt.
	if [ -z "${RCLONE_CONFIG_OFFSITE_TYPE-}" ]; then
		say "backup: no off-server remote: RCLONE_CONFIG_OFFSITE_TYPE is not set in env/backup.env"
		CLASS=NO_REMOTE
		return 1
	fi
	if [ "$RCLONE_CONFIG_OFFSITE_TYPE" != crypt ]; then
		say "backup: RCLONE_CONFIG_OFFSITE_TYPE must be crypt (the copy holds every user's data)"
		CLASS=REMOTE_NOT_CRYPT
		return 1
	fi
	return 0
}

# --- Status (time, step, result, class, file; never a value) -----------------------------------------------------

# Both backup services write the status folder (the dump and the copy), and two writers of one kind can meet
# (a manual "now" beside the loop). Every file is written through a temp file of the writer's own (mktemp in the
# status folder), then renamed. The history's append and trim run under the history lock: $STATE/history.lock on
# fd 7 (8 is copy.lock, 9 the /backup lock), in the state folder (the worker mounts only status/, read-only). The
# wait is bounded and never blocks a backup: busybox's flock has no -w, and busybox's timeout leaves a watcher that
# holds the fd up to a second after flock returns, so flock -n is retried every 0.1 s, HISTORY_LOCK_TRIES times.
HISTORY_LOCK_TRIES=100

# history_add LINE: appends LINE to status/history and keeps its newest 200 lines, under the history lock. Exit 3:
# the lock was not free in about 10 s (nothing written); any other non-zero exit: another error.
history_add() {
	(
		n=0
		until flock -n 7; do
			n=$((n + 1))
			[ "$n" -lt "$HISTORY_LOCK_TRIES" ] || exit 3
			sleep 0.1
		done
		printf '%s\n' "$1" >>"$STATUS/history" || exit 1
		if [ "$(wc -l <"$STATUS/history")" -gt 200 ]; then
			tmp=$(mktemp "$STATUS/.history.XXXXXX") || exit 1
			if ! { tail -n 200 "$STATUS/history" >"$tmp" && chmod 644 "$tmp" && mv "$tmp" "$STATUS/history"; }; then
				rm -f "$tmp"
				exit 1
			fi
		fi
		chmod 644 "$STATUS/history"
	) 7>>"$STATE/history.lock"
}

status() { # KIND TEXT
	line="$(date -u +%Y-%m-%dT%H:%M:%SZ) $1 $2"
	mkdir -p "$STATUS" && chmod 755 "$STATUS"
	if kt=$(mktemp "$STATUS/.$1.XXXXXX"); then
		printf '%s\n' "$line" >"$kt" && chmod 644 "$kt" && mv "$kt" "$STATUS/$1" || {
			rm -f "$kt"
			say "backup: status/$1 could not be replaced: this $1 line is only in the history"
		}
	else
		say "backup: status/$1 could not be replaced (no temp file): this $1 line is only in the history"
	fi
	history_add "$line"
	case $? in
	0) ;;
	3) say "backup: the status history stayed locked for $((HISTORY_LOCK_TRIES / 10)) s: this $1 line is only in status/$1" ;;
	*) say "backup: the status history could not be written: this $1 line is only in status/$1" ;;
	esac
	printf '%s\n' "$line"
}

# run_redacted CMD...: runs it with its stdout and stderr through redact (to stderr); returns its exit code.
run_redacted() {
	rcf=$(mktemp)
	{
		"$@"
		echo $? >"$rcf"
	} 2>&1 | redact >&2
	rc=$(cat "$rcf")
	rm -f "$rcf"
	return "${rc:-1}"
}

# check_redacted CMD...: like run_redacted, but the command's normal output is thrown away (only errors show).
check_redacted() {
	rcf=$(mktemp)
	{
		"$@" >/dev/null
		echo $? >"$rcf"
	} 2>&1 | redact >&2
	rc=$(cat "$rcf")
	rm -f "$rcf"
	return "${rc:-1}"
}

# --- Dump -------------------------------------------------------------------------------------------------------

prepare_dirs() {
	mkdir -p "$LOCAL" "$STATE" "$RESTORE_DIR" && chmod 755 "$DATA" "$LOCAL" && chmod 700 "$STATE" "$RESTORE_DIR"
}

# drop_partials deletes half-written files (a crash during an earlier dump).
drop_partials() {
	for f in "$LOCAL"/.*.partial; do
		[ -e "$f" ] && rm -f "$f"
	done
	return 0
}

# dump_once: one dump + check. Sets STEP, CLASS and FILE.
dump_once() {
	STEP=dump CLASS='' FILE=''
	name="db-$(date -u +%Y%m%dT%H%M%SZ).dump"
	part="$LOCAL/.$name.partial"
	exec 9<"$LOCK_DIR"
	if ! flock -n 9; then
		exec 9<&-
		CLASS=LOCKED
		say "backup: a database update, a restore or another dump runs now (the lock is held); this try is skipped"
		return 1
	fi
	drop_partials # under the lock: never another run's file
	(umask 077 && : >"$part")
	if ! run_redacted pg_dump -Fc --no-password --lock-wait-timeout=60s -f "$part"; then
		rm -f "$part"
		exec 9<&-
		CLASS=PG_DUMP_FAILED
		return 1
	fi
	STEP=check
	if [ ! -s "$part" ]; then
		rm -f "$part"
		exec 9<&-
		CLASS=EMPTY
		return 1
	fi
	# --list reads the table of contents; the full read (to /dev/null) reads and unpacks every data block, so a
	# file cut short after its table of contents fails too.
	if ! check_redacted pg_restore --list "$part" || ! check_redacted pg_restore -f /dev/null "$part"; then
		rm -f "$part"
		exec 9<&-
		CLASS=UNREADABLE
		return 1
	fi
	exec 9<&-
	chmod 600 "$part" && mv "$part" "$LOCAL/$name" || {
		rm -f "$part"
		CLASS=UNREADABLE
		return 1
	}
	FILE=$name
	return 0
}

retention_local() {
	ls -1 "$LOCAL" | plan_local "$BACKUP_KEEP_LOCAL" | while IFS= read -r old; do
		rm -f "$LOCAL/$old" && say "backup: removed the old dump $old (only the newest kept)"
	done
}

# dump_with_retries TRIES
dump_with_retries() {
	tries=$1
	i=1
	while :; do
		if dump_once; then
			status dump "OK step=check class=- try=$i/$tries file=$FILE"
			retention_local
			return 0
		fi
		if [ "$i" -ge "$tries" ]; then
			status dump "FAILED step=$STEP class=$CLASS try=$i/$tries file=-: NO BACKUP TODAY"
			return 1
		fi
		status dump "FAILED step=$STEP class=$CLASS try=$i/$tries file=-: next try after the set wait"
		sleep $((BACKUP_RETRY_MINUTES * 60))
		i=$((i + 1))
	done
}

config_failed_forever() { # KIND
	if [ "$1" = copy ]; then alarm="NO OFF-SERVER COPY TODAY"; else alarm="NO BACKUP TODAY"; fi
	status "$1" "FAILED step=config class=${CLASS:-CONFIG} try=-/- file=-: $alarm (fix env, then recreate the service)"
	while :; do sleep 3600; done
}

mode_loop() {
	prepare_dirs || exit 1
	check_dump_config || { CLASS=CONFIG && config_failed_forever dump; }
	say "backup: the daily dump waits for the set time in the set zone"
	first=1
	while :; do
		today=$(TZ=$BACKUP_TZ date +%Y-%m-%d)
		now=$(TZ=$BACKUP_TZ date +%H%M)
		last=$(cat "$STATE/dump-day" 2>/dev/null || true)
		if is_due "$now" "$BACKUP_TIME" "$last" "$today"; then
			dump_with_retries $((BACKUP_RETRIES + 1)) || true
			printf '%s\n' "$today" >"$STATE/dump-day"
		elif [ "$first" = 1 ]; then
			say "backup: not due now (today's dump is done, or it is before the set time)"
		fi
		first=0
		sleep 60
	done
}

mode_now() {
	prepare_dirs || exit 1
	if ! check_dump_config; then
		CLASS=CONFIG
		status dump "FAILED step=config class=CONFIG try=1/1 file=-: NO BACKUP TODAY"
		exit 1
	fi
	dump_with_retries 1
}

# --- Restore ----------------------------------------------------------------------------------------------------

sql_ident() { printf '"%s"' "$(printf '%s' "$1" | sed 's/"/""/g')"; }

main_has_tables() { # prints the count; non-zero exit on error
	printf '%s\n' "SELECT count(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r', 'p') AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname NOT LIKE 'pg_toast%';" |
		psql -X -At -v ON_ERROR_STOP=1 --no-password
}

mode_restore() {
	[ $# -eq 2 ] || { say "backup: restore <local/name|restore/name> new|main" && exit 2; }
	src=$1 target=$2
	case $src in
	local/* | restore/*) ;;
	*) say "backup: the dump must be local/<name> or restore/<name>" && exit 2 ;;
	esac
	n=${src#*/}
	[ -n "$(printf '%s\n' "$n" | valid_names)" ] || { say "backup: not a dump name" && exit 2; }
	file=$DATA/$src
	[ -s "$file" ] || { say "backup: $src does not exist" && exit 1; }
	check_redacted pg_restore --list "$file" || { say "backup: $src is not a readable dump" && exit 1; }
	case $target in
	new)
		db="${PGDATABASE}_restore_$(date -u +%Y%m%d%H%M%S)"
		[ ${#db} -le 63 ] || { say "backup: the new database name would be longer than 63 bytes" && exit 1; }
		printf 'CREATE DATABASE %s;\n' "$(sql_ident "$db")" | run_redacted psql -X -q -v ON_ERROR_STOP=1 --no-password -d postgres ||
			{ say "backup: cannot create the new database" && exit 1; }
		;;
	main)
		# Only an EMPTY main database (a fresh server after a disaster). ./ops checked it before asking; this
		# checks again right before the restore (fail closed).
		count=$(main_has_tables 2>/dev/null) || { say "backup: cannot tell whether the main database has tables: refused" && exit 1; }
		[ "$count" = 0 ] || { say "backup: the main database has tables: refused (restore into a new database)" && exit 1; }
		db=$PGDATABASE
		;;
	*) say "backup: the target is new or main" && exit 2 ;;
	esac
	say "backup: restoring $src into database $db ..."
	# One transaction, stopped at the first error: a file that breaks off half way keeps NOTHING (its table of
	# contents may still read). The database comes from PGDATABASE: -d holds only a fixed connection setting.
	if ! (
		export PGDATABASE="$db"
		run_redacted pg_restore --exit-on-error --single-transaction --no-password -d "application_name=ops-restore" "$file"
	); then
		[ "$src" = "restore/$n" ] && rm -f "$file"
		say "backup: the restore FAILED; nothing was committed (one transaction). Database $db is left as it was."
		exit 1
	fi
	[ "$src" = "restore/$n" ] && rm -f "$file"
	printf 'Restored into database %s.\n' "$db"
}

# --- Copy (rclone image) ----------------------------------------------------------------------------------------

rclone_q() { run_redacted rclone --log-level ERROR "$@"; }

remote_names() { rclone --log-level ERROR lsf --files-only "$REMOTE" 2>/dev/null | valid_names; }

# copy_once NAME: copy + cryptcheck + remote retention. Sets STEP and CLASS.
copy_once() {
	STEP=copy CLASS=''
	if ! rclone_q copyto "$LOCAL/$1" "$REMOTE$1"; then
		CLASS=COPY_FAILED
		return 1
	fi
	STEP=check
	if ! rclone_q cryptcheck --one-way --include "/$1" "$LOCAL" "$REMOTE"; then
		CLASS=CHECK_FAILED
		# A copy that does not match is not a backup: it never counts or gets restored (the next try copies again).
		rclone_q deletefile "$REMOTE$1" || say "backup: the bad copy could not be removed"
		return 1
	fi
	STEP=retention
	names=$(remote_names) || names=''
	if ! printf '%s\n' "$names" | grep -qx "$1"; then
		say "backup: the remote list does not show the new copy: nothing is removed"
		return 0
	fi
	printf '%s\n' "$names" | plan_remote "$BACKUP_REMOTE_KEEP_DAILY" "$BACKUP_REMOTE_KEEP_MONTHLY" | while IFS= read -r old; do
		rclone_q deletefile "$REMOTE$old" && say "backup: removed the old remote dump $old"
	done
	return 0
}

newest_local() { ls -1 "$LOCAL" 2>/dev/null | valid_names | tail -n 1; }

copy_with_retries() { # NAME TRIES
	i=1
	while :; do
		if copy_once "$1"; then
			status copy "OK step=check class=- try=$i/$2 file=$1"
			printf '%s\n' "$1" >"$STATE/last-copied"
			return 0
		fi
		if [ "$i" -ge "$2" ]; then
			status copy "FAILED step=$STEP class=$CLASS try=$i/$2 file=$1: NO OFF-SERVER COPY TODAY"
			printf '%s\n' "$1" >"$STATE/copy-given-up"
			return 1
		fi
		status copy "FAILED step=$STEP class=$CLASS try=$i/$2 file=$1: next try after the set wait"
		sleep $((BACKUP_RETRY_MINUTES * 60))
		i=$((i + 1))
	done
}

copy_pending() { # prints the newest good dump that was neither copied nor given up
	n=$(newest_local)
	[ -n "$n" ] || return 1
	[ "$n" != "$(cat "$STATE/last-copied" 2>/dev/null)" ] || return 1
	[ "$n" != "$(cat "$STATE/copy-given-up" 2>/dev/null)" ] || return 1
	printf '%s' "$n"
}

mode_copy_loop() {
	mkdir -p "$STATE" || exit 1
	if ! check_copy_config; then config_failed_forever copy; fi
	while :; do
		exec 8>"$STATE/copy.lock"
		if flock -n 8; then
			if n=$(copy_pending); then copy_with_retries "$n" $((BACKUP_RETRIES + 1)) || true; fi
		fi
		exec 8>&-
		sleep 60
	done
}

mode_copy_now() {
	mkdir -p "$STATE" || exit 1
	if ! check_copy_config; then
		status copy "FAILED step=config class=$CLASS try=1/1 file=-: NO OFF-SERVER COPY TODAY"
		exit 1
	fi
	exec 8>"$STATE/copy.lock"
	if ! flock -n 8; then
		say "backup: the daily copy is copying or waiting to try again now; ./ops server-backups shows it. Try later."
		exit 1
	fi
	n=$(newest_local)
	[ -n "$n" ] || { say "backup: no local dump to copy" && exit 1; }
	if [ "$n" = "$(cat "$STATE/last-copied" 2>/dev/null)" ]; then
		say "backup: $n is on the remote already"
		exit 0
	fi
	copy_with_retries "$n" 1
}

mode_remote() { # list | names | check
	if ! check_copy_config; then
		say "backup: class $CLASS"
		exit 1
	fi
	case $1 in
	names)
		rclone --log-level ERROR lsf --files-only "$REMOTE" 2>/dev/null >"$STATE/.names" || { say "backup: the remote cannot be listed" && exit 1; }
		valid_names <"$STATE/.names" | sort -r
		rm -f "$STATE/.names"
		;;
	*)
		rclone_q lsl "$REMOTE" || { say "backup: the remote cannot be listed (class REMOTE_CHECK_FAILED)" && exit 1; }
		[ "$1" = list ] || say "backup: the remote works (crypt over the configured target)."
		;;
	esac
}

mode_fetch() {
	[ $# -eq 1 ] && [ -n "$(printf '%s\n' "$1" | valid_names)" ] || { say "backup: fetch <dump name>" && exit 2; }
	check_copy_config || { say "backup: class $CLASS" && exit 1; }
	mkdir -p "$RESTORE_DIR" && chmod 700 "$RESTORE_DIR"
	rm -f "$RESTORE_DIR/$1.partial"
	if ! rclone_q copyto "$REMOTE$1" "$RESTORE_DIR/$1.partial"; then
		rm -f "$RESTORE_DIR/$1.partial"
		say "backup: the download failed"
		exit 1
	fi
	chmod 600 "$RESTORE_DIR/$1.partial" && mv "$RESTORE_DIR/$1.partial" "$RESTORE_DIR/$1"
	say "backup: fetched $1"
}

# --- Dispatch ---------------------------------------------------------------------------------------------------

mode=${1-}
[ $# -gt 0 ] && shift
case $mode in
loop) mode_loop ;;
now) mode_now ;;
restore) mode_restore "$@" ;;
copy-loop) mode_copy_loop ;;
copy-now) mode_copy_now ;;
list | names | check) mode_remote "$mode" ;;
fetch) mode_fetch "$@" ;;
plan-local) plan_local "$1" ;;
plan-remote) plan_remote "$1" "$2" ;;
due) is_due "$@" ;;
redact) redact ;;
*)
	say "backup: unknown mode (see the top of docker/backup/backup.sh)"
	exit 2
	;;
esac
