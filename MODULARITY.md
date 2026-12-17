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
go run ./cmd/app -mode=hybrid        # HTTP + bot polling in one process (local development)
go run ./cmd/migrator up             # apply the migrations
```

Every mode validates the configuration, opens the database and refuses to start unless its
session time zone is UTC. A mode exists only while its module's runner file is present
(`internal/app/*_runner.go`); an unknown mode is refused with the list of available ones.

## 2. The modules

| Module | What it is | Folder | Hook files (outside the folder) |
|---|---|---|---|
| auth | users, JWT, `RequireAuth`, `GET /api/v1/me` | `internal/modules/auth` | `internal/core/server/routes_auth.go`, `tests/internal/testutil/auth_seam_testutil.go` |
| access | role checks (`RequireRoles`) | `internal/modules/access` | used by route files |
| media | image upload, `/uploads` with nosniff | `internal/modules/media` | `internal/core/server/routes_media.go` |
| bot | the Telegram bot | `internal/bot` | `internal/core/server/routes_bot.go`, `internal/app/bot_runner.go` |
| worker | asynq client, task handlers, scheduler | `internal/worker` | `internal/app/deps_worker.go`, `internal/app/worker_runner.go`, `internal/app/scheduler_runner.go`, `tests/internal/testutil/deps_worker_testutil.go` |
| redis | the Redis client and the cache | `internal/core/database/redis.go`, `internal/repositories/cache_repository.go` | `internal/app/deps_redis.go`, `tests/internal/testutil/deps_redis_testutil.go` |
| firebase | push notifications | `internal/providers/firebase` | `internal/app/deps_firebase.go`, `tests/internal/testutil/deps_firebase_testutil.go` |
| backups | the daily checked dump, its encrypted off-server copy, the safe restore (server only), and the status checker of the api process | `internal/modules/backups`, `docker/backup/` | `internal/app/backups_runner.go`, `internal/app/backups_alert.go`; blocks in `docker/docker-compose.yml` and `ops` |
| alert | `alert.Send` (an ERROR log line, plus Telegram when configured) and the error alerts of the error handler | `internal/modules/alert` | `internal/app/alert_runner.go`, `internal/app/backups_alert.go`; a block in `internal/core/server/error_handler.go` |

The core (`internal/core`) never imports a module except through the hook files; a guard
(`tests/module_boundary_guard_test.go`) holds that. The module's own configuration section stays
in `internal/core/config` (an unused section costs nothing). auth and access are not optional yet:
the media routes and the harness use them.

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
stays valid (and gofmt-clean) without it.

## 3. Removing a module

1. Delete the paths of its line below (a folder ends in `/`), and the module's blocks in each
   `block:` file.
2. Regenerate the container: `go run ./cmd/tools/digen`.
3. Regenerate the API contract: `scripts/swagger.sh`.
4. `go mod tidy`, then the gate: `scripts/test.sh`.

`tests/modularity` does this for every line below in a copy of the tree, then checks that no block of
the module is left in any file, that the copy builds, vets, is gofmt-clean and passes its guards, that
`./ops` still runs, and (when the server compose file changed) that the compose file still validates.

The list the removal test reads (one module per line: name, then the paths):

```removals
bot: internal/bot/ internal/core/server/routes_bot.go internal/app/bot_runner.go block:tests/goroutine_guard_test.go
worker: internal/worker/ internal/app/deps_worker.go internal/app/worker_runner.go internal/app/scheduler_runner.go tests/internal/testutil/deps_worker_testutil.go tests/internal/testutil/fakes_worker_test.go
worker+redis: internal/worker/ internal/app/deps_worker.go internal/app/worker_runner.go internal/app/scheduler_runner.go tests/internal/testutil/deps_worker_testutil.go tests/internal/testutil/fakes_worker_test.go internal/core/database/redis.go internal/repositories/cache_repository.go internal/app/deps_redis.go tests/internal/testutil/deps_redis_testutil.go
firebase: internal/providers/firebase/ internal/app/deps_firebase.go tests/internal/testutil/deps_firebase_testutil.go
media: internal/modules/media/ internal/core/server/routes_media.go tests/api/media_routes_test.go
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
