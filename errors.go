package fusion

import (
	"github.com/sth4me/fusion/query"
	"github.com/sth4me/fusion/tx"
)

// 本文件集中放置 fusion 层 re-export 的错误哨兵，调用方用 errors.Is 识别。
// 查询无结果不另造哨兵：One() 查无结果直接返回标准库 sql.ErrNoRows。

// ErrExpectAffectedMismatch 期望受影响行数不符（乐观锁冲突，见 Updater.ExpectAffected /
// Deleter.ExpectAffected）。
var ErrExpectAffectedMismatch = query.ErrExpectAffectedMismatch

// ErrMissingWhereClause 表示不带条件的全表 DELETE 被护栏拦截。
// 确实要操作全表时显式调用 .AllRows()。
var ErrMissingWhereClause = query.ErrMissingWhereClause

// ErrTxCrossDatabase 表示 ctx 里的事务与要执行的语句不属于同一个 *sql.DB
// （例如在引擎 A 的事务回调里用引擎 B 写入）。语句不会被发到另一个库的事务连接上。
var ErrTxCrossDatabase = tx.ErrTxCrossDatabase

// ErrNilDB 表示把 nil 传给了需要数据库的入口（From/Insert/…）。
var ErrNilDB = tx.ErrNilDB

// ErrStopIterate 由 Query.Iterate 的回调返回，表示“读够了，正常提前结束”（Iterate 返回 nil）。
var ErrStopIterate = query.ErrStopIterate
