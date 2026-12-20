package auth

import (
	"regexp"
	"strings"

	"new_project/internal/models"
)

// LoginID is the identifier a user logs in with. Its format lives in this ONE place: the column, the
// JSON field ("login") and the DTO tags are generic, so a project that logs in by e-mail rewrites
// ParseLoginID (and loginFormatMessage) and nothing else. The default is a phone number in E.164 form.
type LoginID string

// maxLoginBytes bounds the raw input before any work (the DTO tag says the same).
const maxLoginBytes = 254

// e164 is an international phone number: a plus, a non-zero country digit, 8 to 15 digits in all.
var e164 = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

// loginSeparators are the characters a person types inside a phone number; they are dropped.
var loginSeparators = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "")

const loginFormatMessage = "login must be a phone number in international form, like +998901234567"

// ParseLoginID normalises and checks a login: spaces, dashes and brackets are dropped, then the value
// must be E.164. The error names the field.
func ParseLoginID(s string) (LoginID, error) {
	if len(s) > maxLoginBytes {
		return "", models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, loginFormatMessage)
	}
	v := loginSeparators.Replace(strings.TrimSpace(s))
	if !e164.MatchString(v) {
		return "", models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, loginFormatMessage)
	}
	return LoginID(v), nil
}
