package database

import (
	"context"
	"database/sql"

	"github.com/uptrace/bun"
)

// Transactor runs a function inside one database transaction carried by the context.
// Repositories read the transaction with ExtractTx (or IDB) and so join it.
type Transactor interface {
	// RunInTx runs fn in a READ COMMITTED transaction. Called with a transaction already in ctx,
	// it joins that transaction (fn runs in it; the outer owner commits or rolls back).
	RunInTx(ctx context.Context, fn func(ctxTx context.Context) error) error
	// RunInTxWithOptions is RunInTx with explicit options; a joined transaction keeps its own.
	RunInTxWithOptions(ctx context.Context, opts *sql.TxOptions, fn func(ctxTx context.Context) error) error
}

type txKey struct{}

// InjectTx returns ctx carrying tx.
func InjectTx(ctx context.Context, tx bun.Tx) context.Context {
	return context.WithValue(ctx, txKey{}, tx)
}

// ExtractTx returns the transaction carried by ctx.
func ExtractTx(ctx context.Context) (bun.Tx, bool) {
	tx, ok := ctx.Value(txKey{}).(bun.Tx)
	return tx, ok
}

// IDB returns the transaction carried by ctx, or db when there is none.
func IDB(ctx context.Context, db *bun.DB) bun.IDB {
	if tx, ok := ExtractTx(ctx); ok {
		return tx
	}
	return db
}

type bunTransactor struct {
	db *bun.DB
}

// NewBunTransactor returns the Transactor over db.
//
// @inject
func NewBunTransactor(db *bun.DB) Transactor {
	return &bunTransactor{db: db}
}

func (t *bunTransactor) RunInTx(ctx context.Context, fn func(ctxTx context.Context) error) error {
	return t.RunInTxWithOptions(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, fn)
}

func (t *bunTransactor) RunInTxWithOptions(ctx context.Context, opts *sql.TxOptions, fn func(ctxTx context.Context) error) error {
	if _, ok := ExtractTx(ctx); ok {
		return fn(ctx)
	}
	return t.db.RunInTx(ctx, opts, func(ctx context.Context, tx bun.Tx) error {
		return fn(InjectTx(ctx, tx))
	})
}
