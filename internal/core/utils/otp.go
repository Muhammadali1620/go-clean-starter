package utils

import (
	"crypto/rand"
	"fmt"
	"math/big"
)

// otpDigits is the length of a one-time code.
const otpDigits = 6

var otpSpace = big.NewInt(1_000_000) // 10^otpDigits

// GenerateSecureCode returns a random 6-digit one-time code, or fixedCode when it is not empty.
// The caller decides whether a fixed code is allowed and must refuse one in a production-like
// environment (a project that adds a fixed-code setting validates it in internal/core/config);
// this function never looks at the environment.
func GenerateSecureCode(fixedCode string) (string, error) {
	if fixedCode != "" {
		return fixedCode, nil
	}
	n, err := rand.Int(rand.Reader, otpSpace)
	if err != nil {
		return "", fmt.Errorf("generate one-time code: %w", err)
	}
	return fmt.Sprintf("%0*d", otpDigits, n.Int64()), nil
}
