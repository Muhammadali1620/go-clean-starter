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

### Run modes and the supervisor

- Every serving selection runs under ONE supervisor (`internal/app/supervisor.go`): a single mode on a server,
  or, on a developer's computer only, a comma list (`-mode=http,task-worker`) or `all` (`./ops dev all`,
  `./ops dev pick`). `hybrid` is the alias `http,bot`, through the same code. A list or `all` is refused in a
  production-like `APP_ENV`: servers run one mode per container.
- One process means one configuration, one database pool, one optional-infrastructure build and one
  container. `Validate`, every `configChecks` and every selected mode's `check` run before anything opens;
  under `all` a mode whose check refuses is skipped (one log line, named in the `ready:` line), a named mode is
  refused.
- Each mode runs in its own goroutine with its own context. The first mode that returns before the process
  is stopped (an error, or nil) stops the others; the process exits non-zero naming it. On SIGINT / SIGTERM
  the modes stop ONE BY ONE in stop order: **http first** (no new request enqueues work), then bot,
  scheduler, and **task-worker last** (it drains). Each stop is bounded by the mode's own graceful timeout
  plus 5 s (http 15 s, bot 10 s, scheduler 5 s, task-worker 13 s); an overrun is logged with the mode, the
  next mode is still stopped, and the app is then NOT closed (the database is never closed under a live
  runner): the process exits non-zero.
- Every runner is joined before `App.Close`; the database closes last. The supervisor logs one start and one
  stop line per mode and one `ready: <modes>` line when every mode serves.
- A new serving mode registers with a stop rank no other mode holds and a stop bound (`registerMode` panics
  at init otherwise; `tests/run_modes_guard_test.go`), and a line in ops' `APP_SERVING_MODES` (in its
  module's block).

## 2. Directory structure

The folder is the layer; the file name says the subject. The main file of a subject ends in its
role (`_model`, `_repository`, `_service`, `_handler`, `_dto`); a helper file may be named for what
it does (`update_columns.go`).

```text
cmd/
  app/              the binary (-mode ...)
  migrator/         migrations (up, status, create, guarded down)
  tools/digen/      the DI generator (thin wrapper over internal/tools/digen)
  tools/migsum/     the migration freeze and pinning (freeze, add)
  tools/permgen/    the permission code generator (the access module)
internal/
  app/              run modes and the hook files of optional modules
  core/
    config/         every setting, Default* constants, Validate*
    container/      the generated DI container (never edited by hand)
    database/       PostgreSQL, Redis, SQLSTATE mapping, transactions, SQL log masking
    decimalx/       bounded decimals from outside the process
    clock/          UTC time and client time parsing
    middleware/     request id, rate limiter, health, basic auth, nosniff, no-store
    server/         router, validator, error handler, route hook files (routes_<module>.go)
    utils/          request helpers (bounded parsing, BindAndValidate), hashing, IP buckets, error masking
  models/ dto/ repositories/ services/ handlers/   the layers of the core application
  modules/<name>/   removable features: auth, access, media (their own model .. handler), alert, backups
  bot/ worker/ providers/   optional modules (MODULARITY.md)
  tools/            importable logic of cmd/tools: digen, migsum, the migrator, the migrator guard, permgen
migrations/         the init migration, repeatable/ (the permissions seed), after the freeze migrations.sum
                    and one numbered pair per change (section 16)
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
doc comment (`// @inject`, `//@inject` and the `swag fmt` spelling `//<tab>@inject`). Run
`go run ./cmd/tools/digen` after adding or changing one; its output is deterministic (a second run
gives no diff; `tests/tools` checks the committed container). digen's rules:

| Rule | Example |
|---|---|
| A container field is named after the constructor's RESULT type | `NewXyzStorage() *XyzStorage` -> `XyzStorage`; `NewRedisCacheRepository() CacheRepository` -> `CacheRepository` |
| A generic result joins its type arguments | `*Repo[models.User]` -> `RepoUser`; `Repo[Pair[A, B]]` -> `RepoPairAB` |
| Two constructors of one struct with one field name are an error naming both | rename a result type |
| Folders below a layer or a module are scanned; each package gets an import name | `internal/services/orders` -> `services_orders` |
| Every `internal/modules/<x>` folder gets its `XModule` struct, even before its first constructor | `AccessModule` |
| A slice, map, func or channel result, or a type-parameterised constructor, is refused | return a named type |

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
  `tests/goroutine_guard_test.go`: the HTTP runner's own (it waits for them), the supervisor's one
  per mode (it joins each), and **one bounded exception**: the alert module's error alert (`alert.ServerError`) is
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
| `tests/modularity/*` | every optional module removed (paths and marked blocks): the tree builds, vets, is gofmt-clean, passes its guards; `./ops` runs; the compose file validates. The copies that run the whole suite get this tree's test database login through the environment (they have no `env/.env`) |
| `tests/api/swagger_test.go` | every route documented, every godoc complete |

A break check runs through the gate too (`scripts/test.sh -- <pkg> -run <guard> -timeout 5m`),
preferably with `go test -overlay` so the tree is never edited; a script that edits a file restores
it by trap and checks the restore. A break that does not compile is not a red.

### Schema checks

- **One init migration until the freeze** (section 16). `migrations/*_init_schema.up.sql`
  is the whole schema in final form: a column goes into its table's one `CREATE TABLE`, an index right
  after its table, each module's objects between its `-- >>> module: <name>` markers. No `ALTER TABLE`
  and no `DO $$` block (`TestInitMigration_NoAlterOrDo`); every statement idempotent, in the down
  script too (`IF [NOT] EXISTS`); every object created once. `TestSchemaLifecycle` runs up, up again
  (nothing changes), down, down again, up on a fresh database.
- After the freeze every change is a numbered pair; `TestMigrationsGuard_Tree` checks the tree's phase
  (section 16).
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
| `REDIS_TLS` | false | off for the compose Redis (private network, no TLS); `true` for a managed Redis that requires TLS |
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
- Uploads (`media.LimitUploads`, per process): at most 8 are read and handled at once; one more waits at
  most 10 s, before its body is read, then gets a 503 with `Retry-After`. A file above 1 MiB goes to a
  temporary file, always removed. A new route that reads a multipart form gets the same middleware.
- `REDIS_TLS=true` puts EVERY Redis connection on TLS 1.2 or newer (`RedisConfig.TLSConfig`, for go-redis
  and asynq): the certificate must be valid for `REDIS_HOST` under the system's trusted roots, and nothing
  turns that check off. A new Redis client takes its TLS configuration from there.
- The client IP comes from `X-Real-IP` only when the peer is loopback or private (the TLS proxy);
  the app port must never be reachable from the internet directly.

### Dev endpoints

Swagger and other dev routes are mounted only when `DevEndpointsEnabled()` (dev-like, or the explicit
opt-in), each route behind `middleware.BasicAuth` (per route, never a group with middleware: echo
gives such a group a catch-all route behind the same middleware).

`POST /dev/worker-ping` (the worker module, dev routes only) enqueues one `dev:ping` task; a running
task-worker logs `dev ping task processed: <task_id>`. It is the smoke check of "enqueued here, processed
there" (`./ops dev all`, then one request).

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
- **The backup checker** runs in the api process (the http mode, alone or in a list), on a ticker owned by the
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

## 15. Auth, access, the first super admin and the request id

**Auth** (`internal/modules/auth`, optional, on by default):

- The login identifier is `auth.LoginID`, checked in ONE place (`login_id.go`, `ParseLoginID`): the column,
  the JSON field (`login`) and the DTO tags are generic. The default is a phone number in E.164 form (spaces,
  dashes and brackets dropped). A project that logs in by e-mail rewrites `ParseLoginID` only.
- Passwords: 8 characters to 72 bytes with a letter and a digit (`utils.ValidatePassword`), bcrypt; never
  logged or returned (`TestAuth_NoSecretInLogs`).
- A login is a session (`user_sessions`): one family of refresh tokens. The JWTs carry the session (`sid`)
  and, in a refresh token, its generation (`gen`); the row stores only the SHA-256 of the current refresh
  token. `RequireAuth` reads the user and the session in ONE query, so a logout or a revocation ends the
  session's access tokens at once.
- **Refresh rotates** under the session's row lock (`FOR NO KEY UPDATE`, a lock timeout): a new pair,
  generation + 1. The token of the IMMEDIATELY previous generation within 10 s of its rotation answers 409
  `REFRESH_ALREADY_ROTATED` and changes nothing (a parallel refresh of an honest app). Any other old token
  (an older generation, or the previous one later) is a reuse: the whole session is revoked (`TOKEN_REUSED`),
  the revocation commits, then 401; no token is ever issued on a reuse. **Frontends refresh once, behind a
  single-flight**, and on 409 use the pair the winning call received.
- Logout ends the current session; logout-all every session; a password change every other session (the
  current one stays). Sessions are revoked, never deleted.
- **Revocation hooks** (`revocation.go`): every flow that ends sessions (logout, logout-all, a password
  change, a refresh-token reuse) calls `RevocationHooks.SessionsRevoked` AFTER its commit; a project's
  deactivation flow calls `RevocationHooks.UserDeactivated` after its own. Empty by default; the ws module
  adds its hub at start, so the session's WebSocket connections close at once. A notifier returns nothing and
  never blocks: the revocation is already stored and `RequireAuth` enforces it.
- Every database or cache failure in an auth flow is a 503, never a 401 (an outage must not log users out).
- **Limits** (`limiter.go`, through `repositories.CacheRepository`, fail closed with 503): 5 failed logins of
  one login, each within 15 minutes of the previous one, lock it for 15 minutes; failed logins per client
  network (`AUTH_LOGIN_IP_MAX_FAILURES` per `AUTH_LOGIN_IP_WINDOW_MINUTES`; an IPv6 address counts as its /64);
  registrations per network (`AUTH_REGISTER_IP_PER_HOUR`; every attempt counts, a taken login too); 5 wrong
  current passwords per user lock the password change for 15 minutes. An unknown login costs the same bcrypt
  work as a wrong password and gets the same answer. The cache is Redis when configured, otherwise the bounded
  per-process memory store (100,000 keys; N processes allow N times every limit).
- Registration is open unless `AUTH_REGISTRATION_DISABLED=true`; a taken login is one neutral 409
  `LOGIN_UNAVAILABLE`. `auth.RegistrationVerifier` is the hook a project replaces (an SMS code, an invitation).

**Access** (`internal/modules/access`, optional, on by default, needs auth):

- Roles `SUPER_ADMIN`, `ADMIN`, `USER`. `CheckAccess(ctx, user, code)`: SUPER_ADMIN passes; an ADMIN needs an
  active grant of the code (`admin_permissions`); every other role never passes (user routes use `RequireAuth`
  and ownership). A database error is a 503, never "denied". `RequirePermission(code)` is its middleware.
- The admin routes (`routes_access.go`): reading the codes and a user's grants needs a code; granting,
  revoking and setting a role are SUPER_ADMIN only (an ADMIN who could grant could grant himself). Leaving
  ADMIN deactivates every grant; the last active SUPER_ADMIN never loses the role (409). Grants, revokes, role
  changes and the first-super-admin command take the same advisory lock (`access.SuperAdminLockNS`), and the
  writes re-read the acting user under it: one demoted since `RequireRoles` passed is refused (403).
- **permgen** (`go run ./cmd/tools/permgen` or `./ops permgen`, then `./ops migrate`) writes
  `migrations/repeatable/permissions_seed.sql` and `internal/modules/access/permission_code_gen.go`:

| Rule | Example |
|---|---|
| Only a struct that embeds `bun.BaseModel` gets codes: `<STRUCT>_CREATE/READ/UPDATE/DELETE` | `AdminPermission` -> `ADMIN_PERMISSION_READ`; `AuditModel` none |
| Acronyms make one word | `HTTPClient` -> `HTTP_CLIENT`; `UserV2Token` -> `USER_V2_TOKEN` |
| `// @no-permissions` in the struct's doc | `UserSession` gets none |
| `// @permission: CODE [description]` (or `//@permission:`) on the struct or a field | `// @permission: REPORT_EXPORT Export the report` |
| A grouped `type ( ... )`: a spec's own doc wins, else the group's | |
| A code is `^[A-Z][A-Z0-9_]{0,99}$`; anything else is an error naming file and line | `X'Y` is refused |
| It scans `internal/models` and every folder below `internal/modules` | |

  The seed inserts only the missing codes (`WHERE NOT EXISTS ... ORDER BY v.ord ON CONFLICT DO NOTHING`): a
  repeat run changes nothing, not even the id sequence; a removed code stays in the table. A permission
  check passes a generated `access.Perm*` constant (`tests/access/permission_codes_guard_test.go` refuses a
  literal, a conversion, a parameter and a code missing from the seed).

**The first super admin**: `./ops create-super-admin` (dev) or `./ops server-create-super-admin` (the server,
in a one-off container of the image) runs `app -mode=create-super-admin`. It needs only PostgreSQL, works only
while the database has no super admin (an inactive or deleted one counts), asks at the terminal for the login
and the password twice (not echoed; never on the command line, in the environment or a log line), checks them
with registration's own rules and creates the user through `auth.CreateUser` under the super-admin lock. Every
outcome is one log line (the user id, or a refusal class with a fixed text). More admins are made by a super
admin through `PUT /api/v1/admin/users/{id}/role`.

**The request id** (`middleware.RequestID`, first in the chain): a valid incoming `X-Request-ID` (8 to 64
characters of letters, digits, `_` and `-`) is kept, any other value is replaced by a new random id; it is on
every response (CORS exposes it) and in the request log line, the error handler's line and the error alert.
The error handler logs the route PATTERN and the masked error text (`utils.MaskErrorText`), never the raw URL
or the unmasked error; the request log never carries the query string.

## 16. The WebSocket module

`internal/modules/ws` (optional, needs auth, never imports access) is **OFF unless `WS_ENABLED=true`**: its
files ship, but no route is mounted and nothing runs. One env line turns it on; MODULARITY.md removes it.
Pushes are **best-effort**: no acks, no replay after a reconnect (a project that needs them builds them on top).

**Authentication at the upgrade** (`GET /api/v1/ws`), with exactly ONE of:

- the access token in the subprotocol list: the client offers `app.v1` and `bearer.<access token>`
  (`new WebSocket(url, ["app.v1", "bearer." + token])`); the server selects only `app.v1`, so the token is
  never echoed back;
- a one-time ticket: `POST /api/v1/ws/ticket` (with the access token) answers `{ticket, expires_in: 30}`;
  the client opens `GET /api/v1/ws?ticket=...` within 30 s. Single use; only its SHA-256 is stored, through
  the cache (Redis, or the per-process memory store without it: then a ticket works only on the process that
  issued it). A ticket is consumed before its session is checked: an upgrade answered 503 still used it up
  (the client asks for a new one).

An access token is never read from the URL; the request log writes the path only. The token is checked by
`auth.Guard.Authenticate`, the function `RequireAuth` uses (a revoked session is refused). Before the upgrade
every refusal is an HTTP answer: 400 for an ambiguous offer, 401 for a proven bad credential, 403 for a
browser origin that is not allowed, 503 for a database or cache failure or a shutdown.

**Origins**: the same origin (the Origin host equals the request's Host, which Caddy keeps) and the patterns of
`WS_ORIGIN_PATTERNS` (exact hosts or `*.`-prefixed hosts; validation refuses `*example.com`, which would also
match `evilexample.com`). A client without an Origin header (a mobile app) is allowed.

**Messages** are JSON text envelopes `{"type", "id", "payload"}`. A project registers its types once, at start:

```go
c.Ws.Registry.Register("chat.send", func(ctx context.Context, s *ws.Session, env ws.Envelope) error {
	// validate env.Payload like a request DTO; s.UserID() is the authenticated user
	return s.Send(ws.Envelope{Type: "chat.sent", ID: env.ID})
})
// elsewhere, after a commit: c.Ws.Hub.SendToUser(ctx, userID, env) or c.Ws.Hub.Broadcast(ctx, env)
```

A handler runs on the connection's reader within 10 s: keep it short (longer work is an asynq task). Its
AppError becomes an `error` envelope with its code; any other error or a panic an `INTERNAL_ERROR` envelope
(logged); an unknown type `UNKNOWN_TYPE`. None of them closes the connection. A malformed envelope does
(1007), and so does a binary message (1003).

**Limits** (`WS_*`, defaults in `env/.env.example`): a message at most `WS_MAX_MESSAGE_BYTES` (64 KiB) in
both directions. The library stops reading at the limit and closes with 1009; it never allocates from a
frame's declared length. A ping every 25 s; a peer silent for 60 s is dropped (`WS_READ_TIMEOUT_SECONDS` must
exceed the ping interval by more than 10 s: a handler may run 10 s without reading a pong). A write must
finish within 10 s.
Each connection has a send queue of 64 messages: when it is full the connection closes with 1008, so a send
never blocks and never grows memory. Each user may hold 5 connections per process; a sixth closes the oldest
with 4003 (a connection already closing does not count). Every count is **per process**: N processes allow N
times it. Nothing is preallocated per
connection: an idle one costs a few tens of KiB (`TestWSMemory_IdleConnectionsUnderBound`).

**Close codes** (`ws.CloseCode`):

| Code | Meaning | Client action |
|---|---|---|
| 1001 | server shutdown | reconnect |
| 1003 | binary message | fix the client |
| 1007 | malformed envelope | fix the client |
| 1008 | slow client (send queue full) | reconnect, read faster |
| 1009 | message over the limit | fix the client |
| 1011 | server error on a live connection | reconnect |
| 4001 | access token expired, or session proven revoked / expired / user inactive | reconnect with a fresh token or ticket |
| 4003 | replaced by a newer connection of the same user | do not reconnect automatically |

**4001 and 4003 only on a proven fact.** A database, cache or Redis error is a 503 before the upgrade and
never closes a live connection (`AGENTS.md`).

**Session lifetime**: a connection closes with 4001 when its access token expires (a ticket carries the expiry
of the token that asked for it). It also closes at once when its session is revoked, through the auth
revocation hooks (section 15). A periodic **re-check** (`WS_SESSION_RECHECK_SECONDS`) closes what a lost
message missed, in batched queries (at most 5,000 session ids each): a revoked or expired session, or an
inactive user. A database error there closes nothing.

**The hub**: a send delivers to this process's connections first, then publishes to the other processes on
the PubSub channel `ws:hub:<REDIS_DB>` (Redis pub/sub ignores the database: the number in the name separates
deployments that share a Redis server). With the redis module there is ONE subscription per process,
reconnecting with a 100 ms to 5 s backoff. A Redis outage never closes a connection and never blocks a local
send. A failed publish opens a circuit: later publishes skip Redis at once (their messages are lost) and one
probe per second tries again; the first success closes the circuit. Each transition is logged once. A lost kick
is caught by the re-check, which drops a revoked session as well as an expired one or an inactive user.
Without Redis the hub is in-process only.

**Shutdown**: `http.Server.Shutdown` does not track hijacked connections, so the hub (`internal/app/ws_runner.go`,
beside the HTTP server) closes every connection with 1001 and waits for their goroutines, at most 5 s plus a
3 s bound for the dropped ones. Each connection owns exactly three goroutines (reader, writer, pinger), joined
by `serve` (the goroutine guard lists them).

**Every close is bounded.** The library's close handshake reads the rest of a partial frame with no deadline
of its own, so a client that stalls mid-frame could hold its connection for ever. The handler keeps the
hijacked `net.Conn` (`connCapture`, which records it and sets nothing at the hijack). A close gives it a hard
deadline (`CloseHandshakeBound`, 10 s); a drop (a dead peer, the end of shutdown) sets a deadline in the past,
which ends every blocked read and write at once.

**Deadlines**: Go clears the HTTP server's read and write deadlines when the connection is hijacked
(`net/http` `hijackLocked`), so a WebSocket outlives `HTTP_WRITE_TIMEOUT_SECONDS`;
`TestWSDeadlines_OutlivesServerTimeouts` pins it. The proxy has its own `handle /api/v1/ws` block with
`stream_close_delay 35m`: a `caddy reload` keeps the old streams until their own token expiry ends them
(docker/proxy/Caddyfile explains each number).

**Not in the module**: product message types, delivery guarantees, inbound message rate limits (beyond the
size limit).

## 17. Migrations and the freeze

**Two phases, one marker.** The phase is ONE committed file, `migrations/migrations.sum`; nothing else
switches it.

- **Before the freeze** (no sum): `migrations/` holds only the init pair and `repeatable/permissions_seed.sql`
  (the access module's; optional). `TestMigrationsGuard_Tree` refuses anything else ("pre-production: change
  the init file"). Schema changes go into the init file in final form; the dev database gets the matching
  `ALTER` by hand.
- **The freeze** is one command on the first-install day, before the first server's first `migrator up`:
  `go run ./cmd/tools/migsum freeze`, commit, push the image, `./ops server-update`. It writes the sum
  (`<sha256>  <file>`, one line per top-level `.sql` file, sorted; `cd migrations && sha256sum -c
  migrations.sum` checks it by hand). It refuses when a sum exists or the tree fails the phase-1 check.
- **After the freeze** every schema change is a new numbered pair; a listed file is never edited again (a fix
  is a new file). `go run ./cmd/tools/migsum add` pins the new files when they are final: it appends their
  lines and never changes a line; it refuses (naming the files) when a listed file changed or is missing, a
  new file sorts before the last listed line, or a rule below fails. A second run adds nothing.

**Rules for a numbered file** (checked by `migsum`; the init pair is exempt):

- Transactional by default: `./ops create-migration <name>` writes `<timestamp>_<name>.tx.up.sql` / `.tx.down.sql`
  (bun runs a `.tx.` file in one transaction). Names are `<YYYYMMDDHHMMSS>_<a-z0-9_>`, exactly 14 digits.
- `SET LOCAL lock_timeout = '5s'` first (a non-transactional file: `SET lock_timeout = '5s'`), never 0.
- Idempotent up and down: `IF [NOT] EXISTS` on every `CREATE TABLE / INDEX`, `ADD COLUMN`, `DROP ...`; an
  `ADD CONSTRAINT` follows a `DROP CONSTRAINT IF EXISTS` of the same name.
- `CREATE INDEX CONCURRENTLY` alone in a non-transactional pair, one statement per `--bun:split` chunk:
  `SET lock_timeout` / split / `DROP INDEX CONCURRENTLY IF EXISTS x` / split / `CREATE INDEX CONCURRENTLY IF
  NOT EXISTS x ...` (the drop first: a failed build leaves an INVALID index `IF NOT EXISTS` would skip).
- Big tables: expand / contract, never a table rewrite under a lock.

**The migrator** (`internal/tools/migrator`, the one code path of `cmd/migrator` and the test template):

- One at a time: `up`, `down` and `status` hold a session advisory lock (class `migrator.LockNS`, key 0) on a
  dedicated connection; a second migrator fails at once ("another migrator is running on database X"). The
  lock dies with its session.
- A migration is recorded only after it succeeded; `lock_timeout` is reset around every file.
- After the freeze, in every environment, an edited or missing listed file, an unlisted file sorting before
  the last line, a shared timestamp or a broken rule is refused and nothing runs. A production-like migrator
  refuses ANY unlisted file; a dev-like one applies an unlisted newer file with `WARNING: <file>: not pinned
  yet`.
- The dev loop after the freeze: `./ops create-migration <name>` -> edit -> `./ops migrate` (the WARNING) -> to
  change an applied file, `./ops migrate-down` first, then edit and migrate again -> when final, `migsum add`
  -> commit the files and the sum together. Two lanes: the second to land takes `origin/main`'s sum, renames
  its pair newer, runs `migsum add` (and migrate-down / migrate on its dev database if it had applied it).
- `down` rolls back the last group (the files of one `up`), lists them before the typed database name, and
  refuses while an applied migration without a file sits in the last group or above.
- **The repeatable permissions seed** is applied by every `up` after the numbered files, in its own
  transaction; it is never recorded in `bun_migrations` and never pinned by the sum. Nobody runs it by hand.

