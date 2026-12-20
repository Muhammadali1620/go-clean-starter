package access

import (
	"context"
	"errors"
	"time"

	"github.com/labstack/echo/v4"

	"new_project/internal/core/clock"
	"new_project/internal/core/database"
	"new_project/internal/models"
	"new_project/internal/modules/auth"
	"new_project/internal/repositories"
)

// UserRoleColumns is the column list of a role change (UpdateColumns).
var UserRoleColumns = repositories.WithAudit("role")

// The client messages.
const (
	msgDenied           = "access denied"
	msgUnauthenticated  = "authentication required"
	msgUnavailable      = "authorization is temporarily unavailable, please retry"
	msgUserNotFound     = "user not found"
	msgPermNotFound     = "permission not found"
	msgNotAnActiveAdmin = "permissions are granted only to an active ADMIN"
	msgLastSuperAdmin   = "the last active super admin cannot lose the role"
	msgNoLongerSuper    = "the acting user is no longer an active super admin"
)

// Service is the access module: CheckAccess and the admin operations on roles and permissions.
type Service struct {
	repo  Repository
	users auth.UserRepository
	tx    database.Transactor
	now   func() time.Time
}

// NewService returns the access service.
//
// @inject
func NewService(repo Repository, users auth.UserRepository, tx database.Transactor) *Service {
	return &Service{repo: repo, users: users, tx: tx, now: clock.NowUTC}
}

// unavailable is the 503 of an infrastructure failure: a database error is never a "denied".
func unavailable(err error) error {
	return &models.AppError{Type: models.ErrorTypeServiceUnavailable, Code: models.ErrCodeServiceUnavailable,
		Message: msgUnavailable, Err: err}
}

func denied() error {
	return models.NewAppError(models.ErrorTypeForbidden, models.ErrCodeForbidden, msgDenied)
}

// CheckAccess decides whether user may use code: SUPER_ADMIN always passes; an ADMIN needs an active
// grant of the code; every other role never passes a permission check (user routes use RequireAuth and
// ownership). A database error is returned as a 503, never as "denied".
func (s *Service) CheckAccess(ctx context.Context, user *auth.User, code PermissionCode) error {
	if user == nil {
		return models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgUnauthenticated)
	}
	switch user.Role {
	case auth.RoleSuperAdmin:
		return nil
	case auth.RoleAdmin:
		ok, err := s.repo.HasActivePermission(ctx, user.ID, code)
		if err != nil {
			return unavailable(err)
		}
		if !ok {
			return denied()
		}
		return nil
	default:
		return denied()
	}
}

// RequirePermission accepts a request of an authenticated user that CheckAccess lets use code. Mount
// it after auth's RequireAuth.
func (s *Service) RequirePermission(code PermissionCode) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			user, ok := auth.CurrentUser(c)
			if !ok {
				return models.NewAppError(models.ErrorTypeUnauthorized, models.ErrCodeUnauthorized, msgUnauthenticated)
			}
			if err := s.CheckAccess(c.Request().Context(), user, code); err != nil {
				return err
			}
			return next(c)
		}
	}
}

// infra maps a repository error: a 4xx AppError stays, anything else is a 503.
func infra(err error) error {
	var appErr *models.AppError
	if errors.As(err, &appErr) && appErr.Type != models.ErrorTypeInternal {
		return err
	}
	return unavailable(err)
}

// ListPermissions returns every permission code.
func (s *Service) ListPermissions(ctx context.Context) ([]Permission, error) {
	out, err := s.repo.ListPermissions(ctx)
	if err != nil {
		return nil, infra(err)
	}
	return out, nil
}

// AdminPermissions returns the codes a user holds (empty for a user without grants); an unknown user
// is 404.
func (s *Service) AdminPermissions(ctx context.Context, userID int64) ([]PermissionCode, error) {
	if _, err := s.users.FindByID(ctx, userID); err != nil {
		return nil, infra(models.NotFoundAs(err, models.ErrorTypeNotFound, models.ErrCodeNotFound, msgUserNotFound))
	}
	codes, err := s.repo.ActiveCodesOf(ctx, userID)
	if err != nil {
		return nil, infra(err)
	}
	return codes, nil
}

// lockAsSuperAdmin takes the super-admin lock in the transaction of ctx and re-reads the actor under
// it: RequireRoles checked the role before the transaction, and a concurrent SetRole may have demoted
// the actor since. Every super-admin write (grant, revoke, role change) holds the same lock, so the
// actor's role cannot change until the transaction ends. Not an active SUPER_ADMIN any more is 403.
func (s *Service) lockAsSuperAdmin(ctx context.Context, actor *auth.User) error {
	if err := database.SetLocalLockTimeout(ctx, database.DefaultLockTimeout); err != nil {
		return err
	}
	if err := s.repo.LockSuperAdmins(ctx); err != nil {
		return err
	}
	current, err := s.users.FindByID(ctx, actor.ID)
	if err != nil {
		return models.NotFoundAs(err, models.ErrorTypeForbidden, models.ErrCodeForbidden, msgNoLongerSuper)
	}
	if current.Role != auth.RoleSuperAdmin || !current.IsActive {
		return models.NewAppError(models.ErrorTypeForbidden, models.ErrCodeForbidden, msgNoLongerSuper)
	}
	return nil
}

// lockTarget locks the target user's row in the transaction of ctx; no row is 404.
func (s *Service) lockTarget(ctx context.Context, userID int64) (*auth.User, error) {
	if err := database.SetLocalLockTimeout(ctx, database.DefaultLockTimeout); err != nil {
		return nil, err
	}
	u, err := s.users.FindByIDForNoKeyUpdate(ctx, userID)
	if err != nil {
		return nil, models.NotFoundAs(err, models.ErrorTypeNotFound, models.ErrCodeNotFound, msgUserNotFound)
	}
	return u, nil
}

func (s *Service) findPermission(ctx context.Context, code PermissionCode) (*Permission, error) {
	p, err := s.repo.FindPermission(ctx, code)
	if err != nil {
		return nil, models.NotFoundAs(err, models.ErrorTypeNotFound, models.ErrCodeNotFound, msgPermNotFound)
	}
	return p, nil
}

// Grant gives an active ADMIN the permission code (idempotent). It runs under the super-admin lock
// (the actor re-checked) and the target's row lock, so a role change cannot slip between the check
// and the grant.
func (s *Service) Grant(ctx context.Context, actor *auth.User, userID int64, code PermissionCode) error {
	err := s.tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.lockAsSuperAdmin(ctx, actor); err != nil {
			return err
		}
		target, err := s.lockTarget(ctx, userID)
		if err != nil {
			return err
		}
		if target.Role != auth.RoleAdmin || !target.IsActive {
			return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeValidationFailed, msgNotAnActiveAdmin)
		}
		p, err := s.findPermission(ctx, code)
		if err != nil {
			return err
		}
		return s.repo.Grant(ctx, target.ID, p.ID, actor.ID, s.now())
	})
	if err != nil {
		return infra(err)
	}
	return nil
}

// Revoke takes the permission code from a user (idempotent: no grant is no change), under the
// super-admin lock with the actor re-checked.
func (s *Service) Revoke(ctx context.Context, actor *auth.User, userID int64, code PermissionCode) error {
	err := s.tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.lockAsSuperAdmin(ctx, actor); err != nil {
			return err
		}
		target, err := s.lockTarget(ctx, userID)
		if err != nil {
			return err
		}
		p, err := s.findPermission(ctx, code)
		if err != nil {
			return err
		}
		return s.repo.Revoke(ctx, target.ID, p.ID, actor.ID, s.now())
	})
	if err != nil {
		return infra(err)
	}
	return nil
}

// SetRole changes a user's role, in one transaction under the super-admin lock (the actor re-checked)
// and the target's row lock: the role column alone is written (UpdateColumns); leaving ADMIN deactivates every grant (a
// later promotion starts empty); the last active SUPER_ADMIN never loses the role (409).
func (s *Service) SetRole(ctx context.Context, actor *auth.User, userID int64, role auth.Role) error {
	err := s.tx.RunInTx(ctx, func(ctx context.Context) error {
		if err := s.lockAsSuperAdmin(ctx, actor); err != nil {
			return err
		}
		target, err := s.lockTarget(ctx, userID)
		if err != nil {
			return err
		}
		if target.Role == role {
			return nil
		}
		if target.Role == auth.RoleSuperAdmin && target.IsActive {
			others, err := s.repo.CountActiveSuperAdminsExcept(ctx, target.ID)
			if err != nil {
				return err
			}
			if others == 0 {
				return models.NewAppError(models.ErrorTypeConflict, models.ErrCodeConflict, msgLastSuperAdmin)
			}
		}
		now := s.now()
		if target.Role == auth.RoleAdmin {
			if err := s.repo.RevokeAllOf(ctx, target.ID, actor.ID, now); err != nil {
				return err
			}
		}
		target.Role = role
		target.Touch(actor.ID, now)
		return s.users.UpdateColumns(ctx, target, UserRoleColumns...)
	})
	if err != nil {
		return infra(err)
	}
	return nil
}
