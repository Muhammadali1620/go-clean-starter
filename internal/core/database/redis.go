package database

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// NewRedisOptions returns the options of the application's Redis client. ContextTimeoutEnabled
// makes a caller's context deadline bound the call (go-redis ignores it otherwise); a context
// without a deadline still gets the client's ReadTimeout. tlsConfig nil means a plain connection
// (config.RedisConfig.TLSConfig).
func NewRedisOptions(addr, password string, db int, tlsConfig *tls.Config) *redis.Options {
	return &redis.Options{
		Addr:                  addr,
		Password:              password,
		DB:                    db,
		ContextTimeoutEnabled: true,
		TLSConfig:             tlsConfig,
	}
}

// redisPingTimeout bounds the start-up ping.
const redisPingTimeout = 5 * time.Second

// NewRedisClient connects to Redis and pings it once; an unreachable server is an error.
func NewRedisClient(addr, password string, db int, tlsConfig *tls.Config) (*redis.Client, error) {
	rdb := redis.NewClient(NewRedisOptions(addr, password, db, tlsConfig))
	ctx, cancel := context.WithTimeout(context.Background(), redisPingTimeout)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		closeErr := rdb.Close()
		return nil, fmt.Errorf("failed to connect to redis: %w", errors.Join(err, closeErr))
	}
	return rdb, nil
}
