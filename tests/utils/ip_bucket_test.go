package utils_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"new_project/internal/core/utils"
)

// TestClientIPBucket: per-IP limits key IPv4 by the full address and IPv6 by its /64 (one device or
// home router owns a whole /64 and can rotate addresses in it); anything unparsable is used as is.
func TestClientIPBucket(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"185.10.20.30":                  "185.10.20.30",
		"127.0.0.1":                     "127.0.0.1",
		"::ffff:185.10.20.30":           "185.10.20.30",
		"2001:db8:1:2:3:4:5:6":          "2001:db8:1:2::/64",
		"2001:db8:1:2::":                "2001:db8:1:2::/64",
		"2001:DB8:1:2:ffff:ffff:ffff:1": "2001:db8:1:2::/64",
		"fe80::1%eth0":                  "fe80::/64",
		"::1":                           "::/64",
		"not-an-ip":                     "not-an-ip",
		"":                              "",
		"10.0.0.1:8080":                 "10.0.0.1:8080",
	} {
		assert.Equal(t, want, utils.ClientIPBucket(in), "bucket of %q", in)
	}

	same := []string{"2001:db8:aa:bb::1", "2001:db8:aa:bb:ffff::2", "2001:db8:aa:bb:1:2:3:4"}
	for _, ip := range same[1:] {
		assert.Equal(t, utils.ClientIPBucket(same[0]), utils.ClientIPBucket(ip), "one /64 shares a bucket")
	}
	assert.NotEqual(t, utils.ClientIPBucket("2001:db8:aa:bb::1"), utils.ClientIPBucket("2001:db8:aa:bc::1"), "different /64s differ")
	assert.NotEqual(t, utils.ClientIPBucket("10.0.0.1"), utils.ClientIPBucket("10.0.0.2"), "IPv4 addresses are never grouped")
}
