package fusion

import (
	"context"
	"database/sql"

	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/logging"
	"github.com/sth4me/fusion/tx"
)

// ctxExecer 是 fusion 交给查询层的执行器：在事务感知（tx.Execer）之上，
// 再带上句柄自带的方言与 Engine 专属的日志配置。
//
// 事务感知：执行时若 ctx 里带着属于同一个库的事务就走事务，否则走底层的 *sql.DB。
// 这样 From/Insert/Update/Delete 无需显式接收 tx，只要调用方在 fusion.Tx 回调里
// 用同一个 ctx，操作自动走事务；ctx 里的事务属于另一个库时报 ErrTxCrossDatabase，
// 而不是悄悄写到事务之外。
type ctxExecer struct {
	*tx.Execer

	// d 是句柄自带的方言（fusion.Open / Engine 的句柄）；nil 表示用全局默认方言。
	d dialect.Dialect
	// log 是 Engine 专属的 logger/慢阈值；nil 表示沿用全局。
	log *logging.Override
}

// Dialect 返回句柄自带的方言（可能为 nil）。实现 dialectCarrier。
func (c *ctxExecer) Dialect() dialect.Dialect { return c.d }

// LoggingCtx 把 Engine 专属的 logger/慢阈值挂到 ctx（实现 logging.Overrider）。
// 查询层执行前调用，engine.From(T).All(ctx) 直接传业务 ctx 也能走 Engine 的 logger。
func (c *ctxExecer) LoggingCtx(ctx context.Context) context.Context {
	if c.log == nil {
		return ctx
	}
	return c.log.Ctx(ctx)
}

// WrapDB 包装 *sql.DB 为事务感知的执行器。
// 之后 From/Insert/Update/Delete 传入的 DB 若是 WrapDB 的结果，
// 则在 fusion.Tx 回调中自动走事务。
//
// 裸 *sql.DB 传给 From/Insert 等入口时也会被自动包装，WrapDB 不是必需的；
// 它的用途是提前拿到一个可复用的 fusion.DB 句柄。
func WrapDB(db *sql.DB) DB { return &ctxExecer{Execer: tx.WrapDB(db)} }

// asExecer 把调用方传入的执行器规范化为事务感知的 DB：
//   - 已是 *ctxExecer（WrapDB / fusion.Open / Engine 的句柄）→ 原样返回；
//   - 裸 *sql.DB → 包装：在 fusion.Tx 回调的 ctx 下自动走事务，并校验事务归属；
//   - *sql.Tx → 原样返回：调用方已经显式指定了事务；
//   - 其它自定义实现 → 原样返回：事务语义由它自己负责（需要时可用 tx.WrapRunner）。
func asExecer(db DB) DB {
	switch x := db.(type) {
	case *ctxExecer:
		return x
	case *sql.DB:
		return WrapDB(x)
	case *sql.Tx:
		return x
	case nil:
		return &ctxExecer{Execer: tx.WrapRunner(nil)}
	}
	return db
}

// dialectCarrier 由自带方言的执行器实现（fusion.Open / Engine 返回的句柄）。
type dialectCarrier interface{ Dialect() dialect.Dialect }

// dialectOf 取执行器自带的方言；没有则用全局默认方言。
// fusion.Open 返回的句柄自带方言，之后无论谁再调 SetDefaultDialect（例如多库场景里
// 又 Open 了另一个库），用它执行的语句都不受影响。
func dialectOf(db DB) dialect.Dialect {
	if c, ok := db.(dialectCarrier); ok {
		if d := c.Dialect(); d != nil {
			return d
		}
	}
	return DefaultDialect()
}
