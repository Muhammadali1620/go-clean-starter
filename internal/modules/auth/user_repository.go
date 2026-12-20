package auth

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"new_project/internal/core/database"
	"new_project/internal/repositories"
)

// UserPasswordColumns is the column list of a password change (UpdateColumns).
var UserPasswordColumns = []string{"password_hash", "updated_at"}

// UserRepository reads and writes users. Writes of an existing user go through UpdateColumns with
// an explicit column list; lock reads use FOR NO KEY UPDATE.
type UserRepository interface {
	repositories.BaseRepository[User]
	// FindByLogin returns the user (not soft-deleted) of a normalised login; no row is NotFound.
	FindByLogin(ctx context.Context, login LoginID) (*User, error)
	// FindBySession returns the user of an access token in ONE query: the user exists (not
	// soft-deleted) and the token's session is theirs, not revoked and not expired at now. No such row
	// is NotFound; the caller checks IsActive.
	FindBySession(ctx context.Context, userID, sessionID int64, now time.Time) (*User, error)
}

type userRepository struct {
	repositories.BaseRepository[User]
	db *bun.DB
}

// NewUserRepository returns the users repository.
//
// @inject
func NewUserRepository(db *bun.DB) UserRepository {
	return &userRepository{BaseRepository: repositories.NewBaseRepository[User](db), db: db}
}

func (r *userRepository) FindByLogin(ctx context.Context, login LoginID) (*User, error) {
	return r.FindOneBy(ctx, "login", string(login))
}

func (r *userRepository) FindBySession(ctx context.Context, userID, sessionID int64, now time.Time) (*User, error) {
	var user User
	err := database.IDB(ctx, r.db).NewSelect().Model(&user).
		Join("JOIN user_sessions AS us ON us.user_id = u.id").
		Where("u.id = ?", userID).
		Where("us.id = ?", sessionID).
		Where("us.revoked_at IS NULL").
		Where("us.expires_at > ?", now).
		Scan(ctx)
	if err != nil {
		return nil, database.MapDBError(err)
	}
	return &user, nil
}
