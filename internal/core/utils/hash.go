package utils

import (
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"new_project/internal/models"
)

// DefaultPasswordHashCost is the bcrypt cost of every production hash.
const DefaultPasswordHashCost = bcrypt.DefaultCost

// MaxPasswordBytes is bcrypt's input limit: it silently ignores every byte after the 72nd, so a
// longer password is refused instead of being truncated.
const MaxPasswordBytes = 72

// passwordHashCost overrides DefaultPasswordHashCost when non-zero; only
// UseFastPasswordHashingForTests sets it.
var passwordHashCost atomic.Int32

// PasswordHashCost returns the bcrypt cost HashPassword uses.
func PasswordHashCost() int {
	if c := passwordHashCost.Load(); c != 0 {
		return int(c)
	}
	return DefaultPasswordHashCost
}

// UseFastPasswordHashingForTests lowers the bcrypt cost to bcrypt.MinCost for the rest of the
// process. It panics outside a test binary, so production never runs with weak hashes. Hashes
// made in fast mode still verify normally (the cost is stored in the hash).
func UseFastPasswordHashingForTests() {
	if !testing.Testing() {
		panic("utils.UseFastPasswordHashingForTests called outside a test binary")
	}
	passwordHashCost.Store(int32(bcrypt.MinCost))
}

// ExceedsPasswordLimit reports whether password is longer than bcrypt can hash in full.
func ExceedsPasswordLimit(password string) bool {
	return len(password) > MaxPasswordBytes
}

// HashPassword returns the bcrypt hash of password. A password over MaxPasswordBytes is a
// validation error, never silently truncated.
func HashPassword(password string) (string, error) {
	if ExceedsPasswordLimit(password) {
		return "", models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, "password is too long")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), PasswordHashCost())
	if err != nil {
		return "", models.NewAppErrorWrap(models.ErrorTypeInternal, models.ErrCodeInternalError, "failed to hash password", err)
	}
	return string(hash), nil
}

// CheckPasswordHash reports whether password matches hash. Every failure (a mismatch, a malformed
// hash, a password over MaxPasswordBytes) is false; the caller answers one uniform error.
func CheckPasswordHash(password, hash string) bool {
	if ExceedsPasswordLimit(password) {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}
