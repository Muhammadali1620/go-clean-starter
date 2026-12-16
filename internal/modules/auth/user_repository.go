package auth

import (
	"github.com/uptrace/bun"

	"new_project/internal/repositories"
)

// UserRepository reads and writes users. Writes of an existing user go through UpdateColumns with
// an explicit column list; lock reads use FOR NO KEY UPDATE.
type UserRepository interface {
	repositories.BaseRepository[User]
}

type userRepository struct {
	repositories.BaseRepository[User]
}

// NewUserRepository returns the users repository.
//
// @inject
func NewUserRepository(db *bun.DB) UserRepository {
	return &userRepository{BaseRepository: repositories.NewBaseRepository[User](db)}
}
