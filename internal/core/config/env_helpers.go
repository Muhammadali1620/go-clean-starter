package config

import (
	"os"
	"strconv"
	"strings"
)

// InvalidIntSetting is what an integer setting holds when its value is not an integer. It is
// below every accepted range, so validation refuses it by the variable's name (never silently
// falling back to the default).
const InvalidIntSetting = -1

// GetEnv returns the environment variable, or fallback when it is unset.
func GetEnv(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}

// getEnvNonEmpty reads a string setting whose empty value means the default: unset or blank
// (after trimming) is fallback, anything else is the trimmed value.
func getEnvNonEmpty(name, fallback string) string {
	if v := strings.TrimSpace(GetEnv(name, "")); v != "" {
		return v
	}
	return fallback
}

// getEnvAsStrictInt reads an integer setting: unset or empty is fallback, an integer is itself,
// anything else is InvalidIntSetting.
func getEnvAsStrictInt(name string, fallback int) int {
	return ParseStrictIntSetting(GetEnv(name, ""), fallback)
}

// ParseStrictIntSetting is the parsing rule of the integer settings, exported for its tests.
func ParseStrictIntSetting(raw string, fallback int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return InvalidIntSetting
	}
	return value
}

// ParseEnvFlag reads an opt-in boolean (trimmed, any case): "true" or "1" is on; "false", "0" or
// empty is off. Anything else ("yes", "on", a typo) is off and not ok: Load records the variable
// and ValidateFlags fails by its name instead of silently reading it as off.
func ParseEnvFlag(value string) (on, ok bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "1":
		return true, true
	case "false", "0", "":
		return false, true
	}
	return false, false
}

// getEnvAsFlag reads a boolean variable with ParseEnvFlag; a malformed value is off and its name
// is appended to invalid.
func getEnvAsFlag(name string, invalid *[]string) bool {
	on, ok := ParseEnvFlag(GetEnv(name, ""))
	if !ok {
		*invalid = append(*invalid, name)
	}
	return on
}

// SplitList splits a comma-separated value, trimming blanks and dropping empty items, so
// "a, b,," is the two items a and b. Shared by the configuration and the query-string helpers.
func SplitList(raw string) []string {
	var items []string
	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}
