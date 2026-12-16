package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// NewRedisOptions returns the options of the application's Redis client. ContextTimeoutEnabled
// makes a caller's context deadline bound the call (go-redis ignores it otherwise); a context
// without a deadline still gets the client's ReadTimeout.
func NewRedisOptions(addr, password string, db int) *redis.Options {
	return &redis.Options{
		Addr:                  addr,
		Password:              password,
		DB:                    db,
		ContextTimeoutEnabled: true,
	}
}

// redisPingTimeout bounds the start-up ping.
const redisPingTimeout = 5 * time.Second

// NewRedisClient connects to Redis and pings it once; an unreachable server is an error.
func NewRedisClient(addr, password string, db int) (*redis.Client, error) {
	rdb := redis.NewClient(NewRedisOptions(addr, password, db))
	ctx, cancel := context.WithTimeout(context.Background(), redisPingTimeout)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		closeErr := rdb.Close()
		return nil, fmt.Errorf("failed to connect to redis: %w", errors.Join(err, closeErr))
	}
	return rdb, nil
}
