# Modularity: run modes and optional modules

The template is one Go binary with several run modes and a few optional modules. Keep what a
project needs and remove the rest: a module is removed by deleting its files (listed below) and
regenerating the container. `tests/modularity` builds the template once per removal below, so
these lists are checked, not just written.

## 1. Run modes

```bash
go run ./cmd/app -mode=http          # the HTTP API (default)
go run ./cmd/app -mode=task-worker   # background tasks (asynq; needs Redis)
go run ./cmd/app -mode=scheduler     # periodic tasks, cron times in UTC (needs Redis)
go run ./cmd/app -mode=bot           # the Telegram bot by long polling (needs BOT_TOKEN)
go run ./cmd/app -mode=hybrid        # exactly http,bot (an alias of the bot module)
go run ./cmd/app -mode=create-super-admin  # the first super admin, at a terminal (the access module)
go run ./cmd/migrator up             # apply the migrations (and the permissions seed)

# On your computer only: several serving modes in ONE process (./ops dev all, ./ops dev pick)
go run ./cmd/app -mode=http,task-worker,scheduler   # a comma list, in any order
go run ./cmd/app -mode=all                          # every serving mode that can run here
```

Every mode validates the configuration, opens the database and refuses to start unless its
session time zone is UTC. A mode exists only while its module's runner file is present
(`internal/app/*_runner.go`, registered in its `init`); an unknown mode is refused with the list of
available ones.

**Several modes in one process** (local development; CONTRIBUTING.md "Run modes and the supervisor"):

- A comma list (`http,task-worker`) or `all` runs several serving modes on ONE configuration, ONE database
  pool, ONE container and ONE supervisor. A duplicate, an empty item, an unknown mode, `all` or `hybrid`
  inside a list, and a one-shot command (`create-super-admin`) in a list are refused before anything opens.
- `all` is every serving mode registered in this tree: removing a module removes its mode from `all` with no
  list to edit (`tests/run_modes_guard_test.go`). A mode whose own check refuses (no `BOT_TOKEN`, the bot in
  webhook mode, no Redis) is skipped under `all`, with one log line and a note in the `ready:` line; a mode
  you NAME (alone, in a list, or through `hybrid`) is refused instead.
- A list or `all` is refused in a production-like `APP_ENV` (unset or a typo included): a server runs one
  mode per container. `hybrid` is not a list (`http,bot` through the same code).
- `./ops dev` and `./ops run` take the same values, plus `pick` (numbers). ops lists the serving modes in
  its own module blocks; the guard keeps that list equal to the app's.

## 2. The modules

| Module | What it is | Folder | Hook files (outside the folder) |
|---|---|---|---|
| auth (ON) | users, registration, login, sessions with rotating refresh tokens, the login limits, `RequireAuth`, `GET /api/v1/me` | `internal/modules/auth` | `internal/core/server/routes_auth.go`, `tests/internal/testutil/auth_seam_testutil.go`; a block in the init migration |
| access (ON, needs auth) | roles, permission codes, `CheckAccess`, `RequireRoles` / `RequirePermission`, the admin routes, permgen and its seed, the first-super-admin command | `internal/modules/access` | `internal/core/server/routes_access.go`, `internal/app/superadmin_runner.go`, `cmd/tools/permgen`, `internal/tools/permgen`, `migrations/repeatable/`; blocks in the init migration, `ops` and `.vscode/tasks.json` |
| ws (OFF unless `WS_ENABLED=true`; needs auth) | the WebSocket route `GET /api/v1/ws` (an access token in the subprotocol list or a one-time ticket), `POST /api/v1/ws/ticket`, the envelope registry, the hub (across processes through Redis when the redis module is present) | `internal/modules/ws` | `internal/core/server/routes_ws.go`, `internal/app/ws_runner.go`; blocks in `docker/proxy/Caddyfile` and the guards |
| media (needs auth) | image upload, `/uploads` with nosniff | `internal/modules/media` | `internal/core/server/routes_media.go` (its `RequireRoles` line in an access block) |
| bot | the Telegram bot, the `hybrid` alias (`http,bot`) | `internal/bot` | `internal/core/server/routes_bot.go`, `internal/app/bot_runner.go`; a block in `ops` (its mode) |
| worker | asynq client, task handlers, scheduler, the dev worker ping (`POST /dev/worker-ping`, dev routes only) | `internal/worker` | `internal/app/deps_worker.go`, `internal/app/worker_runner.go`, `internal/app/scheduler_runner.go`, `internal/core/server/routes_worker.go`, `tests/internal/testutil/deps_worker_testutil.go`; blocks in `docker/docker-compose.yml` and `ops` (its modes) |
| redis | the Redis client, the Redis cache and the Redis PubSub (the memory stores stay in the core) | `internal/core/database/redis.go`, `internal/repositories/cache_redis_repository.go`, `internal/repositories/pubsub_redis_repository.go` | `internal/app/deps_redis.go`, `tests/internal/testutil/deps_redis_testutil.go`; a block in `docker/docker-compose.yml` |
| firebase | push notifications | `internal/providers/firebase` | `internal/app/deps_firebase.go`, `tests/internal/testutil/deps_firebase_testutil.go` |
| backups | the daily checked dump, its encrypted off-server copy, the safe restore (server only), and the status checker of the api process | `internal/modules/backups`, `docker/backup/` | `internal/app/backups_runner.go`, `internal/app/backups_alert.go`; blocks in `docker/docker-compose.yml` and `ops` |
| alert | `alert.Send` (an ERROR log line, plus Telegram when configured) and the error alerts of the error handler | `internal/modules/alert` | `internal/app/alert_runner.go`, `internal/app/backups_alert.go`; a block in `internal/core/server/error_handler.go` |

The core (`internal/core`) never imports a module except through the hook files; a guard
(`tests/module_boundary_guard_test.go`) holds that. The module's own configuration section stays
in `internal/core/config` (an unused section costs nothing).

access needs auth, and media's upload route and the ws module need auth's `RequireAuth`: remove `access`
or `ws` alone, or `auth+access+media+ws` together. Without the redis module the cache (and every limit on it)
is the bounded per-process memory store and the PubSub the in-process one: digen provides both (the ws hub
then reaches only the connections of its own process, and a ticket works only on the process that issued
it).

ws is OFF by default: its files ship, but nothing is mounted or started unless `WS_ENABLED=true` (one env line
turns it on; CONTRIBUTING.md "WebSocket module"). A project that never wants it removes it with its line
below.

backups and alert stand alone: neither pulls in Redis, the worker or the scheduler. The backup
checker sends through the alert module when both are present (the glue file
`internal/app/backups_alert.go`); without the alert module it logs only, and a production-like
environment refuses `BACKUP_ALERTS=telegram` at start. backups is ON by default: a server without
backups is the dangerous default.

### Marked blocks

A module that needs a few lines inside a shared file (the server compose file, `ops`, the error
handler, a guard's list) keeps them between two marker lines, in the file's own comment syntax:

```
# >>> module: <name>
...
# <<< module: <name>
```

(`// >>> module: <name>` in Go, `-- >>> module: <name>` in the init migration.) Removing the module
deletes every block of its name, markers included; a block never holds another one, and every file
stays valid (and gofmt-clean) without it. Without auth and access the init migration holds only
comments: the migrator runs a file with no statement as an empty one, and the core's tests follow the
tree (no floor that needs a module's handler, model or table).

## 3. Removing a module

1. Delete the paths of its line below (a folder ends in `/`), and the module's blocks in each
   `block:` file.
2. Regenerate the container: `go run ./cmd/tools/digen`.
3. Regenerate the API contract: `scripts/swagger.sh`.
4. `go mod tidy`, then the gate: `scripts/test.sh`.

`tests/modularity` does this for every line below in a copy of the tree, then checks that no block of
the module is left in any file, that the copy builds, vets, is gofmt-clean and passes its guards, that
`./ops` still runs, and (when the server compose file changed) that the compose file still validates. The
trees without `access`, without `ws` and without `auth+access+media+ws` also run their whole test suite (their swagger
regenerated first).

The list the removal test reads (one module per line: name, then the paths):

```removals
bot: internal/bot/ internal/core/server/routes_bot.go internal/app/bot_runner.go tests/bot/ block:ops
worker: internal/worker/ internal/app/deps_worker.go internal/app/worker_runner.go internal/app/scheduler_runner.go internal/core/server/routes_worker.go tests/internal/testutil/deps_worker_testutil.go tests/internal/testutil/fakes_worker_test.go tests/worker/ tests/api/dev_worker_ping_test.go tests/app/combined_test.go tests/redistls/asynq_test.go block:docker/docker-compose.yml block:ops
worker+redis: internal/worker/ internal/app/deps_worker.go internal/app/worker_runner.go internal/app/scheduler_runner.go internal/core/server/routes_worker.go tests/internal/testutil/deps_worker_testutil.go tests/internal/testutil/fakes_worker_test.go tests/worker/ tests/api/dev_worker_ping_test.go tests/app/combined_test.go tests/redistls/ internal/core/database/redis.go internal/repositories/cache_redis_repository.go internal/repositories/pubsub_redis_repository.go internal/app/deps_redis.go tests/internal/testutil/deps_redis_testutil.go tests/repositories/pubsub_redis_test.go tests/ws/hub_redis_test.go block:docker/docker-compose.yml block:ops block:tests/repositories/cache_test.go block:tests/auth/login_test.go
firebase: internal/providers/firebase/ internal/app/deps_firebase.go tests/internal/testutil/deps_firebase_testutil.go
media: internal/modules/media/ internal/core/server/routes_media.go tests/api/media_routes_test.go tests/api/media_upload_limit_test.go block:tests/api/swagger_test.go
ws: internal/modules/ws/ internal/core/server/routes_ws.go internal/app/ws_runner.go tests/ws/ tests/deploy/testdata/proxyecho/ws.go block:docker/proxy/Caddyfile block:tests/goroutine_guard_test.go block:tests/module_boundary_guard_test.go block:tests/api/swagger_test.go block:tests/deploy/proxy_test.go block:tests/deploy/proxy_docker_test.go block:tests/number_parse_guard_test.go block:tests/api/number_limits_guard_test.go
access: internal/modules/access/ internal/core/server/routes_access.go internal/app/superadmin_runner.go cmd/tools/permgen/ internal/tools/permgen/ migrations/repeatable/ tests/access/ tests/tools/permgen_test.go tests/ops/access_test.go tests/ops/access_pty_linux_test.go block:migrations/20261216000000_init_schema.up.sql block:migrations/20261216000000_init_schema.down.sql block:ops block:.vscode/tasks.json block:tests/schema/model_schema_test.go block:internal/core/server/routes_media.go
auth+access+media+ws: internal/modules/access/ internal/core/server/routes_access.go internal/app/superadmin_runner.go cmd/tools/permgen/ internal/tools/permgen/ migrations/repeatable/ tests/access/ tests/tools/permgen_test.go tests/ops/access_test.go tests/ops/access_pty_linux_test.go internal/modules/auth/ internal/core/server/routes_auth.go tests/internal/testutil/auth_seam_testutil.go tests/auth/ tests/api/auth_routes_test.go tests/api/global_middleware_auth_test.go tests/database/repository_auth_test.go tests/internal/testutil/harness_auth_test.go tests/internal/testutil/query_counter_auth_test.go internal/modules/media/ internal/core/server/routes_media.go tests/api/media_routes_test.go tests/api/media_upload_limit_test.go internal/modules/ws/ internal/core/server/routes_ws.go internal/app/ws_runner.go tests/ws/ tests/deploy/testdata/proxyecho/ws.go block:migrations/20261216000000_init_schema.up.sql block:migrations/20261216000000_init_schema.down.sql block:ops block:.vscode/tasks.json block:tests/schema/model_schema_test.go block:tests/api/swagger_test.go block:tests/number_parse_guard_test.go block:docker/proxy/Caddyfile block:tests/goroutine_guard_test.go block:tests/module_boundary_guard_test.go block:tests/deploy/proxy_test.go block:tests/deploy/proxy_docker_test.go block:tests/api/number_limits_guard_test.go
backups: internal/modules/backups/ internal/app/backups_runner.go internal/app/backups_alert.go docker/backup/ env/backup.env.example tests/backups/ tests/deploy/backup_compose_test.go tests/deploy/backup_script_test.go tests/deploy/backup_history_test.go tests/deploy/backup_docker_test.go tests/ops/backups_linux_test.go block:docker/docker-compose.yml block:ops block:tests/module_boundary_guard_test.go
alert: internal/modules/alert/ internal/app/alert_runner.go internal/app/backups_alert.go tests/alert/ tests/backups/stop_alert_test.go block:internal/core/server/error_handler.go block:tests/backups/checker_test.go block:tests/module_boundary_guard_test.go block:tests/goroutine_guard_test.go
alert+backups: internal/modules/backups/ internal/modules/alert/ internal/app/backups_runner.go internal/app/backups_alert.go internal/app/alert_runner.go docker/backup/ env/backup.env.example tests/backups/ tests/alert/ tests/deploy/backup_compose_test.go tests/deploy/backup_script_test.go tests/deploy/backup_history_test.go tests/deploy/backup_docker_test.go tests/ops/backups_linux_test.go block:docker/docker-compose.yml block:ops block:internal/core/server/error_handler.go block:tests/module_boundary_guard_test.go block:tests/goroutine_guard_test.go
```

Removing backups also takes its lines out of `docs/server_deploy.md` and `env/.env.example` by hand
(text only; the settings stay readable, an unused section costs nothing).

Redis cannot go without the worker (the task queue runs on it): remove `worker+redis` together.

## 4. Adding a feature

- A feature that may be removed later is a module: `internal/modules/<name>/` with its model,
  repository, service, handler and DTOs, each constructor marked `// @inject`, plus a
  `internal/core/server/routes_<name>.go` that mounts its routes in `init`, and its block in the
  init migration (`-- >>> module: <name>` ... `-- <<< module: <name>`). digen gives the container a
  `<Name>Module` struct for it.
- A feature of the core application uses the layers `internal/models`, `internal/repositories`,
  `internal/services`, `internal/handlers` and `internal/dto` (see CONTRIBUTING.md).

After any constructor change run `go run ./cmd/tools/digen`; after any API change run
`scripts/swagger.sh`.
