# go-clean-starter

A template for Go backends: Echo, bun on PostgreSQL 18, Wire, asynq on Redis, an optional Telegram
bot and push notifications, with the safety rails a production service needs from day one.

- **UTC everywhere**: every mode refuses a database whose session is not UTC; the API speaks RFC3339
  with `Z`; a guard keeps local time out of the code.
- **Fail-closed configuration**: an unset or unknown `APP_ENV` is production-like; every secret has a
  public default that production refuses; validation names variables, never values.
- **Bounded input**: every request number and string has limits in its tags; decimals are bounded
  before they are parsed; out of limits is a 400 naming the field, never a 500.
- **Safe data access**: no whole-struct updates, FOR NO KEY UPDATE locks in a fixed order, lock and
  statement timeouts that answer a retryable 503, database errors mapped to fixed messages.
- **A real test harness**: per-test databases cloned from a migrated template on a throwaway test
  server, the production DI container with fakes only at external boundaries, query counting, a
  machine-wide test gate with a memory ceiling, and guard tests that keep the rules enforced.
- **Modules you can remove**: auth, access, media, bot, worker, Redis, push (MODULARITY.md).

## Quick start

```bash
cp env/.env.example env/.env
docker compose -f docker/docker-compose.local.yml up -d     # dev DB :5443, test DB :5445, Redis :6389
go run ./cmd/migrator up
go run ./cmd/app -mode=http                                 # http://localhost:8080/health
scripts/test.sh                                             # the test gate
```

Swagger UI: `http://localhost:8080/swagger/index.html` (basic auth `DEV_USER` / `DEV_PASSWORD`,
dev-like environments only).

## A new project

```bash
scripts/new-project.sh ../my-service example.com/acme/my-service
```

copies the template (never secrets, volumes or `.git`), renames the module, the compose project and
the container names, and runs `git init`. Options: `--name <short>`, `--db-port N`, `--test-port N`.

## AI agents

The rules for coding agents are one file, `AGENTS.md`: every agent reads it (Antigravity and others
directly; Claude Code through a thin `CLAUDE.md` that imports it with `@AGENTS.md`). The `/architect`
command is `.claude/commands/architect.md` for Claude Code and the same text in
`.agent/workflows/architect.md` for Antigravity. `DANGEROUS_COMMANDS.md` lists the commands that always
wait for the user's yes: Claude Code enforces it through `.claude/settings.json` (ask rules); Antigravity keeps
such rules in the user's own settings. In this template they come from the private AI kit
(`ai-kit/`, git-ignored, placed at the root by `ai-kit/sync.sh`); `scripts/new-project.sh` copies them
into a new project, which commits them. `tests/agent_files_guard_test.go` and
`tests/dangerous_commands_guard_test.go` keep them in shape.

## Commands

| Task | Command |
|---|---|
| Run a mode | `go run ./cmd/app -mode=http\|task-worker\|scheduler\|bot\|hybrid` |
| Migrations | `go run ./cmd/migrator up\|status`; after the freeze `./ops create-migration <name>`, `go run ./cmd/tools/migsum add` |
| Regenerate the permission codes after a model change | `go run ./cmd/tools/permgen` (then migrate) |
| The first super admin | `./ops create-super-admin` |
| Regenerate DI after a constructor change | `go run ./cmd/tools/digen` |
| Regenerate the API contract | `scripts/swagger.sh` |
| Tests | `scripts/test.sh`, `scripts/test.sh quick`, `scripts/test.sh -- ./tests/api -run X -timeout 5m` |
| Everything above, and the server | `./ops help` (one command file; it prints each real command before it runs it) |

## Documents

- CONTRIBUTING.md: the architecture, the rules and the tests.
- MODULARITY.md: run modes, optional modules, how to remove one.
- docs/server_deploy.md: the production server (the TLS proxy, updates, backups and alerts, restore).
- `docs/swagger.json`: the API contract.
