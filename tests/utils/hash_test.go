// Package utils_test runs WITHOUT the harness (no testutil.Main), so HashPassword
// keeps the production bcrypt cost here.
package utils_test

import (
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"new_project/internal/core/utils"
	"new_project/internal/models"
)

// TestPasswordHashCost_ProductionDefault: production hashes use bcrypt.DefaultCost.
// This package never calls UseFastPasswordHashingForTests.
func TestPasswordHashCost_ProductionDefault(t *testing.T) {
	assert.Equal(t, bcrypt.DefaultCost, utils.DefaultPasswordHashCost)
	assert.Equal(t, 10, utils.DefaultPasswordHashCost)
	assert.Equal(t, utils.DefaultPasswordHashCost, utils.PasswordHashCost())

	hash, err := utils.HashPassword("secret123")
	require.NoError(t, err)
	cost, err := bcrypt.Cost([]byte(hash))
	require.NoError(t, err)
	assert.Equal(t, bcrypt.DefaultCost, cost)
}

// TestCheckPasswordHash_72ByteLimit: the compare refuses inputs over 72 bytes, which raw bcrypt
// would accept when their 72-byte prefix matches, and a malformed hash never matches.
func TestCheckPasswordHash_72ByteLimit(t *testing.T) {
	p := strings.Repeat("ab", 36)
	hashBytes, err := bcrypt.GenerateFromPassword([]byte(p), bcrypt.MinCost)
	require.NoError(t, err)
	hash := string(hashBytes)
	require.NoError(t, bcrypt.CompareHashAndPassword(hashBytes, []byte(p+"x")), "premise: raw bcrypt truncates to 72 bytes")

	assert.True(t, utils.CheckPasswordHash(p, hash))
	for _, bad := range []string{p + "x", p + strings.Repeat("x", 100), "wrong-password", ""} {
		assert.False(t, utils.CheckPasswordHash(bad, hash))
	}
	assert.False(t, utils.CheckPasswordHash(p, "not-a-bcrypt-hash"))

	_, err = utils.HashPassword(p + "x")
	var appErr *models.AppError
	require.ErrorAs(t, err, &appErr, "hashing a password over 72 bytes is refused, never truncated")
	assert.Equal(t, models.ErrorTypeValidation, appErr.Type)
}

// TestValidatePassword_Limits pins the password rules: 8 characters (not bytes) at least, 72
// bytes at most, a letter and a digit.
func TestValidatePassword_Limits(t *testing.T) {
	p72 := strings.Repeat("a1", 36)
	assert.NoError(t, utils.ValidatePassword(p72))
	assert.Equal(t, "password must be at most 72 bytes long", appMessage(utils.ValidatePassword(p72+"x")))
	assert.NoError(t, utils.ValidatePassword("абвгдеж1"), "8 characters (15 bytes) pass")
	assert.Equal(t, "password must be at least 8 characters long", appMessage(utils.ValidatePassword("абвгде1")), "7 characters fail")
	assert.Equal(t, "password must contain a letter and a digit", appMessage(utils.ValidatePassword("abcdefgh")))
	assert.Equal(t, "password must contain a letter and a digit", appMessage(utils.ValidatePassword("12345678")))
	assert.False(t, utils.ExceedsPasswordLimit(p72))
	assert.True(t, utils.ExceedsPasswordLimit(p72+"x"))
}

// TestUseFastPasswordHashing_PanicsOutsideTests runs a non-test binary that calls
// UseFastPasswordHashingForTests and requires it to panic.
func TestUseFastPasswordHashing_PanicsOutsideTests(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary")
	}
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	dir := filepath.Join(filepath.Dir(file), "testdata", "fasthashpanic")
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "the program must not exit cleanly: %s", out)
	assert.Contains(t, string(out), "UseFastPasswordHashingForTests called outside a test binary")
}

// appMessage is the client message of an AppError ("" for any other error or nil).
func appMessage(err error) string {
	var appErr *models.AppError
	if errors.As(err, &appErr) {
		return appErr.Message
	}
	return ""
}
