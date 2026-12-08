package tx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
)

// Execer 是事务感知的执行器：执行时若 ctx 里带着属于同一个库的事务就走事务，
// 否则走底层的 *sql.DB。
//
// 它同时满足 Beginner 与 Runner：批量写入等需要“多条语句要么全部成功”的路径
// 可以直接在它上面开事务（外层已有事务时自动降级为 SAVEPOINT）。
type Execer struct {
	// base 是语句真正落到的库；nil 表示本执行器包装的是别的实现（见 fallback）。
	base *sql.DB
	// fallback 是未经包装的自定义执行器（没有 *sql.DB 可校验事务归属）。
	fallback Runner
}

// ErrNilDB 表示执行器没有绑定任何数据库（把 nil 传给了 From/Insert 等入口）。
var ErrNilDB = errors.New("fusion: db is nil (pass a *sql.DB or the DB returned by fusion.Open/WrapDB)")

// WrapDB 把 *sql.DB 包装为事务感知的执行器。
func WrapDB(db *sql.DB) *Execer { return &Execer{base: db} }

// WrapRunner 把自定义执行器包装为事务感知的执行器：ctx 里有事务时走事务，否则走它本身。
// 自定义执行器没有 *sql.DB 可校验事务归属，ctx 里的事务一律视为属于它。
func WrapRunner(r Runner) *Execer { return &Execer{fallback: r} }

// Base 返回底层 *sql.DB（包装的是自定义执行器时为 nil）。
func (e *Execer) Base() *sql.DB { return e.base }

// Runner 决定这条语句在哪个连接上执行（见 RunnerFor 的归属规则）。
func (e *Execer) Runner(ctx context.Context) (Runner, error) {
	if e.base == nil && e.fallback == nil {
		return nil, ErrNilDB
	}
	r, err := RunnerFor(ctx, e.base)
	if err != nil {
		return nil, err
	}
	if r != nil {
		return r, nil
	}
	if e.base != nil {
		return e.base, nil
	}
	return e.fallback, nil
}

func (e *Execer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	r, err := e.Runner(ctx)
	if err != nil {
		return nil, err
	}
	return r.ExecContext(ctx, query, args...)
}

func (e *Execer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r, err := e.Runner(ctx)
	if err != nil {
		return nil, err
	}
	return r.QueryContext(ctx, query, args...)
}

// QueryRowContext 同 QueryContext，但返回单行。
// 执行器未绑定库、或 ctx 里的事务属于另一个库时，返回的 Row 的 Scan 会给出对应的错误
// （*sql.Row 没有“带错误构造”的入口，这里借一个永远连接失败的 *sql.DB 承载错误）。
func (e *Execer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r, err := e.Runner(ctx)
	if err != nil {
		return failingRow(err)
	}
	return r.QueryRowContext(ctx, query, args...)
}

// BeginTx 在底层库上开启事务（实现 Beginner）。传入的 ctx 应是事务之外的 ctx。
func (e *Execer) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if e.base == nil {
		if e.fallback == nil {
			return nil, ErrNilDB
		}
		return nil, errors.New("fusion: BeginTx requires a *sql.DB (this execer wraps a custom runner)")
	}
	return e.base.BeginTx(ctx, opts)
}

// failingRow 返回一个 Scan 必然报 err 的 *sql.Row。
func failingRow(err error) *sql.Row {
	switch {
	case errors.Is(err, ErrNilDB):
		return nilDB.QueryRowContext(context.Background(), "SELECT 1")
	case errors.Is(err, ErrTxCrossDatabase):
		return crossDB.QueryRowContext(context.Background(), "SELECT 1")
	}
	// 少见的其它错误：临时建一个承载它的库，拿到 Row 后立刻关掉（Row 里只有 err，不依赖连接）。
	db := sql.OpenDB(failConnector{err: err})
	defer db.Close()
	return db.QueryRowContext(context.Background(), "SELECT 1")
}

// nilDB / crossDB 是两个“永远连接失败”的库：只为承载固定错误，各建一次。
var (
	nilDB   = sql.OpenDB(failConnector{err: ErrNilDB})
	crossDB = sql.OpenDB(failConnector{err: ErrTxCrossDatabase})
)

// failConnector 的 Connect 永远返回预设的错误。
type failConnector struct{ err error }

func (c failConnector) Connect(context.Context) (driver.Conn, error) { return nil, c.err }
func (c failConnector) Driver() driver.Driver                        { return failDriver{} }

type failDriver struct{}

func (failDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fusion: internal error-only driver cannot open connections")
}
