package repositories

import (
	"context"
	"database/sql"
	"regexp"
	"strings"

	"github.com/uptrace/bun"

	"new_project/internal/core/clock"
	"new_project/internal/core/database"
	"new_project/internal/dto"
	"new_project/internal/models"
)

// validIdentRegex accepts a column name, optionally qualified (alias.col), optionally followed by
// one jsonb text access (col->>'key'). Every identifier that reaches SQL text is checked with it.
var validIdentRegex = regexp.MustCompile(`^[a-zA-Z0-9_]+(?:\.[a-zA-Z0-9_]+)?(?:->>'[a-zA-Z0-9_]+')?$`)

// BaseRepository is the generic repository. Its only generic write of an existing row is
// UpdateColumns: an explicit column list, never the whole struct. A whole-struct write of a row
// read earlier silently reverts every column another flow changed in between (the lost update);
// tests/whole_struct_update_guard_test.go keeps whole-struct UPDATEs out of production code.
//
// Lock reads: FindByIDForNoKeyUpdate locks FOR NO KEY UPDATE, which does not conflict with the
// FOR KEY SHARE lock every INSERT of a child row takes on its parent through a foreign key (FOR
// UPDATE does, and deadlocks against child inserters). Use FOR UPDATE only when a key column
// changes. Lock several rows in ascending id order (FindAllByIDsForNoKeyUpdate does).
type BaseRepository[T any] interface {
	Create(ctx context.Context, entity *T) error
	// UpdateColumns writes exactly the listed columns of the entity's row (by primary key). An
	// empty list is an internal error, never a silent no-op or a whole-struct write; no row is a
	// 404.
	UpdateColumns(ctx context.Context, entity *T, columns ...string) error
	// Delete deletes the row (a soft delete for a model with a soft_delete column) and stamps
	// updated_by when given. A missing row is a 404.
	Delete(ctx context.Context, id int64, updatedBy ...int64) error
	// DeleteBy deletes every row whose column equals value; an invalid column is a 400.
	DeleteBy(ctx context.Context, field string, value any, updatedBy ...int64) error
	// RestoreByID clears deleted_at of a soft-deleted row; false when no deleted row existed.
	RestoreByID(ctx context.Context, id, updatedBy int64) (bool, error)
	FindByID(ctx context.Context, id int64, relations ...string) (*T, error)
	FindOneBy(ctx context.Context, field string, value any, relations ...string) (*T, error)
	FindAll(ctx context.Context, opts dto.QueryOptions) ([]T, int, error)
	// FindAllByIDs reads the rows with the given ids in one query (no N+1).
	FindAllByIDs(ctx context.Context, ids []int64, relations ...string) ([]T, error)
	FindByIDForUpdate(ctx context.Context, id int64, relations ...string) (*T, error)
	FindByIDForNoKeyUpdate(ctx context.Context, id int64, relations ...string) (*T, error)
	FindOneByForNoKeyUpdate(ctx context.Context, field string, value any, relations ...string) (*T, error)
	// FindAllByIDsForNoKeyUpdate locks the rows in ascending id order (a fixed lock order).
	FindAllByIDsForNoKeyUpdate(ctx context.Context, ids []int64) ([]T, error)
	Conn(ctx context.Context) bun.IDB
	// BuildQuery applies opts; an invalid identifier in opts is an internal error (the names come
	// from code, never from a client), never a silently dropped filter.
	BuildQuery(ctx context.Context, query *bun.SelectQuery, opts dto.QueryOptions) (*bun.SelectQuery, error)
}

type baseRepository[T any] struct {
	db *bun.DB
}

// NewBaseRepository returns the generic repository of T over db.
func NewBaseRepository[T any](db *bun.DB) BaseRepository[T] {
	return &baseRepository[T]{db: db}
}

// Conn returns the transaction carried by ctx, or the pool.
func (r *baseRepository[T]) Conn(ctx context.Context) bun.IDB {
	return database.IDB(ctx, r.db)
}

func errInvalidField() error {
	return models.NewAppError(models.ErrorTypeValidation, models.ErrCodeInvalidInput, "invalid field name")
}

// column returns the SQL of a checked identifier, qualified with the model's alias unless it
// already names one.
func column(field string) (string, []any, bool) {
	if !validIdentRegex.MatchString(field) {
		return "", nil, false
	}
	if strings.Contains(field, "->>") {
		if strings.Contains(field, ".") {
			return "?", []any{bun.Safe(field)}, true
		}
		return "?TableAlias.?", []any{bun.Safe(field)}, true
	}
	if strings.Contains(field, ".") {
		return "?", []any{bun.Ident(field)}, true
	}
	return "?TableAlias.?", []any{bun.Ident(field)}, true
}

func whereColumn(q *bun.SelectQuery, field, op string, value any) bool {
	expr, args, ok := column(field)
	if !ok {
		return false
	}
	q.Where(expr+" "+op+" ?", append(args, value)...)
	return true
}

func (r *baseRepository[T]) Create(ctx context.Context, entity *T) error {
	_, err := r.Conn(ctx).NewInsert().Model(entity).Exec(ctx)
	return database.MapDBError(err)
}

func (r *baseRepository[T]) UpdateColumns(ctx context.Context, entity *T, columns ...string) error {
	if len(columns) == 0 {
		return models.NewAppError(models.ErrorTypeInternal, models.ErrCodeInternalError, "update requires an explicit column list")
	}
	res, err := r.Conn(ctx).NewUpdate().Model(entity).Column(columns...).WherePK().Exec(ctx)
	return oneRowAffected(res, err)
}

func (r *baseRepository[T]) Delete(ctx context.Context, id int64, updatedBy ...int64) error {
	if len(updatedBy) > 0 && updatedBy[0] > 0 {
		now := clock.NowUTC()
		res, err := r.Conn(ctx).NewUpdate().Model((*T)(nil)).
			Set("deleted_at = ?", now).
			Set("updated_by = ?", updatedBy[0]).
			Set("updated_at = ?", now).
			Where("?TableAlias.id = ?", id).
			Where("?TableAlias.deleted_at IS NULL").
			Exec(ctx)
		return oneRowAffected(res, err)
	}
	res, err := r.Conn(ctx).NewDelete().Model((*T)(nil)).Where("?TableAlias.id = ?", id).Exec(ctx)
	return oneRowAffected(res, err)
}

func (r *baseRepository[T]) DeleteBy(ctx context.Context, field string, value any, updatedBy ...int64) error {
	expr, args, ok := column(field)
	if !ok {
		return errInvalidField()
	}
	if len(updatedBy) > 0 && updatedBy[0] > 0 {
		now := clock.NowUTC()
		_, err := r.Conn(ctx).NewUpdate().Model((*T)(nil)).
			Set("deleted_at = ?", now).
			Set("updated_by = ?", updatedBy[0]).
			Set("updated_at = ?", now).
			Where(expr+" = ?", append(args, value)...).
			Where("?TableAlias.deleted_at IS NULL").
			Exec(ctx)
		return database.MapDBError(err)
	}
	_, err := r.Conn(ctx).NewDelete().Model((*T)(nil)).Where(expr+" = ?", append(args, value)...).Exec(ctx)
	return database.MapDBError(err)
}

func (r *baseRepository[T]) RestoreByID(ctx context.Context, id, updatedBy int64) (bool, error) {
	res, err := r.Conn(ctx).NewUpdate().Model((*T)(nil)).
		Set("deleted_at = NULL").
		Set("updated_by = ?", updatedBy).
		Set("updated_at = ?", clock.NowUTC()).
		Where("?TableAlias.id = ?", id).
		WhereDeleted().
		Exec(ctx)
	if err != nil {
		return false, database.MapDBError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, database.MapDBError(err)
	}
	return n > 0, nil
}

// oneRowAffected maps a write's result: an error is mapped, no row is a 404.
func oneRowAffected(res sql.Result, err error) error {
	if err != nil {
		return database.MapDBError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return database.MapDBError(err)
	}
	if n == 0 {
		return database.MapDBError(sql.ErrNoRows)
	}
	return nil
}

func (r *baseRepository[T]) FindByID(ctx context.Context, id int64, relations ...string) (*T, error) {
	return r.FindOneBy(ctx, "id", id, relations...)
}

func (r *baseRepository[T]) findOne(ctx context.Context, field string, value any, lock string, relations []string) (*T, error) {
	var entity T
	query := r.Conn(ctx).NewSelect().Model(&entity)
	if !whereColumn(query, field, "=", value) {
		return nil, errInvalidField()
	}
	if lock != "" {
		query.For(lock)
	}
	for _, rel := range relations {
		query.Relation(rel)
	}
	if err := query.Scan(ctx); err != nil {
		return nil, database.MapDBError(err)
	}
	return &entity, nil
}

func (r *baseRepository[T]) FindOneBy(ctx context.Context, field string, value any, relations ...string) (*T, error) {
	return r.findOne(ctx, field, value, "", relations)
}

func (r *baseRepository[T]) FindByIDForUpdate(ctx context.Context, id int64, relations ...string) (*T, error) {
	return r.findOne(ctx, "id", id, "UPDATE OF ?TableAlias", relations)
}

func (r *baseRepository[T]) FindByIDForNoKeyUpdate(ctx context.Context, id int64, relations ...string) (*T, error) {
	return r.findOne(ctx, "id", id, "NO KEY UPDATE OF ?TableAlias", relations)
}

func (r *baseRepository[T]) FindOneByForNoKeyUpdate(ctx context.Context, field string, value any, relations ...string) (*T, error) {
	return r.findOne(ctx, field, value, "NO KEY UPDATE OF ?TableAlias", relations)
}

func (r *baseRepository[T]) FindAllByIDs(ctx context.Context, ids []int64, relations ...string) ([]T, error) {
	entities := make([]T, 0, len(ids))
	if len(ids) == 0 {
		return entities, nil
	}
	query := r.Conn(ctx).NewSelect().Model(&entities).Where("?TableAlias.id IN (?)", bun.In(ids)).OrderExpr("?TableAlias.id ASC")
	for _, rel := range relations {
		query.Relation(rel)
	}
	if err := query.Scan(ctx); err != nil {
		return nil, database.MapDBError(err)
	}
	return entities, nil
}

func (r *baseRepository[T]) FindAllByIDsForNoKeyUpdate(ctx context.Context, ids []int64) ([]T, error) {
	entities := make([]T, 0, len(ids))
	if len(ids) == 0 {
		return entities, nil
	}
	err := r.Conn(ctx).NewSelect().Model(&entities).
		Where("?TableAlias.id IN (?)", bun.In(ids)).
		OrderExpr("?TableAlias.id ASC").
		For("NO KEY UPDATE OF ?TableAlias").
		Scan(ctx)
	if err != nil {
		return nil, database.MapDBError(err)
	}
	return entities, nil
}

func (r *baseRepository[T]) FindAll(ctx context.Context, opts dto.QueryOptions) ([]T, int, error) {
	// An empty slice, so zero rows encode as [] and never null.
	entities := make([]T, 0)
	query, err := r.BuildQuery(ctx, r.Conn(ctx).NewSelect().Model(&entities), opts)
	if err != nil {
		return nil, 0, err
	}
	count, err := query.ScanAndCount(ctx)
	if err != nil {
		return nil, 0, database.MapDBError(err)
	}
	return entities, count, nil
}

// BuildQuery applies equality, IN and NOT IN filters, half-open date ranges, search, relations,
// ordering and pagination. Every identifier is checked; an invalid one is an internal error.
func (r *baseRepository[T]) BuildQuery(_ context.Context, query *bun.SelectQuery, opts dto.QueryOptions) (*bun.SelectQuery, error) {
	bad := func(field string) error {
		return models.NewAppError(models.ErrorTypeInternal, models.ErrCodeInternalError, "invalid field name in query options: "+field)
	}
	for field, value := range opts.Filters {
		if !whereColumn(query, field, "=", value) {
			return nil, bad(field)
		}
	}
	for field, values := range opts.InFilters {
		if len(values) > 0 && !whereColumn(query, field, "IN", bun.In(values)) {
			return nil, bad(field)
		}
	}
	for field, values := range opts.NotInFilters {
		if len(values) > 0 && !whereColumn(query, field, "NOT IN", bun.In(values)) {
			return nil, bad(field)
		}
	}
	for _, dr := range opts.DateRanges {
		if dr.From != nil && !whereColumn(query, dr.Field, ">=", *dr.From) {
			return nil, bad(dr.Field)
		}
		if dr.Before != nil && !whereColumn(query, dr.Field, "<", *dr.Before) {
			return nil, bad(dr.Field)
		}
	}
	if opts.Search != nil && opts.Search.Query != "" && len(opts.Search.Fields) > 0 {
		term := "%" + escapeSQLWildcards(opts.Search.Query) + "%"
		query.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			for _, field := range opts.Search.Fields {
				if expr, args, ok := column(field); ok {
					q.WhereOr(expr+" ILIKE ?", append(args, term)...)
				}
			}
			return q
		})
		for _, field := range opts.Search.Fields {
			if _, _, ok := column(field); !ok {
				return nil, bad(field)
			}
		}
	}
	for _, rel := range opts.Relations {
		query.Relation(rel)
	}

	hasIDOrder := false
	for _, ord := range opts.Orders {
		expr, args, ok := column(ord.Field)
		if !ok {
			return nil, bad(ord.Field)
		}
		dir := string(dto.OrderAsc)
		if ord.Direction == dto.OrderDesc {
			dir = string(dto.OrderDesc)
		}
		if ord.Field == "id" || strings.HasSuffix(ord.Field, ".id") {
			hasIDOrder = true
		}
		query.OrderExpr(expr+" "+dir, args...)
	}
	// A deterministic tie-break, so pages never repeat or skip rows.
	if !hasIDOrder {
		query.OrderExpr("?TableAlias.id DESC")
	}
	if opts.Limit > 0 {
		query.Limit(opts.Limit)
	}
	if opts.Offset > 0 {
		query.Offset(opts.Offset)
	}
	return query, nil
}

func escapeSQLWildcards(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "%", "\\%")
	s = strings.ReplaceAll(s, "_", "\\_")
	return s
}
