package auth

import "time"

// MeResponse is the authenticated user as the API shows it. Times are UTC (RFC3339 with Z).
type MeResponse struct {
	ID        int64     `json:"id" example:"42"`
	Login     LoginID   `json:"login" example:"+998901234567"`
	Role      Role      `json:"role" example:"USER"`
	IsActive  bool      `json:"is_active" example:"true"`
	CreatedAt time.Time `json:"created_at" example:"2026-01-01T12:00:00Z"`
}

// CredentialsRequest is the body of register and login. The login's format is checked by
// ParseLoginID (one place); the tags bound the raw input. The password is 8 characters to 72 bytes
// with a letter and a digit (utils.ValidatePassword) on register; login takes any value up to the
// bound.
type CredentialsRequest struct {
	Login    string `json:"login" validate:"required,max=254" example:"+998901234567"`
	Password string `json:"password" validate:"required,max=72" example:"s3cret-pass"`
}

// RefreshRequest is the body of a refresh.
type RefreshRequest struct {
	RefreshToken string `json:"refresh_token" validate:"required,max=4096" example:"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9..."`
}

// ChangePasswordRequest is the body of a password change.
type ChangePasswordRequest struct {
	OldPassword string `json:"old_password" validate:"required,max=72" example:"s3cret-pass"`
	NewPassword string `json:"new_password" validate:"required,max=72" example:"n3w-secret-pass"`
}

// UserResponse is a user in an auth answer.
type UserResponse struct {
	ID    int64   `json:"id" example:"42"`
	Login LoginID `json:"login" example:"+998901234567"`
	Role  Role    `json:"role" example:"USER"`
}

// TokenPair is an access and a refresh token with their expiry times (UTC).
type TokenPair struct {
	AccessToken      string    `json:"access_token" example:"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9..."`
	AccessExpiresAt  time.Time `json:"access_expires_at" example:"2026-01-01T12:30:00Z"`
	RefreshToken     string    `json:"refresh_token" example:"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9..."`
	RefreshExpiresAt time.Time `json:"refresh_expires_at" example:"2026-01-31T12:00:00Z"`
}

// AuthResponse is a user with a fresh token pair (register, login).
type AuthResponse struct {
	User   UserResponse `json:"user"`
	Tokens TokenPair    `json:"tokens"`
}

func newAuthResponse(r *AuthResult) AuthResponse {
	return AuthResponse{User: UserResponse{ID: r.User.ID, Login: r.User.Login, Role: r.User.Role}, Tokens: r.Tokens}
}
