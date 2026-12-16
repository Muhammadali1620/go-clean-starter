package auth

import "time"

// MeResponse is the authenticated user as the API shows it. Times are UTC (RFC3339 with Z).
type MeResponse struct {
	ID        int64     `json:"id" example:"42"`
	Role      Role      `json:"role" example:"USER"`
	IsActive  bool      `json:"is_active" example:"true"`
	CreatedAt time.Time `json:"created_at" example:"2026-01-01T12:00:00Z"`
}
