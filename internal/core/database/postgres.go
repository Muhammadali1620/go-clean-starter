package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"new_project/internal/core/config"
)

// Connection retry: the database container may still be starting.
const (
	pingAttempts = 15
	pingTimeout  = 2 * time.Second
	pingBackoff  = 2 * time.Second
)

// ErrSessionNotUTC is returned when the database session time zone is not UTC. Every run mode
// and the migrator refuse to start on it.
var ErrSessionNotUTC = errors.New("the database session time zone must be UTC (set the database or role TimeZone to UTC)")

// NewPostgresDB opens the connection pool, waits for the server (bounded retries), and refuses
// a session whose time zone is not UTC. The connection does not force a zone: the server, database
// or role must be configured for UTC (the compose files set it), and a misconfigured one is
// refused here instead of being silently overridden.
func NewPostgresDB(cfg config.DatabaseConfig) (*bun.DB, error) {
	sqldb := sql.OpenDB(pgdriver.NewConnector(connectorOptions(cfg)...))
	sqldb.SetMaxOpenConns(cfg.MaxOpenConns)
	sqldb.SetMaxIdleConns(cfg.MaxIdleConns)
	sqldb.SetConnMaxLifetime(time.Duration(cfg.ConnMaxLifetimeMinutes) * time.Minute)
	sqldb.SetConnMaxIdleTime(time.Duration(cfg.ConnMaxIdleTimeMinutes) * time.Minute)

	db := bun.NewDB(sqldb, pgdialect.New())
	if hook := NewSQLLogHook(cfg.SQLLog); hook != nil {
		db.AddQueryHook(hook)
	}

	if err := pingWithRetry(db); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	if err := CheckSessionUTC(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func pingWithRetry(db *bun.DB) error {
	var err error
	for attempt := 1; attempt <= pingAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
		err = db.PingContext(ctx)
		cancel()
		if err == nil {
			return nil
		}
		if attempt == pingAttempts {
			break
		}
		log.Printf("waiting for PostgreSQL (attempt %d/%d)", attempt, pingAttempts)
		time.Sleep(pingBackoff)
	}
	return fmt.Errorf("failed to connect to postgres after %d attempts: %w", pingAttempts, err)
}

// DSN builds the connection URL with the user and password escaped as userinfo.
func DSN(cfg config.DatabaseConfig) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(cfg.User, cfg.Password),
		Host:     net.JoinHostPort(cfg.Host, cfg.Port),
		Path:     "/" + cfg.Name,
		RawQuery: url.Values{"sslmode": []string{cfg.SSLMode}}.Encode(),
	}
	return u.String()
}

// connectorOptions sets the driver timeouts and the default statement_timeout when configured
// (0 means none, for the migrator).
func connectorOptions(cfg config.DatabaseConfig) []pgdriver.Option {
	seconds := func(value, fallback int) time.Duration {
		if value <= 0 {
			value = fallback
		}
		return time.Duration(value) * time.Second
	}
	opts := []pgdriver.Option{
		pgdriver.WithDSN(DSN(cfg)),
		pgdriver.WithDialTimeout(seconds(cfg.DialTimeoutSeconds, config.DefaultDBDialTimeoutSeconds)),
		pgdriver.WithReadTimeout(seconds(cfg.ReadTimeoutSeconds, config.DefaultDBReadTimeoutSeconds)),
		pgdriver.WithWriteTimeout(seconds(cfg.WriteTimeoutSeconds, config.DefaultDBWriteTimeoutSeconds)),
	}
	if cfg.StatementTimeoutSeconds > 0 {
		opts = append(opts, pgdriver.WithConnParams(map[string]interface{}{
			"statement_timeout": strconv.Itoa(cfg.StatementTimeoutSeconds * 1000),
		}))
	}
	return opts
}

// CheckSessionUTC refuses a session whose time zone is not UTC. The error names UTC, never the
// zone it found.
func CheckSessionUTC(ctx context.Context, db bun.IDB) error {
	var zone string
	if err := db.QueryRowContext(ctx, "SHOW TimeZone").Scan(&zone); err != nil {
		return fmt.Errorf("failed to read the database session time zone: %w", err)
	}
	if zone != "UTC" && zone != "Etc/UTC" {
		return ErrSessionNotUTC
	}
	return nil
}
