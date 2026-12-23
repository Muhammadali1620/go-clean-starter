# The production server

This page tells you how the server is set up, how to update it, and what you must never do.
All commands are `./ops` commands. Run `./ops` to see the full list.

## What is on the server

The server has **no code**. It has a small git folder with only these files:

| Path | What it is | In git? |
|---|---|---|
| `ops` | The command file. | yes |
| `docker/docker-compose.yml` | The list of server parts (the API, the worker, the scheduler, the bot, PostgreSQL, Redis, the TLS proxy, the backup). | yes |
| `docker/proxy/Caddyfile` | The TLS proxy's settings (HTTPS, the limits, the forwarding headers). | yes |
| `docker/backup/backup.sh` | The backup script (the two backup parts run it). | yes |
| `docker/.env` | The image version that runs now (`OPS_TAG=...`). `./ops server-update` writes it. | no |
| `docker/.volumes/postgresql/` | **The database** (PostgreSQL 18, `postgres:18.7-alpine`: the data is in `postgresql/18/docker`). Never delete it. | no |
| `docker/.volumes/pg_tls/` | The database certificate (made once by `./ops server-db-cert`). | no |
| `docker/.volumes/redis/` | Redis data. | no |
| `docker/.volumes/backups/` | **The database dumps** (`local/`), the last results (`status/`). Never delete it. | no |
| `docker/.volumes/caddy/` | **The HTTPS certificates** and the Let's Encrypt account. Never delete it: without it every start asks for a new certificate, and Let's Encrypt allows only a few a week. | no |
| `env/.env` | The settings and secrets. Never commit it, never show it. | no |
| `env/backup.env` | The place the backups are copied to, and its passwords. Never commit it. | no |
| `secrets/` | Key files (the push key `secrets/firebase-adminsdk.json`, when the project sends push). | no |

The uploads (media module) live in a named Docker volume (`uploads`), owned by the image's non-root user.

The program itself comes as **one image** from the registry (`OPS_IMAGE` in `env/.env`). The same image runs every
part. It also has the migrator and the migration files, so the server needs no Go.

PostgreSQL and Redis are **not open to the internet**: only the parts inside the server can reach them. Only the
**TLS proxy** (the part `proxy`, Caddy) is open to the internet, on ports **80 and 443**:

- `https://<OPS_DOMAIN>/...` goes to the API (the app serves `/uploads` itself, with nosniff).
- Port 80 only answers the certificate check and sends everything else to HTTPS.
- It gets its certificate from Let's Encrypt by itself and renews it by itself (no cron, no certbot).
- It gets only `OPS_DOMAIN` and `OPS_ACME_EMAIL` from `env/.env`, never the secrets, and it cannot reach PostgreSQL
  or Redis.
- It sets `X-Real-IP`, `X-Forwarded-For` and `X-Forwarded-Proto` itself and drops what a client sent in them: the
  app picks its rate-limit bucket from `X-Real-IP`.
- Its limits: request headers within 10 s, a whole request body within 120 s, a body of at most 11 MiB (a little
  above the app's `MAX_BODY_SIZE`, so the app answers its own 413), keep-alive 120 s, an answer from the API within
  150 s (above the app's own 120 s write bound). HSTS for one year.

The API (8080) is not published: only the proxy reaches it. Docker's published ports go around the server's
firewall, so "not published" is the real protection; the firewall itself opens only 22, 80 and 443. The proxy runs
hardened: a read-only root (it writes only its certificates in `docker/.volumes/caddy` and a small `/tmp`), no
Linux capability but binding ports 80 and 443, no privilege gain, at most **512 MB** of memory and **512**
processes (`tests/deploy` measures it under load). If the traffic ever comes near the limit, raise `mem_limit` in
`docker/docker-compose.yml`. The proxy listens on IPv4 only, and Docker must run as root with its normal firewall
rules (the default install, not "rootless" and not `"iptables": false`): otherwise Docker's own relay hands every
visitor to the proxy as one address, and all of them share one rate limit.

A module that needs its own route in the proxy (a WebSocket, a file server) adds its `handle` block to the
Caddyfile and its checks to `tests/deploy`. The ws module's block (`handle /api/v1/ws`) is in the file already and
costs nothing while `WS_ENABLED` is off; its `stream_close_delay` keeps open WebSockets through a `caddy reload`
(`./ops server-update`), while a restart of the api part closes them with 1001 (clients reconnect).

## First-time setup

`./ops server-setup` prints these steps. Do them once, in this order.

1. **A deploy key.** It lets the server read the repository, and nothing more.
   ```
   ssh-keygen -t ed25519 -f ~/.ssh/<project>_deploy -N ''
   cat ~/.ssh/<project>_deploy.pub
   ```
   At the git host: the repository → deploy keys → add. Do **not** allow write access. Then tell ssh to use it for
   the git host (`~/.ssh/config`: `Host <the git host>` / `IdentityFile ~/.ssh/<project>_deploy`).
2. **The server folder.** It is git, but without the code:
   ```
   git clone --filter=blob:none --no-checkout --sparse <the repository URL> <project>
   cd <project>
   git sparse-checkout set --no-cone '/ops' '/docker/' '/.gitignore'
   git checkout main
   ```
3. **The settings.** Make `env/` and `secrets/`, then write `env/.env`. Start from `env/.env.example` on your
   computer and set at least:
   - `APP_ENV=production` (`./ops` refuses `development` and `testing` on the server)
   - `DB_HOST=postgres-db`, `DB_PORT=5432`, `DB_SSLMODE=require`, a strong `POSTGRES_PASSWORD`
   - `REDIS_HOST=redis-db`, a strong `REDIS_PASSWORD`. Leave `REDIS_TLS` off: this Redis is inside the server's
     private network and has no TLS. Set `REDIS_TLS=true` only for a managed Redis outside the server that requires
     TLS; its certificate must be valid for `REDIS_HOST`.
   - `OPS_IMAGE`: the image's registry path, like `ghcr.io/<owner>/<project>_app`
   - `OPS_DOMAIN`: the one domain of the API, like `api.example.com` (no `https://`, no path). Optional:
     `OPS_ACME_EMAIL`, the email of the Let's Encrypt account.
   - every secret the app requires in production (CONTRIBUTING.md "Configuration and release checklist")
   - the backup alerts: `BACKUP_ALERTS=telegram` with `ALERT_TELEGRAM_BOT_TOKEN` and `ALERT_TELEGRAM_CHAT_IDS`
     (see "Backup alerts"), or `log-only`, or `off`. **The app does not start in production without it.**
   - `BACKUP_TIME` and `BACKUP_TZ`: when the daily dump runs (04:00 UTC if you leave them out; set the zone where
     the users are, like `Europe/Berlin`, so it runs at night there)

   **After any change to `env/.env` or `env/backup.env`, run `./ops server-update <the running version>`**: it
   recreates the parts whose settings changed. `./ops server-restart` does NOT read the files again.

   **A value with a `$` must be in single quotes** (`POSTGRES_PASSWORD='pa$word'`). Docker compose reads `$x` in
   any other value as a variable and would silently change the password; `./ops` refuses such a line and names it.
   A single-quoted value cannot hold a `'`: do not use both `$` and `'` in one password.

   Then write `env/backup.env` (start from `env/backup.env.example`): see "Backups" below. The server does not
   start without this file. Until the off-server place is set, the dumps stay only on this server, and
   `./ops server-backups` says so in red.
4. **The push key file** (only if the project sends push): `secrets/firebase-adminsdk.json`, and
   `FIREBASE_CREDENTIALS_FILE=secrets/firebase-adminsdk.json` in `env/.env`. Without it push is off (one log line).
5. **The database certificate:** `./ops server-db-cert`. The app does not talk to the database without encryption
   in production.
6. **The registry login:** `./ops registry-login <user>`. Use a token with **read** access only.
7. **The domain and the firewall, before the first start.**
   - At your DNS provider, make an **A record** from `OPS_DOMAIN` to the server's IP address. Do **not** make an AAAA
     (IPv6) record: the proxy would see every IPv6 visitor as one address, and they would share one rate limit.
     Wait until `dig +short <the domain>` answers with the server's IP.
   - The server's firewall opens only **22** (ssh), **80** and **443**. With `ufw`:
     `ufw allow 22/tcp && ufw allow 80/tcp && ufw allow 443/tcp && ufw enable`.
8. **The first start:** `./ops server-update <version>`. It downloads the image, creates the database tables and
   starts everything. The proxy gets its certificate in the first minute. Watch it: `./ops server-logs proxy`, and
   look for `certificate obtained successfully`. If it says the challenge failed, the A record or the firewall is
   not right yet: fix it, and the proxy tries again by itself.
9. **Check:**
   - `./ops server-status`
   - `curl -I https://<the domain>/health` answers `HTTP/2 200` with `strict-transport-security`.
   - `http://<the domain>/health` (plain HTTP) answers 308 to `https://`.
   - Then the first live check of the off-server copy: `./ops server-backup-remote-check` (it must list the
     remote; see "Backups"), then `./ops server-backup-now` and `./ops server-backups`.

10. **The first super admin** (the access module): `./ops server-create-super-admin`. It runs only while the database
    has no super admin, asks at the terminal for the login and the password (twice, not shown) and creates the user.
    More admins are made by a super admin through the admin API.

### When the domain changes

1. Make the A record of the new domain first, and wait until `dig +short <the new domain>` answers with the server.
2. Change `OPS_DOMAIN` in `env/.env`.
3. `./ops server-update <the running version>`: the proxy starts again with the new domain and gets its certificate.
4. Every client must use the new address: the old domain is no longer served.

## A normal update

On your computer, in the project folder (everything committed, `OPS_IMAGE` set in `env/.env`):

```
./ops image-push 1.3.0
```

It builds the image and uploads it with three tags: `1.3.0`, the git commit, and `latest`.

Then on the server, in the server folder:

```
./ops server-update 1.3.0
```

It does these steps in order:

1. `git pull --ff-only --no-stat` (a new `ops` or compose file, never code; `--no-stat` keeps git from downloading
   the changed code files). Then it checks the pulled `docker/proxy/Caddyfile` (`caddy validate`). A broken file
   stops the update here: nothing is restarted.
2. It downloads the image.
3. It updates the database tables (the migrator).
4. It writes the new version into `docker/.env`.
5. It restarts every part whose image or settings changed.
6. It applies `docker/proxy/Caddyfile` in the running proxy (`caddy reload`): open requests stay open. A file the
   proxy cannot read is refused: the proxy keeps the old one, and `./ops` shows the proxy's error and stops. Fix the
   file in the project, push it, and run the update again.
7. It shows the running parts.

**If the database update fails, nothing is restarted.** The old version keeps running.

## Going back to an older version

```
./ops server-update 1.2.0
```

Careful: the database is not changed back. An older version must work with the newer tables.

## Backups

(The backups module; MODULARITY.md. It is on by default: a server without backups is the dangerous default.)

Every day at `BACKUP_TIME` in `BACKUP_TZ` the `backup` part:

1. dumps the database (`pg_dump`, the same PostgreSQL version as the database). The site keeps running.
2. checks the dump: it reads the whole file back. A dump that cannot be read is deleted at once and never counts.
3. keeps the newest 7 good dumps in `docker/.volumes/backups/local` (`BACKUP_KEEP_LOCAL`) and removes older ones,
   but only after a NEW dump passed its check. Days of failures never delete the last good dumps.

Then the `backup-copy` part copies the new dump **encrypted** to the place set in `env/backup.env` and checks the
copy. The place keeps the newest 30 daily dumps plus the first dump of each of the last 12 months
(`BACKUP_REMOTE_KEEP_DAILY`, `BACKUP_REMOTE_KEEP_MONTHLY`); old copies are removed only after a good new copy.

A failed step is tried again 3 more times, 15 minutes apart (`BACKUP_RETRIES`, `BACKUP_RETRY_MINUTES`). After the
last try, `./ops server-backups` shows **NO BACKUP TODAY** (or **NO OFF-SERVER COPY TODAY**) in red.

| Command | What it does |
|---|---|
| `./ops server-backups` | The dumps on this server, the last result of the dump and of the copy, and the dumps off the server. A result is red when its last try failed, or when it is older than 26 hours (the backup stopped running). |
| `./ops server-backup-now` | A dump now (one try), then its copy. Asks `yes`. |
| `./ops server-backup-remote-check` | Lists the off-server place with the settings of `env/backup.env`: run it after every change there. |
| `./ops server-restore` | See "Restore" below. |

While a dump runs, `./ops server-update`, `server-migrate`, `server-migrate-down` and `server-restore` refuse ("a
database backup is running now"): a database change would wait behind the dump and stop the whole site. Run them
again a few minutes later. In the other direction, a dump never starts while one of them runs (that try is skipped
and done again 15 minutes later).

Both backup parts write the status folder, each file through a temp file of its own and then a rename; the history
is appended under its own lock with a bounded wait (10 s). A history that stays locked never blocks a backup: the
line goes to the kind file only, and the backup's log says so.

### Backup alerts

The `api` part checks the backup status every 30 minutes (and once when it starts). It reads only the status files
(`docker/.volumes/backups/status`, mounted read-only; never the dumps). It alerts when:

- **"No good database backup"**: no dump passed its check in the last 26 hours (`BACKUP_ALERT_STALE_HOURS`);
- **"No good off-server copy"**: no copy passed its check in the last 26 hours. A day without a new dump has no new
  copy either, so a broken dump usually brings both alerts.

`BACKUP_ALERTS` says where the alert goes:

| `BACKUP_ALERTS` | What happens |
|---|---|
| `telegram` | An ERROR log line and a Telegram message to every chat of `ALERT_TELEGRAM_CHAT_IDS`, through the bot of `ALERT_TELEGRAM_BOT_TOKEN`. The app refuses to start in production without both. |
| `log-only` | An ERROR log line only (when the server's logs are watched some other way). |
| `off` | The checker does not run (one start line). |
| unset | Production refuses to start: a server must say what it does with a broken backup. (Development: log-only.) |

**Telegram setup.** Make a bot with @BotFather (its own bot, separate from the project's bot module; the same token
is allowed). The recommended target is **one admin group** with the bot added: its id is negative (like
`-1001234567890`). A private chat works too, but only after the person pressed **Start** in the bot. Up to 10 chat
ids, comma-separated. Telegram being down never stops the app or the check: a send has 5 s for all its chats, is
never retried, and "Telegram send failed" is logged at most once per hour. A message never holds a file name, a path,
a class, a step or a personal value.

The alert names the last good one (UTC), or "never" / "unknown", and the reason:

| Reason in the alert | What it means |
|---|---|
| the newest good one is older than 26 hours | The backup ran and failed, or stopped running. |
| the status shows no good one at all | Every try since the status began failed. |
| its status file is missing / cannot be read / is damaged | The `backup` or `backup-copy` part never wrote its result (a new server before its first backup), or the file was changed by hand. |
| the status history cannot be read | The last try failed and the history (which keeps the last good time) is gone or unreadable. |
| a status time is in the future, check the server clock | The server clock jumped. Fix the time (NTP), then run a backup now. |
| the status folder is not mounted | The `api` cannot see `docker/.volumes/backups/status`: run `./ops server-update <the running version>`. |

**What to do:** run `./ops server-backups` (the last result, its class, and the dumps), then
`./ops server-logs backup` or `./ops server-logs backup-copy`. Fix the cause, then `./ops server-backup-now`.

**A new server alerts at once** ("its status file is missing"): the status appears only with the first backup. Run
`./ops server-backup-now` at the end of the first setup.

While one problem lasts, the alert of a kind repeats every 6 hours (`BACKUP_ALERT_REPEAT_HOURS`). The state is in
memory: a restart of the `api` may send one extra alert (accepted). When a good one arrives, each alerted kind gets
one **"Backups are OK again"** message, and a problem after that alerts at once again.

### The off-server place (`env/backup.env`)

The copy always goes to the rclone remote named `offsite`. It must be rclone's **crypt**: the dumps hold every
user's data, so they leave the server only encrypted. `offsite` encrypts and writes into another remote, named by
`RCLONE_CONFIG_OFFSITE_REMOTE`. The remote is configured only through rclone's `RCLONE_CONFIG_<NAME>_*` variables in
this file, never on a command line. Only the `backup-copy` part reads this file: it never sees `env/.env`, and it
cannot reach the database or Redis.

**Google Drive: production MUST use the project's OWN Google OAuth client.** rclone's built-in client is shared by
every rclone user and Google refuses it (403 `rate_limit_exceeded`, already at the sign-in). Make your own client
once:

1. **A Google Cloud project.** https://console.cloud.google.com → the project menu → **New project** (for example
   `<project>-backups`), signed in with the Google account whose Drive keeps the backups.
2. **Turn on the Drive API.** APIs & Services → **Library** → "Google Drive API" → **Enable**.
3. **The consent screen.** Google Auth Platform (APIs & Services → OAuth consent screen):
   - **Branding:** an app name (`<project> backups`) and your e-mail as the support and developer contact.
   - **Audience:** user type **External**.
   - **Data access:** add only the scope `https://www.googleapis.com/auth/drive.file` (rclone sees only the files it
     makes; nothing else on the Drive).
   - **Audience → Publish app**, so the status is **In production**. This matters: while the app is in **Testing**,
     Google lets its refresh tokens expire after **7 days**, and the backups would stop copying after a week.
     `drive.file` is not a sensitive scope, so publishing needs no Google review.
4. **The client.** Google Auth Platform → **Clients** → **Create client** → application type **Desktop app** → a
   name → **Create**. Copy the **Client ID** and the **Client secret** (only into `env/backup.env` and your password
   manager, never into git or a chat).
5. **The token, on YOUR computer** (the server has no browser). Put the two values into a blob and sign in once:
   ```
   read -r -p 'Client ID: ' ID; read -r -s -p 'Client secret: ' SECRET; echo
   BLOB=$(printf '{"scope":"drive.file","client_id":"%s","client_secret":"%s"}' "$ID" "$SECRET" | base64 | tr -d '=\n')
   docker run --rm -it --network host rclone/rclone:1.76.1 authorize "drive" "$BLOB" --auth-no-open-browser
   unset ID SECRET BLOB
   ```
   Open the link it prints, choose the backup account, allow the access, and copy the `{...}` line it prints at the
   end. (On Linux `--network host` lets your browser reach rclone's answer page on 127.0.0.1:53682. On Windows or a
   Mac without Docker host networking, use rclone's own zip download, with the same words after `rclone`.) The token
   keeps working: rclone renews the access at every run from this line; Google drops it only after 6 months unused,
   or if you remove the access in your Google account.
6. **The crypt passwords** (long random ones, different), each turned into rclone's form:
   ```
   docker run --rm -i rclone/rclone:1.76.1 obscure -
   ```
   (type the password, press Enter, then Ctrl-D).
7. **`env/backup.env` on the server:** `RCLONE_CONFIG_DRIVE_CLIENT_ID`, `RCLONE_CONFIG_DRIVE_CLIENT_SECRET`,
   `RCLONE_CONFIG_DRIVE_TOKEN='<the {...} line>'` (single quotes), `RCLONE_CONFIG_OFFSITE_PASSWORD` and
   `RCLONE_CONFIG_OFFSITE_PASSWORD2` (the obscured forms).
8. **The first live check, at server setup:** `./ops server-update <the running version>` (it recreates the parts
   whose settings changed; `server-restart` would keep the OLD settings), then **`./ops server-backup-remote-check`**.
   It must list the remote without an error. Then `./ops server-backup-now` and `./ops server-backups`: the last copy
   line says `OK`.

The copy, its encryption and its restore are tested against a local rclone target with the same crypt layer
(`tests/deploy`), not against Google itself: the first live check is yours.

**Keep the two crypt passwords ALSO outside the server** (in a password manager). If the server is lost, the copies
can be read only with them. Without them the copies are worthless.

**Moving to another place** (another Drive account, S3, SFTP, a second server) is an edit of `env/backup.env` only:
define the new remote (the file shows SFTP and S3 examples) and point `RCLONE_CONFIG_OFFSITE_REMOTE` at it, then
`./ops server-update <the running version>` and `./ops server-backup-remote-check`. Keep the same crypt passwords to
keep reading the old copies, or note the old ones. Every copy is checked against the dump (`cryptcheck`), so the new
place must give MD5 or SHA-1 checksums: Google Drive, S3 and a local disk do; an SFTP server needs `md5sum` or
`sha1sum` installed. Otherwise every copy is `CHECK_FAILED` (and removed again).

### Restore

`./ops server-restore <from> <dump> <to>` (it asks for what you leave out):

- `<from>`: `local` (this server) or `remote` (the off-server place; it is downloaded and decrypted first);
- `<dump>`: one of the listed dumps;
- `<to>`: `new` (normal): a NEW database `<POSTGRES_DB>_restore_<UTC time>`. **The live database is never touched.**
  `main`: only when the main database has **no tables** (a fresh server after a disaster). `./ops` checks it before
  it asks anything, and refuses otherwise.

It shows a red box and asks you to type the database name. The restore is one transaction: if it fails, nothing is
kept in the target database (a failed `new` database stays empty; remove it by hand in `./ops server-db-shell-write`
with `DROP DATABASE "<name>";` when you are sure).

**Switching the app to a restored database** (a manual step, on purpose):

1. Look at it first: `./ops server-db-shell`, then `\c <restored name>`.
2. Set `POSTGRES_DB=<restored name>` in `env/.env`.
3. `./ops server-update <the running version>` (`./ops server-status` shows it). It recreates every part whose
   settings changed, the database and the backup too. **Not `server-restart`:** a restart keeps the old settings.

The old database stays as it was until you remove it.

### After a disaster (a new server)

1. Set up the server as in "First-time setup" (steps 1–7), with the same `env/backup.env` (the crypt passwords from
   your password manager).
2. `./ops server-update <version>`: it starts everything with an empty database and its tables.
3. `./ops server-restore remote <the newest dump> new`, then switch the app to it (above). (`main` is only for a main
   database without any table; after `server-update` it has tables, so use `new`.)
4. `./ops server-backups` the next day: the dumps start again.

### A restore drill every month (by hand, 10 minutes)

1. `./ops server-backups`: the last dump is from today, the last copy too.
2. `./ops server-restore remote <the newest dump> new`.
3. In `./ops server-db-shell`: `\c <the restored name>`, then compare a few counts with the live database (your
   busiest tables).
4. Remove the restored database by hand (`./ops server-db-shell-write`, `DROP DATABASE "<name>";`).
5. Write the date and the result down.

## A new PostgreSQL major

The database runs `postgres:18.7-alpine`, the same image as the backup part (its `pg_dump` must match the server). A
**minor** update (18.7 → 18.8) is made in the code, never on the server: change the tag in both compose files (and
the test that pins it), and the release that carries it reaches the server with `./ops server-update <version>`. It
restarts the database for a moment; the data stays as it is.

A **major** change (18 → 19) on a server with data is a dump and a restore, never a tag change alone. The 19 image
**refuses to start** while the 18 data (`docker/.volumes/postgresql/18/docker`) is in its folder: it never opens an
empty database beside the old one. **There is no safe `./ops` way to do it yet**: `./ops server-update` always
starts every part, so the site would run on an empty database between the start and the restore, and a dump taken
while the site runs misses the writes after it. Until such a command exists, do not change the major on a server
with data. It must keep this order:

1. Stop the site (no writes from here).
2. Dump with the OLD image, check the dump (and its copy off the server).
3. Stop the database. Move `docker/.volumes/postgresql/18` out of `docker/.volumes/postgresql` (never delete it).
4. Start only the NEW database (empty), restore the dump into its main database, check counts.
5. Start the other parts. Keep the moved 18 folder until the new major has run for some weeks and a restore drill
   passed.

## Disk: old images

`./ops server-prune` removes the old images no container uses (`docker image prune`, dangling only; never volumes,
never containers). Old image tags in the registry are not removed by anything: delete old versions now and then in
the registry, keeping the running one and the one before.

## Look at the server

| Command | What it does |
|---|---|
| `./ops server-status` | Shows the parts, their state and the image version. |
| `./ops server-logs <part>` | Shows the log of one part (api, worker, scheduler, bot, postgres-db, redis-db, proxy, backup, backup-copy). |
| `./ops server-db-shell` | Opens the database. The session starts read only: it stops mistakes, but it is not a lock. Asks `yes` first. |

## Never do these

- **Never point your computer at the server database.** Do not put the server's address in `env/.env.local` (or in
  any env file on your computer). `air`, the migrator and every local tool read that file first, so they would write
  into production. `./ops` refuses a local command when the database is not local.
- **Never run `docker compose down -v`** and never delete `docker/.volumes`. That deletes the database.
- **Never publish the PostgreSQL or Redis port** (no `ports:` for `postgres-db` or `redis-db`).
- **Never publish the API port** (no `ports:` for `api`): everything goes through the TLS proxy, which sets the real
  client address. A direct port would let a client choose its own address and skip every per-IP limit.
- **Never give the proxy `env/.env`** (no `env_file:` for `proxy`): it faces the internet and needs only
  `OPS_DOMAIN`.
- **Never delete `docker/.volumes/caddy`**: it holds the certificates (Let's Encrypt allows only a few new ones a
  week).
- **Never run `docker compose` on the server by hand.** `./ops` passes `env/.env` to compose (PostgreSQL, Redis, the
  proxy and the backup get only their own variables from it); without it compose refuses.
- **Never `export` a setting of `env/.env` in the server's shell** (like `POSTGRES_PASSWORD`). Compose would give the
  database the shell's value while the app reads the file. `./ops` refuses and names it: `unset` it.
- **Never delete `docker/.volumes/backups`**, and never put `env/backup.env` or the crypt passwords into git.
- **Never copy `env/.env` or a key file into the image** or into git.
- Never run the server compose file on your computer. `./ops` refuses `server-` commands in a folder with code.

## Schema changes

The phase is one committed file, `migrations/migrations.sum` (CONTRIBUTING.md "Migrations and the freeze"). While it
does not exist, the schema is **one init migration** (`migrations/*_init_schema.up.sql`), edited in its final form.

**The freeze, on the first-install day, before step 8 of the first-time setup:** on your computer
`go run ./cmd/tools/migsum freeze`, commit the sum, push a new image (`./ops image-push <version>`), and install that
version. From then on every schema change reaches the server as a new numbered migration in a new version, applied by
`./ops server-update` (or `./ops server-migrate` by hand). A production-like migrator refuses a migration file the sum
does not pin, and any edited pinned file. Every `migrator up` also applies the repeatable permissions seed (the
access module): new permission codes arrive with the version.

- `./ops server-migrate-status` lists the migrations and says whether the database is current.
- `./ops server-migrate-down` undoes the last migration group. Before the freeze that is the whole schema: it
  DELETES ALL SERVER DATA (the command reads the phase from the image and says which). It needs a terminal,
  `ALLOW_SCHEMA_DOWN=true` and the typed database name. Take a backup first (`./ops server-backup-now`), and prefer
  a new version with a fixing migration over a rollback.
- An older version (see "Going back to an older version") never changes the tables back.
