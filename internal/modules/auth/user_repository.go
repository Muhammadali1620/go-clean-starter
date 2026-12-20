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
	// LiveSessionIDs returns which of ids are live sessions at now: not revoked, not expired, of a
	// user who exists (not soft-deleted) and is active. One query per LiveSessionsChunk ids.
	LiveSessionIDs(ctx context.Context, ids []int64, now time.Time) ([]int64, error)
}

// LiveSessionsChunk bounds the ids of one LiveSessionIDs query: a process with more live sessions
// sends ceil(n / LiveSessionsChunk) queries (a bounded batch, never one query per session).
const LiveSessionsChunk = 5000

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

func (r *userRepository) LiveSessionIDs(ctx context.Context, ids []int64, now time.Time) ([]int64, error) {
	live := make([]int64, 0, len(ids))
	for start := 0; start < len(ids); start += LiveSessionsChunk {
		chunk := ids[start:min(start+LiveSessionsChunk, len(ids))]
		var found []int64
		err := database.IDB(ctx, r.db).NewSelect().
			TableExpr("user_sessions AS us").
			Join("JOIN users AS u ON u.id = us.user_id").
			Column("us.id").
			Where("us.id IN (?)", bun.In(chunk)).
			Where("us.revoked_at IS NULL").
			Where("us.expires_at > ?", now).
			Where("u.deleted_at IS NULL").
			Where("u.is_active").
			Scan(ctx, &found)
		if err != nil {
			return nil, database.MapDBError(err)
		}
		live = append(live, found...)
	}
	return live, nil
}
