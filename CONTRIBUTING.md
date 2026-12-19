# Backend Architecture and Development Guidelines

The rules every change follows. They exist because each one prevented a real class of bugs: lost
updates, deadlocks, swallowed errors, unbounded inputs, local-time drift, flaky tests. Many are
enforced by guard tests (section 12), so a broken rule fails the gate.

## 1. Tech stack and run modes

- **Go**, **Echo** (`labstack/echo/v4`), **PostgreSQL 18** (one exact image tag everywhere),
  **bun** (`uptrace/bun`), **Wire** (driven by `// @inject` through `cmd/tools/digen`),
  **asynq** on **Redis** for background work, **shopspring/decimal** for every money value.
- One binary, several modes (`-mode=http | task-worker | scheduler | bot | hybrid`) and the
  migrator (`cmd/migrator`). See MODULARITY.md for the modes and the optional modules.
- Time is **UTC everywhere** (section 5).

## 2. Directory structure

The folder is the layer; the file name says the subject. The main file of a subject ends in its
role (`_model`, `_repository`, `_service`, `_handler`, `_dto`); a helper file may be named for what
it does (`update_columns.go`).

```text
cmd/
  app/              the binary (-mode ...)
  migrator/         migrations (up, status, create, guarded down)
  tools/digen/      the DI generator (thin wrapper over internal/tools/digen)
  tools/permgen/    the permission code generator
internal/
  app/              run modes and the hook files of optional modules
  core/
    config/         every setting, Default* constants, Validate*
    container/      the generated DI container (never edited by hand)
    database/       PostgreSQL, Redis, SQLSTATE mapping, transactions, SQL log masking
    decimalx/       bounded decimals from outside the process
    clock/          UTC time and client time parsing
    middleware/     rate limiter, health, basic auth, nosniff, no-store
    server/         router, validator, error handler, route hook files (routes_<module>.go)
    utils/          request helpers (bounded parsing, BindAndValidate), hashing, IP buckets
  models/ dto/ repositories/ services/ handlers/   the layers of the core application
  modules/<name>/   removable features: auth, access, media (their own model .. handler), alert, backups
  bot/ worker/ providers/   optional modules (MODULARITY.md)
  tools/            importable logic of cmd/tools and the migrator guard
migrations/         the init migration (one file until real data exists)
tests/              every test and the harness (section 12)
docs/               the generated swagger contract; server_deploy.md (the production server)
docker/             compose files, Dockerfile, proxy/ (the TLS proxy), backup/ (the backup script)
scripts/            test.sh (the gate), swagger.sh, new-project.sh
ops                 the command file: every local and server command (./ops help)
env/                .env.example (env/.env is never committed, printed or logged)
```

`pkg/` is ignored by git: no code lives there.

## 3. Naming

- Folders: lowercase, one word when possible. Files: snake_case.
- Receivers: one or two letters (`func (s *orderService)`), never `this` or `self`.
- camelCase private, PascalCase exported; no stutter (`auth.Service`, not `auth.AuthService`).
- Units in names when a number has one: `AccessExpiryMinutes`, `ReadTimeoutSeconds`.
- Every code identifier, comment and commit message is English.

## 4. Layers

**Handlers** (`internal/handlers`, a module's `*_handler.go`): echo only. Bind and validate the
request DTO (`utils.BindAndValidate`), call one service, write `dto.NewResponse`. No business
logic, no SQL, no models in requests. Every handler has complete swagger godoc (section 11).

**Services** (`internal/services`, a module's `*_service.go`): all business logic. No echo, no
HTTP status codes, no SQL: data goes through repositories. Errors are `models.AppError`.

**Repositories** (`internal/repositories`, a module's `*_repository.go`): all SQL, through bun.
No business rules. They join the transaction carried by the context (`Conn(ctx)` /
`database.IDB(ctx, db)`).

**DI**: every constructor that the container builds is marked `// @inject` on its own line in its
doc comment. Run `go run ./cmd/tools/digen` after adding or changing one; its output is
deterministic (a second run gives no diff; `tests/tools` checks the committed container).

Read a neighbouring file first and copy its patterns.

## 5. Coding style

- **Errors are never ignored.** Wrap with context: `fmt.Errorf("load order: %w", err)`. See section 6.
- **Time is UTC.** `clock.NowUTC()`; time columns are `TIMESTAMPTZ`; the API writes RFC3339 with
  `Z`; every mode refuses a database whose session time zone is not UTC; containers run with
  `TZ=UTC`. `time.Local`, `time.LoadLocation`, `time.FixedZone` and zone names are refused by
  `tests/utc_guard_test.go`. A business rule that needs a local day converts at the edge, in one
  named function, with a test.
- **Date filters** are half-open: `clock.ParseDateRangeUTC` turns `from`/`to` days into
  `[from 00:00, to+1 day 00:00)`; queries use `>= from AND < before`, never `<= 23:59:59`.
- **Finite value sets** (statuses, roles, types, modes) are a named string type with typed
  constants, backed by a CHECK in SQL. Never a raw literal: `u.Role == auth.RoleAdmin`, never
  `"ADMIN"` (`tests/raw_finite_literal_guard_test.go`, also for SQL text).
- **Logging**: the standard `log` package only, one line per event, never a secret (tokens,
  passwords, hashes, credentials) and never personal message text (`tests/logging_guard_test.go`).
- **Godoc** on every exported identifier.

## 6. Errors

- Services and handlers return `models.AppError` (`NewAppError(type, code, message)`): the type is
  the HTTP status, the code is what clients switch on, the message is for humans. The error handler
  writes every error as `dto.ErrorResponse`; a 5xx is logged with its cause, the client never sees
  the cause.
- `database.MapDBError` maps a database error to a fixed client message that never carries
  constraint names or values: no rows 404; unique 409; foreign key and RESTRICT (23503, 23001) 400;
  too long, check, not-null, bad text 400; numeric overflow 409; deadlock, serialization failure,
  lock timeout, statement timeout **503 retryable** (`database.IsRetryable`: the caller retries
  the whole operation); anything else 500.
- **No dropped errors** in services, handlers, worker, modules and the bot
  (`tests/dropped_error_guard_test.go`, empty allowlist). The reason: inside a transaction a
  swallowed failed statement aborts it, and COMMIT of the aborted transaction answers no error
  through pgdriver while storing nothing (`TestAbortedTx_CommitReturnsNilAndStoresNothing`).
  Best-effort work happens only outside a transaction, and logs.
- **Only a real no-row becomes a 4xx**: `models.NotFoundAs(err, type, code, msg)`. Never
  `if err != nil || x == nil { return 404 }`: a database failure would look like a missing row
  (`tests/not_found_mask_guard_test.go`). A database failure in authentication is a 503, never a 401.
- Wrapping keeps the inner AppError: `NewAppErrorWrap` returns an existing AppError unchanged. To
  remap one (for example to 503), build a new AppError and keep the cause.

## 7. Request validation

- Bind with `utils.BindAndValidate`: it binds, bounds every decimal in the request
  (`utils.CheckDecimalsIn`) and runs the validate tags. Out of limits is always a 400 naming the
  field, never a 500.
- **Every number a request can set has explicit limits in its tag.** Integers and floats a lower
  and an upper bound (`min=1,max=100`); ids only a lower one (`min=1`).
- **Decimals** from outside the process are `decimalx.Decimal` (bounded at decoding: exponent ±20,
  40 digits, 64 bytes of text) and state their limits with the decimal tags: `dgt=`, `dgte=`,
  `dlte=`, `cents`, or the aliases `money` (`dgte=0,cents,dlte=MaxMoneyUnits`), `money_pos`,
  `money_cap`. The builtin range rules panic on a decimal and `required` never runs on a
  non-pointer struct: both are refused by the guard. Decimal text is parsed only by
  `decimalx.ParseDecimal`; two decimals are checked only by `decimalx.HasAtMostTwoDecimals`.
- **Every string** has an upper length bound (`max=`); slices need `dive` for their elements.
- **Hand-parsed numbers** (query, path, form) go through `utils.ParseIntInRange(name, raw, min, max)`
  with stated limits (`tests/number_parse_guard_test.go` lists every strconv site).
- Rules over two fields live in the service. Database CHECKs are the last line of defence.
- Tests never send attack-sized values except to the bounding functions themselves.

## 8. Transactions and locks

- `Transactor.RunInTx` runs READ COMMITTED; called with a transaction in the context it joins it.
- Lock several rows in **ascending id order** (`FindAllByIDsForNoKeyUpdate`), always the same order
  across flows.
- **FOR NO KEY UPDATE, not FOR UPDATE.** Every INSERT of a child row takes FOR KEY SHARE on its
  parent through the foreign key; FOR UPDATE on that parent conflicts with it and deadlocks against
  concurrent child inserts (40P01). FOR NO KEY UPDATE does not, and is what a non-key UPDATE takes
  anyway. Use FOR UPDATE only when a key column changes.
- A transaction that may wait behind a contended row sets `database.SetLocalLockTimeout`
  (`DefaultLockTimeout`, 2 s) and, for bounded work, `SetLocalStatementTimeout`: a context deadline
  alone does not stop a statement waiting on a lock. A timeout is the retryable 503.
- A precondition decided on an unlocked read goes into the UPDATE's WHERE (compare-and-set) and the
  write requires exactly one row; otherwise lock the row first.
- Advisory locks are taken first, or kept outside the row lock order.
- Bulk work is chunked (a few hundred rows per transaction): locks are held until commit.

## 9. Writes and bun pitfalls

- **No whole-struct UPDATE.** A whole-struct write of a row read earlier silently reverts every
  column another flow changed in between (the lost update). `BaseRepository` has no `Update`; write
  with `UpdateColumns(ctx, entity, columns...)` and an explicit list per flow
  (`repositories.WithAudit(...)`), stamping the audit columns with `AuditModel.Touch(userID, now)`
  (`tests/whole_struct_update_guard_test.go`).
- **bun `default:` tags** (pinned by `tests/schema/bun_default_tag_test.go`): a field tagged
  `default:X` without `nullzero` writes DEFAULT on INSERT when its Go value is zero, so `false` is
  stored as the default. Every UPDATE writes the zero literally. A `nullzero` field or a nil pointer
  is DEFAULT on INSERT and on struct UPDATEs, and NULL in a bulk UPDATE. Rule: if zero is
  meaningful, no `default:` tag (write the value explicitly); if zero is never valid, the tag may
  stay with a reason in `defaultTagAllowlist` (`tests/schema/default_audit_test.go`).
- Nullable columns use plain Go types with `nullzero`; pointers only where NULL and zero differ.
- Computed or virtual fields go on response DTOs, never on models.
- Join filters on a soft-deleted relation go in the ON clause of a LEFT JOIN, not the WHERE (or the
  base row disappears).
- New secret columns are added to the SQL log mask (`internal/core/database/sql_log.go`) with a
  case in `tests/database/sql_log_mask_test.go`.

## 10. Queries and async work

- **No N+1.** Read related rows with one query (`FindAllByIDs`, `bun.In`, joins) and join in
  memory. Every batch operation has an `AssertNoNPlusOne` test, or `AssertMaxQueries` when its size
  cannot vary.
- A new index ships with `EXPLAIN (ANALYZE, BUFFERS)` on seeded data volume.
- **No fire-and-forget goroutines.** Background work is an asynq task (`TaskDistributor.Enqueue`),
  enqueued only **after** the transaction that produced it commits (a rolled-back request leaves no
  task behind). A task a user can re-enqueue gets an `asynq.TaskID` (a conflict means "already
  queued"). Post-commit side effects run with a bounded, detached context and never change the
  response. Every `go` statement in `cmd/` and `internal/` is listed with its reason in
  `tests/goroutine_guard_test.go`: the HTTP runner's own (it waits for them), the bot's hybrid
  polling, and **one bounded exception**: the alert module's error alert (`alert.ServerError`) is
  sent in a goroutine started right after a 5xx, so the request never waits; at most 4 in flight
  (else dropped and counted), each within one 5 s deadline, with `recover`, waited for when the app
  closes.
- A periodic task is data in `worker/scheduler.PeriodicTaskSpecs()`; cron times are UTC.

## 11. The API contract

Swagger is the frontend's only contract: no separate API documents. Every handler's godoc has
`@Summary`, `@Description`, `@Tags`, `@Produce`, `@Success`, `@Router`, a `@Failure` for every
answer it can give (at least 500, 401 when `@Security`, 400 for a body), all with
`dto.ErrorResponse`; every DTO field has an `example` tag. Run `scripts/swagger.sh` after any API
change. `tests/api/swagger_test.go` fails when a mounted route has no operation, an operation has
no route, or a godoc is incomplete. A response that carries personal data sends
`Cache-Control: no-store`.

## 12. Tests

Every change is proven by integration tests against a real PostgreSQL: the behaviour, no N+1, and
the role matrix of every guarded operation.

### Running

```bash
docker compose -f docker/docker-compose.local.yml up -d postgres-test   # the test server, 127.0.0.1:5445
scripts/test.sh                                   # the gate (definition of done)
scripts/test.sh quick                             # only the packages a diff touches
scripts/test.sh -- ./tests/api -run TestMe -timeout 5m   # a subset: size -timeout to the run
```

Every run, subsets, loops and break checks included, goes through `scripts/test.sh`, never plain
`go test`: the gate holds a lock shared by **every project built from this template**
(`$XDG_RUNTIME_DIR/go-test-gate.lock`), so two projects' gates never run at once on one machine.

| Variable | Default | Purpose |
|---|---|---|
| `APP_TEST_DB_HOST` / `APP_TEST_DB_PORT` | `localhost` / `5445` | The test server. |
| `APP_TEST_ALLOW_DEV_SERVER` | unset | The harness refuses the dev server (port 5443, or a server holding `POSTGRES_DB`) unless `1`. |
| `APP_TEST_ALLOW_REMOTE` | unset | Non-loopback hosts are refused unless `1`. |
| `APP_TEST_LANES` | 2 × CPUs | The most tests running at once across all test processes. |
| `APP_TEST_BUNDEBUG` | `0` | Forwarded to `BUNDEBUG`. |
| `APP_TEST_MEMORY_MAX` / `_HIGH` / `APP_TEST_CPU_WEIGHT` | `5.5G` / `5000M` / `20` | The gate's ceiling. `APP_TEST_DRY_RUN=1` prints the command. |

An unreachable test server fails every package at once with one line naming the start command; a
test never skips for it.

### The test server and the gate

- `postgres-test` keeps its data in tmpfs with fsync, synchronous commit and full page writes off,
  minimal WAL and autovacuum off: correct only for throwaway data. Never copy these settings to the
  dev server.
- `scripts/test.sh` runs `go test ./... -race -count=1 -timeout 105m -args -test.timeout=45m` inside
  a systemd user scope (MemoryMax 5.5G, no swap, low CPU weight, `nice`, `ionice`), trims Go's build
  cache before the run (a trim during a run breaks compiles) and gives cmd/go 60 minutes more than
  the binaries' own alarm, so a package's wait for its lanes never eats its run time. If the ceiling
  kills a run, lower `-p` or `APP_TEST_LANES`, never the ceiling.

### Lanes

A lane is a session advisory lock on the test server. `testutil.Main` takes its process's share
all or nothing before `m.Run` and sets `-test.parallel` to it; waiters go strictly in order; a
waiter fails only when the queue stops moving (no lane or test database change for 10 minutes) or
at a cap below cmd/go's timeout. Never lower `-p` or `-parallel` to make a run pass.

### Layout and harness

- All tests live under `tests/` (`tests/layout_test.go`). The harness is `tests/internal/testutil`;
  shared fixtures go in `tests/internal/svcfix`. Tests are external test packages.
- Every package that uses the database declares `func TestMain(m *testing.M) { testutil.Main(m) }`.
- `testutil.NewTestDB(t)` clones a per-process template (migrated by the real migrator) into a
  fresh `app_test_*` database, dropped in cleanup. `testutil.NewApp(t, opts...)` builds the real
  wire container on it; only external boundaries are fakes: a miniredis per app (`app.Redis()`), a
  `FakeDistributor` (`app.Distributor()`, `FailNext`), a `FakePushSender` (`app.Push()`).
  `testutil.NewHTTPServer(t, app, opts...)` serves the production router; `app.Token(t, user)`
  mints an access token.
- Fixtures insert bun models directly (`testutil.Insert`, `testutil.CreateUser`), never through
  services, and write every value a test relies on.
- `testutil.CountQueries`, `AssertMaxQueries`, `AssertNoNPlusOne` count every statement (BEGIN and
  COMMIT included). `testutil.RunConcurrently(n, fn)` starts n goroutines at a barrier.

### Waits and concurrency

- A test waits for the fact it needs with a generous bound (poll it), never a fixed sleep before a
  positive assertion, never a production-sized timeout the load can beat, never a retry loop or a
  `t.Skip` for flakiness. No timing assertions in end-to-end tests.
- A goroutine started by test code never calls `require.*`, `t.Fatal*` or `t.FailNow`: it reports
  back through a channel or a `section.T` (`tests/internal/section`). Every goroutine ends before its
  test ends.
- Tests that wait for each other at a barrier are the parallel subtests of one sequential top-level
  test, at most `-test.parallel` of them.
- Characterization tests assert only correct behaviour; a known gap goes to the report, never into a
  test that pins it.

### Guards

Guard tests read the code and fail on a broken rule. Each has an allowlist keyed by site (file,
function, callee: no line numbers), every entry needs a written reason, and a stale entry fails. A
guard whose scan sees too little fails as blind. Each guard has a self-test that plants the
violations it must find, and every guard is proven by a **break check**: plant one real violation
(or remove the protection), run it, see it red, restore.

| Guard | Rule |
|---|---|
| `tests/layout_test.go` | tests only under `tests/` |
| `tests/dropped_error_guard_test.go` | no dropped errors |
| `tests/not_found_mask_guard_test.go` | a database error never becomes a 4xx |
| `tests/decimal_parse_guard_test.go` | decimal text parsed only by `decimalx.ParseDecimal` |
| `tests/number_parse_guard_test.go` | hand-parsed numbers have stated limits; one two-decimals check |
| `tests/api/number_limits_guard_test.go`, `string_limits_guard_test.go`, `bind_coverage_guard_test.go` | every request number and string is bounded by its tags; decimals bound through `BindAndValidate` |
| `tests/raw_finite_literal_guard_test.go` | finite value sets through typed constants |
| `tests/whole_struct_update_guard_test.go` | no whole-struct UPDATE |
| `tests/utc_guard_test.go` | no local time, no non-UTC zone |
| `tests/logging_guard_test.go` | standard `log` only, no secret in a log line |
| `tests/module_boundary_guard_test.go` | modules imported only through their hook files |
| `tests/goroutine_guard_test.go` | every `go` statement at a listed site with its reason (no fire-and-forget) |
| `tests/test_seam_guard_test.go` | a `*ForTests` field is never set in production code |
| `tests/private_words_guard_test.go` | private words stay out of public files; the AI kit names no person |
| `tests/agent_files_guard_test.go` | the AI kit's `AGENTS.md` (the rules for every agent) at most 20,000 bytes and ASCII; `CLAUDE.md` thin and importing it; each Claude Code command byte-identical to its Antigravity workflow; the template's kit files never public |
| `tests/dangerous_commands_guard_test.go` | the kit's `DANGEROUS_COMMANDS.md` keeps every required entry; Claude Code's `.claude/settings.json` ask rules are exactly its list; every sample dangerous command matches a rule of each agent, no harmless one does |
| `tests/schema/*` | init migration rules, models match the schema, TIMESTAMPTZ, `default:` tags |
| `tests/deploy/*` | one exact PostgreSQL image, the 18 data path, UTC in every container; the server compose layout (only the proxy published, own variables only, hardening, pinned images), the Caddyfile's numbers against the app's defaults, the backup script, the sparse server folder |
| `tests/ops/*` | `./ops`: help = dispatch, every confirmation covered and refused without a terminal, no env value printed, the local database and Redis guards, the server env checks |
| `tests/modularity/*` | every optional module removed (paths and marked blocks): the tree builds, vets, is gofmt-clean, passes its guards; `./ops` runs; the compose file validates |
| `tests/api/swagger_test.go` | every route documented, every godoc complete |

A break check runs through the gate too (`scripts/test.sh -- <pkg> -run <guard> -timeout 5m`),
preferably with `go test -overlay` so the tree is never edited; a script that edits a file restores
it by trap and checks the restore. A break that does not compile is not a red.

### Schema checks

- **One init migration until the first server holds real data.** `migrations/*_init_schema.up.sql`
  is the whole schema in final form: a column goes into its table's one `CREATE TABLE`, an index right
  after its table, each module's objects between its `-- >>> module: <name>` markers. No `ALTER TABLE`
  and no `DO $$` block (`TestInitMigration_NoAlterOrDo`); every statement idempotent, in the down
  script too (`IF [NOT] EXISTS`); every object created once. `TestSchemaLifecycle` runs up, up again
  (nothing changes), down, down again, up on a fresh database.
- Before the first server holds real data, switch to numbered migrations: freeze the init file and
  add one file per change.
- Every bun model is listed in `allModels` (`tests/schema/model_schema_test.go`), which selects
  every mapped column against the migrated schema.

## 13. Configuration and release checklist

### Environments

`APP_ENV` is `development`, `testing` or anything else, which is **production-like** (unset and
typos included). Code asks `config.IsDevLikeEnv` / `IsProductionLike`, never compares the string.

### Validation

Every mode runs `Config.Validate()` before connecting to anything; the migrator runs the database
and flag checks. Problems are joined into one error naming every variable, **never a value**.
Integers, ports, sizes and flags parse strictly: a malformed value fails by name instead of falling
back. Every secret has a `Default*` constant (public knowledge) that a production-like environment
refuses, plus a minimum length where it matters.

| Variable | Default | Production rule |
|---|---|---|
| `JWT_SECRET` | `DefaultJWTSecret` | set, not the default, at least 32 characters |
| `DEV_USER` / `DEV_PASSWORD` | `DefaultDevUser` / `DefaultDevPassword` | set, not the default; password at least 16 |
| `POSTGRES_PASSWORD` | `postgres` | set, not the default |
| `DB_SSLMODE` | `disable` | `require`, `verify-ca` or `verify-full` |
| `REDIS_PASSWORD` | empty | set when Redis is configured |
| `CORS_ALLOW_ORIGINS` | local dev servers | an explicit list without `*` |
| `BOT_WEBHOOK_SECRET_TOKEN` | empty | 16-256 characters in webhook mode (every environment) |
| `ENABLE_DEV_ENDPOINTS` | false | off; when on, a startup warning |
| `ALERT_TELEGRAM_BOT_TOKEN` | `DefaultAlertTelegramBotToken` (empty: Telegram off) | a Telegram token's shape when set (every environment); never logged |
| `ALERT_TELEGRAM_CHAT_IDS` | empty | integers, 1-10, no duplicates (every environment) |
| `BACKUP_ALERTS` | unset | `telegram`, `log-only` or `off`; with the backups module, unset refuses the start, and `telegram` needs the alert module, its token and its chat ids |
| `BACKUP_STATUS_DIR` / `BACKUP_ALERT_STALE_HOURS` / `BACKUP_ALERT_REPEAT_HOURS` | `/backups-status` / 26 / 6 | absolute / 1-168 / 1-168 (every environment) |

Add a secret: a `Default*` constant, a `Validate*` check naming the variable, the line in
`env/.env.example` (a test requires every setting there), and the mask list if it can reach SQL.

### Timeouts and limits

- HTTP server: header 10 s, read 60 s, write 120 s, idle 120 s. A handler runs at most
  `LongestHandlerSeconds` (30 s); longer work is a background task.
- Database: every explicit `SET LOCAL` bound (at most 30 s) < `DB_STATEMENT_TIMEOUT_SECONDS` (45 s)
  < `DB_READ_TIMEOUT_SECONDS` (60 s), each gap at least 5 s, so a runaway statement ends with the
  server's clean 57014 and never with a client cut. The migrator runs DDL without a statement timeout.
- The global rate limiter counts a request with a valid access token per user, any other per IP
  bucket (IPv6 /64), in memory per process; a refusal is 429 with `Retry-After`. Routes add their own
  per-user limits (`middleware.KeyedRateLimit`).
- The client IP comes from `X-Real-IP` only when the peer is loopback or private (the TLS proxy);
  the app port must never be reachable from the internet directly.

### Dev endpoints

Swagger and other dev routes are mounted only when `DevEndpointsEnabled()` (dev-like, or the explicit
opt-in), each route behind `middleware.BasicAuth` (per route, never a group with middleware: echo
gives such a group a catch-all route behind the same middleware).

### Release checklist

- Every production variable set (table above); `env/.env` never in the image (the Dockerfile copies
  no env files and runs as a non-root user with `TZ=UTC`).
- The database server, database or role is UTC (the compose files set `timezone=UTC`); the app refuses
  otherwise.
- PostgreSQL with TLS (`DB_SSLMODE=require` or stricter): the server compose mounts a certificate
  (`docker/docker-compose.yml` says how to create it).
- Uploads live in a named volume owned by the image's non-root user.
- A TLS proxy in front that strips and sets `X-Real-IP` and `X-Forwarded-Proto`.
- `/uploads` is served with nosniff.
- The migrator: `up` and `status` are safe; `down` needs an interactive terminal, the typed database
  name and, in production, `ALLOW_SCHEMA_DOWN=true`.
- Push works only when the Firebase credentials file exists and loads; otherwise every mode starts
  with push disabled and says so in one log line.
- The server runs only through `./ops server-...` in its sparse server folder (`docs/server_deploy.md`):
  `APP_ENV=production` (`./ops` refuses a development value there), `OPS_IMAGE`, `OPS_DOMAIN`, and
  `env/backup.env` with a crypt remote.
- The TLS proxy (Caddy, pinned by digest) is the only published part (80, 443, IPv4), hardened, with
  only `OPS_DOMAIN` and `OPS_ACME_EMAIL`; PostgreSQL, Redis and the proxy never get `env/.env`, only
  their own variables. `tests/deploy` pins the proxy's numbers against the app's own defaults.
- Backups run (the backups module) and their alerts reach someone: `BACKUP_ALERTS=telegram` with the
  `ALERT_TELEGRAM_*` settings (one admin group with the bot added is recommended), or `log-only`
  where the logs are watched. Run `./ops server-backup-now` and `./ops server-backups` at setup, and a
  restore drill every month.

## 14. The server kit: `./ops`, backups and alerts

- **`./ops`** is the one command file (bash 3.2): the local dev commands and every server command.
  It prints each real command before it runs it, never prints a value of an env file (it reads the
  few keys it needs line by line, never sources a file), refuses a local command whose database or
  Redis is not local, refuses `server-` commands in a folder with code and docker compose in a git
  worktree, and asks for a typed word (in a red or yellow box, only on a terminal) before anything
  that stops the server or changes data. `tests/ops` covers every command.
- **Backups** (`docker/backup/backup.sh`, the backups module): a daily checked dump, an encrypted
  off-server copy (rclone crypt, configured only by `RCLONE_CONFIG_*` in `env/backup.env`), a restore
  into a new or an empty database. The status files are written through a temp file of the writer's
  own and renamed; the history under its own lock (`flock -n` retried every 0.1 s, at most 10 s; a
  locked history never blocks a backup). Backups never run locally.
- **The backup checker** runs in the api process (http and hybrid modes), on a ticker owned by the
  app: one check at start, then every 30 minutes; never inside a request. It alerts a kind (the dump,
  the copy) with no good run for 26 hours at most once per 6 hours, and sends one "OK again". Its
  repeat state is in memory (a restart may send one more).
- **The alert module**: `alert.Send(ctx, kind, text)` writes an ERROR log line and, with
  `ALERT_TELEGRAM_BOT_TOKEN` and `ALERT_TELEGRAM_CHAT_IDS`, sends to every chat within one 5 s
  deadline, never retried; a failure or a panic never reaches the caller ("Telegram send failed" at
  most once per hour). The error handler's one call (`alert.ServerError`) alerts a 5xx: one message
  per (method, route pattern, status) per 10 minutes, at most 1,000 keys and 20 messages a minute, at
  most 4 in flight; the error text masked (quotes, paths and URLs, parenthesised groups, values after
  `=`, e-mails, `+` phones, runs of 4+ digits; 200 runes); never the raw URL.
