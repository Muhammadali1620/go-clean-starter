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
scripts/make-env.sh                                         # env/.env for this computer (random local secrets)
docker compose -f docker/docker-compose.local.yml up -d     # dev DB :5443, test DB :5445, Redis :6389
go run ./cmd/migrator up
./ops dev                                                   # http://localhost:8080/health, hot reload (air)
./ops dev all                                               # or every part (API, worker, scheduler, bot) in one process
scripts/test.sh                                             # the test gate
```

`./ops dev` runs [air](https://github.com/air-verse/air) (`go install github.com/air-verse/air@v1.67.4`) with
the tracked `.air.toml`; the modes reach the binary after `--` (`air -- -mode=http,task-worker`). `./ops dev
pick` shows the modes by number. VS Code: Terminal > Run Task lists the same commands (`.vscode/tasks.json`).

Swagger UI: `http://localhost:8080/swagger/index.html` (basic auth `DEV_USER` / `DEV_PASSWORD`,
dev-like environments only).

## A new project

```bash
scripts/new-project.sh ../my-service example.com/acme/my-service
```

copies the template (never secrets, volumes or `.git`; the VS Code tasks and `.air.toml` come along),
renames the module and every project name (the compose project, the containers, the database, the image and
backup names), sets the four local ports, writes `env/.env` (localhost, the ports, random local secrets,
mode 600) and runs `git init`. Options: `--name <short>`, `--db-port N`, `--test-port N`, `--redis-port N`,
`--app-port N` (defaults: the template's own ports). A port something listens on right now is refused: give a
new project ports of its own.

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

With the AI kit present, type `kit-help` in your agent (Claude Code, Antigravity or Codex): it teaches you, step by
step, how to work with the template and the kit.

## Commands

| Task | Command |
|---|---|
| Run a mode | `go run ./cmd/app -mode=http\|task-worker\|scheduler\|bot\|hybrid` |
| Several modes in one process (your computer only) | `./ops dev all`, `./ops dev http,task-worker`, `./ops dev pick` (`./ops run ...` without reload) |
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
