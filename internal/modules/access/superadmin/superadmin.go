// Package superadmin is the first-super-admin command: `app -mode=create-super-admin`, wrapped by
// `./ops create-super-admin` (the dev database) and `./ops server-create-super-admin` (the server). It
// asks at the terminal for the login and the password twice (not echoed), checks them with
// registration's own rules (the request DTO's tags, auth.ParseLoginID, utils.ValidatePassword), and
// creates the FIRST SUPER_ADMIN through auth.CreateUser, only while no super admin exists. The password
// never goes on a command line, in an environment variable, in a log line or in the output. Every
// outcome is one log line: success names the user id only; a refusal names its class and a fixed
// text, never an input value. It belongs to the access module and is removed with it.
package superadmin

import (
	"context"
	"errors"
	"log"
	"os"

	"github.com/uptrace/bun"

	"new_project/internal/core/clock"
	"new_project/internal/core/database"
	"new_project/internal/core/server"
	"new_project/internal/core/utils"
	"new_project/internal/models"
	"new_project/internal/modules/access"
	"new_project/internal/modules/auth"
)

// Refusal is the reason class of a refused run; it never carries an input value.
type Refusal string

// The refusal classes.
const (
	RefusalNotATerminal        Refusal = "not_a_terminal"
	RefusalDatabaseUnavailable Refusal = "database_unavailable"
	RefusalSuperAdminExists    Refusal = "super_admin_exists"
	RefusalLoginInUse          Refusal = "login_in_use"
	RefusalInvalidLogin        Refusal = "invalid_login"
	RefusalInvalidPassword     Refusal = "invalid_password"
	RefusalPasswordMismatch    Refusal = "password_mismatch"
	RefusalCancelled           Refusal = "cancelled"
	RefusalInternal            Refusal = "internal"
)

// The prompts and texts.
const (
	headerText      = "Create the first super admin of this database."
	promptLogin     = "Login (a phone number like +998901234567): "
	promptPass      = "Password (not shown): "
	promptPass2     = "Password again (not shown): "
	nextStepText    = "Log in with this login and password."
	notTTYText      = "run it at a terminal: ./ops create-super-admin or ./ops server-create-super-admin"
	mismatchText    = "the two passwords differ"
	cancelledText   = "cancelled at the prompt: nothing was written"
	existsText      = "a super admin already exists: more admins are made by a super admin (PUT /api/v1/admin/users/{id}/role)"
	loginInUseText  = "this login is registered already: use another login (once a super admin exists, that account can be promoted)"
	unavailableText = "cannot reach the database: nothing was written"
	unmigratedText  = "the database has no users table: run the migrations first (./ops migrate or ./ops server-migrate)"
	internalText    = "unexpected error: nothing was written"
)

// The placeholders of the field-by-field tag check: valid values that never reach the database.
const (
	placeholderLogin    = "+10000000000"
	placeholderPassword = "placeholder-1"
)

// Error is a refusal: its class and a fixed message without any input value.
type Error struct {
	Class   Refusal
	Message string
	Err     error // the cause, never shown (a driver message can hold the login)
}

func (e *Error) Error() string { return string(e.Class) + ": " + e.Message }
func (e *Error) Unwrap() error { return e.Err }

func refusal(class Refusal, message string, err error) *Error {
	return &Error{Class: class, Message: message, Err: err}
}

// Main runs the command on the process's terminal (prompts to stderr) against db and returns nil when
// it created the super admin, else the refusal.
func Main(ctx context.Context, db *bun.DB, stdin *os.File, stderr *os.File, logger *log.Logger) error {
	t, err := NewTerminal(stdin, stderr)
	if err != nil {
		return refuse(logger, refusal(RefusalNotATerminal, notTTYText, err))
	}
	return Run(ctx, db, t, logger)
}

// Run checks the database, asks the questions on t and creates the first super admin. A database that
// cannot be reached, or that has a super admin, is refused before any prompt.
func Run(ctx context.Context, db *bun.DB, t Terminal, logger *log.Logger) error {
	repo := access.NewRepository(db)
	exists, err := repo.AnySuperAdmin(ctx)
	if err != nil {
		if state, _, ok := database.ConstraintOf(err); ok && state == database.SQLStateUndefinedTable {
			return refuse(logger, refusal(RefusalDatabaseUnavailable, unmigratedText, err))
		}
		return refuse(logger, refusal(RefusalDatabaseUnavailable, unavailableText, err))
	}
	if exists {
		return refuse(logger, refusal(RefusalSuperAdminExists, existsText, nil))
	}

	if err := t.Say(headerText); err != nil {
		return refuse(logger, refusal(RefusalCancelled, cancelledText, err))
	}
	rawLogin, err := t.ReadLine(promptLogin)
	if err != nil {
		return refuse(logger, readRefusal(err, RefusalInvalidLogin))
	}
	password, err := t.ReadSecret(promptPass)
	if err != nil {
		return refuse(logger, readRefusal(err, RefusalInvalidPassword))
	}
	again, err := t.ReadSecret(promptPass2)
	if err != nil {
		return refuse(logger, readRefusal(err, RefusalInvalidPassword))
	}
	if password != again {
		return refuse(logger, refusal(RefusalPasswordMismatch, mismatchText, nil))
	}

	// Registration's rules: the request DTO's tags (each field checked on its own, the other one a valid
	// placeholder, so the refusal names the right field), then the login's and the password's own checks.
	v := server.NewCustomValidator()
	if err := v.Validate(&auth.CredentialsRequest{Login: rawLogin, Password: placeholderPassword}); err != nil {
		return refuse(logger, refusal(RefusalInvalidLogin, messageOf(err), nil))
	}
	if err := v.Validate(&auth.CredentialsRequest{Login: placeholderLogin, Password: password}); err != nil {
		return refuse(logger, refusal(RefusalInvalidPassword, messageOf(err), nil))
	}
	login, err := auth.ParseLoginID(rawLogin)
	if err != nil {
		return refuse(logger, refusal(RefusalInvalidLogin, messageOf(err), nil))
	}
	if err := utils.ValidatePassword(password); err != nil {
		return refuse(logger, refusal(RefusalInvalidPassword, messageOf(err), nil))
	}
	hash, err := utils.HashPassword(password)
	if err != nil {
		return refuse(logger, refusal(RefusalInvalidPassword, messageOf(err), nil))
	}

	id, err := create(ctx, db, repo, login, hash)
	if err != nil {
		return refuse(logger, err)
	}
	logger.Printf("super admin created: user id %d", id)
	if err := t.Say(nextStepText); err != nil {
		logger.Printf("create-super-admin: the closing line could not be written: %T", err)
	}
	return nil
}

// create inserts the super admin in one transaction under the super-admin lock, after checking again
// that none exists (inactive and deleted ones count too).
func create(ctx context.Context, db *bun.DB, repo access.Repository, login auth.LoginID, hash string) (int64, error) {
	var id int64
	err := database.NewBunTransactor(db).RunInTx(ctx, func(ctx context.Context) error {
		if err := repo.LockSuperAdmins(ctx); err != nil {
			return err
		}
		exists, err := repo.AnySuperAdmin(ctx)
		if err != nil {
			return err
		}
		if exists {
			return refusal(RefusalSuperAdminExists, existsText, nil)
		}
		user, err := auth.CreateUser(ctx, auth.NewUserRepository(db), clock.NowUTC(), login, hash, auth.RoleSuperAdmin)
		if err != nil {
			return err
		}
		id = user.ID
		return nil
	})
	if err == nil {
		return id, nil
	}
	var r *Error
	if errors.As(err, &r) {
		return 0, r
	}
	var appErr *models.AppError
	if errors.As(err, &appErr) && appErr.Code == models.ErrCodeLoginUnavailable {
		return 0, refusal(RefusalLoginInUse, loginInUseText, nil)
	}
	return 0, refusal(RefusalInternal, internalText, err)
}

// readRefusal maps a failed prompt: an over-long answer is the field's own refusal; anything else (no
// answer, a broken terminal) is a cancel.
func readRefusal(err error, class Refusal) error {
	if errors.Is(err, ErrAnswerTooLong) {
		return refusal(class, ErrAnswerTooLong.Error(), nil)
	}
	return refusal(RefusalCancelled, cancelledText, err)
}

// messageOf keeps a validation message (it names the field and the rule, never the value).
func messageOf(err error) string {
	var appErr *models.AppError
	if errors.As(err, &appErr) {
		return appErr.Message
	}
	return "the answer is not valid"
}

// refuse logs the one refusal line and returns the refusal. Only an *Error's class and fixed message
// are printed; any other error is internal and shows no text.
func refuse(logger *log.Logger, err error) error {
	var r *Error
	if !errors.As(err, &r) {
		r = refusal(RefusalInternal, internalText, err)
	}
	logger.Printf("create-super-admin refused (%s): %s", r.Class, r.Message)
	return r
}
