package middleware

import (
	"context"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
)

// healthPingTimeout bounds the database ping of /health.
const healthPingTimeout = 3 * time.Second

// Pinger is the database handle /health pings.
type Pinger interface {
	PingContext(ctx context.Context) error
}

// HealthStatus is the body of /health.
type HealthStatus struct {
	Status   string `json:"status" example:"OK"`
	Database string `json:"database" example:"OK"`
}

// The health values.
const (
	healthOK   = "OK"
	healthDown = "DOWN"
)

// HealthHandler answers /health: 200 when the database answers a ping within 3 s, 503 when it
// does not. It never reports the environment or anything else about the deployment.
//
//	@Summary		Health check
//	@Description	Reports whether the process and its database are up. 503 when the database does not answer within 3 seconds.
//	@Tags			System
//	@Produce		json
//	@Success		200	{object}	HealthStatus
//	@Failure		503	{object}	HealthStatus
//	@Router			/health [get]
func HealthHandler(db Pinger) echo.HandlerFunc {
	return func(c echo.Context) error {
		ctx, cancel := context.WithTimeout(c.Request().Context(), healthPingTimeout)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			return c.JSON(http.StatusServiceUnavailable, HealthStatus{Status: healthOK, Database: healthDown})
		}
		return c.JSON(http.StatusOK, HealthStatus{Status: healthOK, Database: healthOK})
	}
}
