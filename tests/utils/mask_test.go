package utils_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"new_project/internal/core/utils"
)

// TestMaskErrorText: each mask, in order, and the 200-rune cut.
func TestMaskErrorText(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		`Key (phone)=(+998901234567) already exists`:               `Key (…)=(…) already exists`,
		`duplicate key "users_email_key"`:                          `duplicate key …`,
		`user 'Ali Valiyev' not found`:                             `user … not found`,
		"value `secret` refused":                                   `value … refused`,
		`query token=abc123&phone=+998901234567 failed`:            `query token=…&phone=… failed`,
		`GET /api/v1/users/42?token=abc failed`:                    `GET … failed`,
		`user +998 (90) 123-45-67 exists`:                          `user … exists`,
		`phone 90 123 45 67 taken`:                                 `phone … taken`,
		`mail иван@почта.рф bounced`:                               `mail … bounced`,
		`read tcp 172.18.0.5:8080->203.0.113.7:51234: i/o timeout`: `read tcp …:…->…:…: i/o timeout`,
		`Post "https://api.example.com/x?a=1": EOF`:                `Post …: EOF`,
		`open /data/users/ali.json: no such file`:                  `open … no such file`,
		`mail to ali.valiyev@mail.example.org bounced`:             `mail to … bounced`,
		`call +998 90 123-45-67 now`:                               `call … now`,
		`order 123456 of card 4111111111111111`:                    `order … of card …`,
		`dial tcp 10.0.0.5:5432: connect: connection refused`:      `dial tcp …:…: connect: connection refused`,
		`nested ((a b) c) groups`:                                  `nested (…) groups`,
		`pq: canceling statement due to statement timeout (57014)`: `pq: canceling statement due to statement timeout (…)`,
	}
	for in, want := range cases {
		assert.Equal(t, want, utils.MaskErrorText(in), in)
	}
	long := strings.Repeat("é", 300)
	assert.Len(t, []rune(utils.MaskErrorText(long)), 200)
}
