package utils

import (
	"unicode"

	"new_project/internal/models"
)

// Password rules of the template. A project tightens them in its own auth flow.
const (
	MinPasswordLen = 8
)

// ValidatePassword checks a new password: at least MinPasswordLen characters, at most
// MaxPasswordBytes bytes, at least one letter and one digit.
func ValidatePassword(password string) error {
	if len([]rune(password)) < MinPasswordLen {
		return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, "password must be at least 8 characters long")
	}
	if ExceedsPasswordLimit(password) {
		return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, "password must be at most 72 bytes long")
	}
	var hasLetter, hasDigit bool
	for _, r := range password {
		switch {
		case unicode.IsLetter(r):
			hasLetter = true
		case unicode.IsDigit(r):
			hasDigit = true
		}
	}
	if !hasLetter || !hasDigit {
		return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, "password must contain a letter and a digit")
	}
	return nil
}
