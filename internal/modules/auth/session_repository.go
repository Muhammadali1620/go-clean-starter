package auth

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"new_project/internal/core/database"
	"new_project/internal/models"
)

// SessionRepository stores the sessions. A session is never deleted: it is revoked (revoked_at and
// revoke_reason, both or neither).
type SessionRepository interface {
	// NextID reserves a new session id (the refresh token carries it, and the row stores the token's
	// hash, so the id comes first).
	NextID(ctx context.Context) (int64, error)
	Create(ctx context.Context, s *UserSession) error
	// FindForNoKeyUpdate locks one session (FOR NO KEY UPDATE); no row is NotFound.
	FindForNoKeyUpdate(ctx context.Context, id int64) (*UserSession, error)
	// Rotate writes the new token of a session whose generation is still oldGeneration and which is
	// not revoked (the precondition in the WHERE); it reports whether it wrote.
	Rotate(ctx context.Context, s *UserSession, oldGeneration int) (bool, error)
	// Revoke ends one session that is not revoked yet; it reports whether it ended one.
	Revoke(ctx context.Context, id int64, reason RevokeReason, at time.Time) (bool, error)
	// RevokeAllOfUser ends every live session of a user except keepID (0 keeps none); it returns how
	// many it ended.
	RevokeAllOfUser(ctx context.Context, userID, keepID int64, reason RevokeReason, at time.Time) (int64, error)
}

type sessionRepository struct {
	db *bun.DB
}

// NewSessionRepository returns the sessions repository.
//
// @inject
func NewSessionRepository(db *bun.DB) SessionRepository {
	return &sessionRepository{db: db}
}

func (r *sessionRepository) NextID(ctx context.Context) (int64, error) {
	var id int64
	err := database.IDB(ctx, r.db).NewRaw("SELECT nextval(pg_get_serial_sequence('user_sessions', 'id'))").Scan(ctx, &id)
	if err != nil {
		return 0, database.MapDBError(err)
	}
	return id, nil
}

func (r *sessionRepository) Create(ctx context.Context, s *UserSession) error {
	_, err := database.IDB(ctx, r.db).NewInsert().Model(s).Exec(ctx)
	return database.MapDBError(err)
}

func (r *sessionRepository) FindForNoKeyUpdate(ctx context.Context, id int64) (*UserSession, error) {
	var s UserSession
	err := database.IDB(ctx, r.db).NewSelect().Model(&s).Where("us.id = ?", id).For("NO KEY UPDATE OF us").Scan(ctx)
	if err != nil {
		return nil, database.MapDBError(err)
	}
	return &s, nil
}

func (r *sessionRepository) Rotate(ctx context.Context, s *UserSession, oldGeneration int) (bool, error) {
	res, err := database.IDB(ctx, r.db).NewUpdate().Model(s).
		Column("token_hash", "generation", "expires_at", "user_agent", "ip", "updated_at").
		WherePK().
		Where("generation = ?", oldGeneration).
		Where("revoked_at IS NULL").
		Exec(ctx)
	return affectedOne(res, err)
}

func (r *sessionRepository) Revoke(ctx context.Context, id int64, reason RevokeReason, at time.Time) (bool, error) {
	res, err := database.IDB(ctx, r.db).NewUpdate().Model((*UserSession)(nil)).
		Set("revoked_at = ?", at).
		Set("revoke_reason = ?", reason).
		Set("updated_at = ?", at).
		Where("id = ?", id).
		Where("revoked_at IS NULL").
		Exec(ctx)
	return affectedOne(res, err)
}

func (r *sessionRepository) RevokeAllOfUser(ctx context.Context, userID, keepID int64, reason RevokeReason, at time.Time) (int64, error) {
	q := database.IDB(ctx, r.db).NewUpdate().Model((*UserSession)(nil)).
		Set("revoked_at = ?", at).
		Set("revoke_reason = ?", reason).
		Set("updated_at = ?", at).
		Where("user_id = ?", userID).
		Where("revoked_at IS NULL")
	if keepID != 0 {
		q.Where("id <> ?", keepID)
	}
	res, err := q.Exec(ctx)
	if err != nil {
		return 0, database.MapDBError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, database.MapDBError(err)
	}
	return n, nil
}

// affectedOne reports whether an UPDATE changed exactly one row; more than one is a server bug.
func affectedOne(res interface{ RowsAffected() (int64, error) }, err error) (bool, error) {
	if err != nil {
		return false, database.MapDBError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, database.MapDBError(err)
	}
	if n > 1 {
		return false, models.NewAppError(models.ErrorTypeInternal, models.ErrCodeInternalError, "a session update changed more than one row")
	}
	return n == 1, nil
}
