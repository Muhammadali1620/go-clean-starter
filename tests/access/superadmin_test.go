package access_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"new_project/internal/core/utils"
	"new_project/internal/modules/access"
	"new_project/internal/modules/access/superadmin"
	"new_project/internal/modules/auth"
	"new_project/tests/internal/testutil"
)

// The first-super-admin command, driven through a scripted terminal (the real terminal has its own PTY
// tests).

// fakeTerminal answers the prompts in order and records everything shown.
type fakeTerminal struct {
	mu      sync.Mutex
	answers []string
	shown   bytes.Buffer
	asked   int
}

func newTerminal(answers ...string) *fakeTerminal { return &fakeTerminal{answers: answers} }

func (f *fakeTerminal) Say(line string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shown.WriteString(line + "\n")
	return nil
}

func (f *fakeTerminal) next(prompt string, echo bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shown.WriteString(prompt)
	f.asked++
	if len(f.answers) == 0 {
		return "", superadmin.ErrCancelled
	}
	a := f.answers[0]
	f.answers = f.answers[1:]
	if a == "<too-long>" {
		return "", superadmin.ErrAnswerTooLong
	}
	if echo {
		f.shown.WriteString(a)
	}
	f.shown.WriteString("\n")
	return a, nil
}

func (f *fakeTerminal) ReadLine(prompt string) (string, error)   { return f.next(prompt, true) }
func (f *fakeTerminal) ReadSecret(prompt string) (string, error) { return f.next(prompt, false) }

func (f *fakeTerminal) prompts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked
}

func (f *fakeTerminal) output() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.shown.String()
}

// run runs the command on db with answers; it returns the refusal (nil on success), the log and the
// terminal.
func run(t *testing.T, db *bun.DB, answers ...string) (error, string, *fakeTerminal) {
	t.Helper()
	var logs bytes.Buffer
	term := newTerminal(answers...)
	err := superadmin.Run(context.Background(), db, term, log.New(&logs, "", 0))
	return err, logs.String(), term
}

func refusalClass(t *testing.T, err error) superadmin.Refusal {
	t.Helper()
	var r *superadmin.Error
	require.True(t, errors.As(err, &r), "a refusal: %v", err)
	return r.Class
}

func superAdmins(t *testing.T, db *bun.DB) []auth.User {
	t.Helper()
	var users []auth.User
	require.NoError(t, db.NewSelect().Model(&users).WhereAllWithDeleted().Where("u.role = ?", auth.RoleSuperAdmin).Scan(context.Background()))
	return users
}

// The command creates an active SUPER_ADMIN with the normalised login and a bcrypt hash of the typed
// password; the one log line names the user id only.
func TestFirstSuperAdmin_CreatesASuperAdmin(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	err, logs, term := run(t, tdb.DB, "+1 555 000 4242", "first-super-1", "first-super-1")
	require.NoError(t, err, logs)
	users := superAdmins(t, tdb.DB)
	require.Len(t, users, 1)
	assert.Equal(t, auth.LoginID("+15550004242"), users[0].Login)
	assert.True(t, users[0].IsActive)
	assert.True(t, utils.CheckPasswordHash("first-super-1", users[0].PasswordHash))
	assert.Equal(t, "super admin created: user id "+itoa(users[0].ID)+"\n", logs)
	assert.Contains(t, term.output(), "Log in with this login and password.")
}

// A database that has a super admin (an inactive or deleted one too) is refused before any prompt,
// and nothing is written.
func TestFirstSuperAdmin_RefusedWhenASuperAdminExists(t *testing.T) {
	t.Parallel()
	for name, opt := range map[string]func(t *testing.T, db *bun.DB){
		"active": func(t *testing.T, db *bun.DB) { testutil.CreateUser(t, db, auth.RoleSuperAdmin) },
		"inactive": func(t *testing.T, db *bun.DB) {
			testutil.CreateUser(t, db, auth.RoleSuperAdmin, testutil.WithInactive())
		},
		"deleted": func(t *testing.T, db *bun.DB) {
			u := testutil.CreateUser(t, db, auth.RoleSuperAdmin)
			_, err := db.ExecContext(context.Background(), "UPDATE users SET deleted_at = now() WHERE id = ?", u.ID)
			require.NoError(t, err)
		},
	} {
		tdb := testutil.NewTestDB(t)
		opt(t, tdb.DB)
		err, logs, term := run(t, tdb.DB, "+15550004243", "first-super-1", "first-super-1")
		assert.Equal(t, superadmin.RefusalSuperAdminExists, refusalClass(t, err), name)
		assert.Zero(t, term.prompts(), "%s: refused before any prompt", name)
		assert.True(t, strings.HasPrefix(logs, "create-super-admin refused (super_admin_exists): "), logs)
		assert.Len(t, superAdmins(t, tdb.DB), 1, name)
	}
}

// A login that is registered already is refused and never promoted.
func TestFirstSuperAdmin_LoginInUse(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	user := testutil.CreateUser(t, tdb.DB, auth.RoleUser)
	err, _, _ := run(t, tdb.DB, string(user.Login), "first-super-1", "first-super-1")
	assert.Equal(t, superadmin.RefusalLoginInUse, refusalClass(t, err))
	assert.Empty(t, superAdmins(t, tdb.DB))
	var role auth.Role
	require.NoError(t, tdb.DB.NewRaw("SELECT role FROM users WHERE id = ?", user.ID).Scan(context.Background(), &role))
	assert.Equal(t, auth.RoleUser, role, "never promoted")
}

// Invalid input is refused with its class and writes nothing; no refusal or log quotes a typed value.
func TestFirstSuperAdmin_InvalidInputWritesNothing(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	for name, tc := range map[string]struct {
		answers []string
		class   superadmin.Refusal
	}{
		"bad login":         {[]string{"not-a-phone", "first-super-1", "first-super-1"}, superadmin.RefusalInvalidLogin},
		"login too long":    {[]string{"<too-long>"}, superadmin.RefusalInvalidLogin},
		"short password":    {[]string{"+15550004244", "short1", "short1"}, superadmin.RefusalInvalidPassword},
		"password no digit": {[]string{"+15550004244", "no-digits-here", "no-digits-here"}, superadmin.RefusalInvalidPassword},
		"73-byte password":  {[]string{"+15550004244", strings.Repeat("a", 72) + "1", strings.Repeat("a", 72) + "1"}, superadmin.RefusalInvalidPassword},
		"mismatch":          {[]string{"+15550004244", "first-super-1", "first-super-2"}, superadmin.RefusalPasswordMismatch},
		"cancelled":         {[]string{"+15550004244"}, superadmin.RefusalCancelled},
		"password too long": {[]string{"+15550004244", "<too-long>"}, superadmin.RefusalInvalidPassword},
	} {
		err, logs, _ := run(t, tdb.DB, tc.answers...)
		assert.Equal(t, tc.class, refusalClass(t, err), name)
		for _, a := range tc.answers {
			if len(a) > 3 && a != "<too-long>" {
				assert.NotContains(t, logs, a, "%s: no typed value in the log", name)
			}
		}
	}
	assert.Empty(t, superAdmins(t, tdb.DB))
	var n int
	require.NoError(t, tdb.DB.NewRaw("SELECT count(*) FROM users").Scan(context.Background(), &n))
	assert.Zero(t, n)
}

// Two runs at once (different logins): exactly one creates the super admin, the other is refused.
func TestFirstSuperAdmin_ConcurrentRunsCreateOne(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	logins := []string{"+15550004245", "+15550004246"}
	errs := testutil.RunConcurrently(2, func(i int) error {
		return superadmin.Run(context.Background(), tdb.DB, newTerminal(logins[i], "first-super-1", "first-super-1"),
			log.New(&bytes.Buffer{}, "", 0))
	})
	created := 0
	for _, err := range errs {
		if err == nil {
			created++
			continue
		}
		assert.Equal(t, superadmin.RefusalSuperAdminExists, refusalClass(t, err))
	}
	assert.Equal(t, 1, created)
	assert.Len(t, superAdmins(t, tdb.DB), 1)
}

// The check runs again under the super-admin lock: a super admin committed while a run waits for the
// lock refuses that run (the waiter is seen in pg_locks, never a sleep).
func TestFirstSuperAdmin_LockSerialisesTheCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tdb := testutil.NewTestDB(t)
	holder, err := tdb.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = holder.ExecContext(ctx, "SELECT pg_advisory_xact_lock(?, 0)", access.SuperAdminLockNS)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- superadmin.Run(ctx, tdb.DB, newTerminal("+15550004247", "first-super-1", "first-super-1"), log.New(&bytes.Buffer{}, "", 0))
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var waiting int
		require.NoError(t, tdb.DB.NewRaw(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND classid = ?::oid AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
			uint32(access.SuperAdminLockNS)).Scan(ctx, &waiting))
		if waiting > 0 {
			break
		}
		require.True(t, time.Now().Before(deadline), "the run never waited for the lock")
		time.Sleep(10 * time.Millisecond)
	}
	other := testutil.CreateUser(t, holder, auth.RoleSuperAdmin)
	require.NoError(t, holder.Commit())

	select {
	case err := <-done:
		assert.Equal(t, superadmin.RefusalSuperAdminExists, refusalClass(t, err))
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end after the lock was released")
	}
	users := superAdmins(t, tdb.DB)
	require.Len(t, users, 1)
	assert.Equal(t, other.ID, users[0].ID)
}

// The password never appears in the log or on the terminal.
func TestFirstSuperAdmin_PasswordNeverLoggedOrPrinted(t *testing.T) {
	t.Parallel()
	tdb := testutil.NewTestDB(t)
	const secret = "Sa-Probe-Pass-77"
	err, logs, term := run(t, tdb.DB, "+15550004248", secret, secret)
	require.NoError(t, err)
	assert.NotContains(t, logs, secret)
	assert.NotContains(t, term.output(), secret)
	err, logs, term = run(t, testutil.NewTestDB(t).DB, "+15550004249", secret, secret+"x")
	require.Error(t, err)
	assert.NotContains(t, logs, secret)
	assert.NotContains(t, term.output(), secret)
}

// A database that cannot answer, or has no schema, is refused before any prompt.
func TestFirstSuperAdmin_RefusedWithoutADatabase(t *testing.T) {
	t.Parallel()
	nowhere := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithAddr("127.0.0.1:1"), pgdriver.WithInsecure(true),
		pgdriver.WithTimeout(2*time.Second))), pgdialect.New())
	t.Cleanup(func() { assert.NoError(t, nowhere.Close()) })
	err, logs, term := run(t, nowhere, "+15550004250", "first-super-1", "first-super-1")
	assert.Equal(t, superadmin.RefusalDatabaseUnavailable, refusalClass(t, err))
	assert.Zero(t, term.prompts())
	assert.Contains(t, logs, "cannot reach the database")

	empty := testutil.NewEmptyDB(t)
	err, logs, term = run(t, empty.DB, "+15550004251", "first-super-1", "first-super-1")
	assert.Equal(t, superadmin.RefusalDatabaseUnavailable, refusalClass(t, err))
	assert.Zero(t, term.prompts())
	assert.Contains(t, logs, "run the migrations first")
}
