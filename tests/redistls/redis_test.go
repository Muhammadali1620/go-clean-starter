package redistls_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"new_project/internal/core/database"
)

// The application's go-redis client connects over TLS and refuses a certificate it cannot verify.
func TestRedisTLS_GoRedis(t *testing.T) {
	t.Parallel()
	for _, tc := range tlsCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			rdb, err := database.NewRedisClient(tc.redis.Addr(), tc.redis.Password, tc.redis.DB, tc.redis.TLSConfig())
			tc.check(t, err)
			if err != nil {
				return
			}
			require.NoError(t, rdb.Set(context.Background(), "k", "v", 0).Err())
			require.NoError(t, rdb.Close())
		})
	}
}
