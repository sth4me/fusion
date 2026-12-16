// Package fusion 是泛型 ORM 的顶层入口。
//
// 提供模型注册（Register）、查询入口（From）、原始 SQL 兜底（Raw）。
// 详见 docs/DESIGN.md。
package fusion

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/hook"
	"github.com/sth4me/fusion/logging"
	"github.com/sth4me/fusion/meta"
	"github.com/sth4me/fusion/query"
	"github.com/sth4me/fusion/relation"
	"github.com/sth4me/fusion/scan"
	"github.com/sth4me/fusion/schema"
	"github.com/sth4me/fusion/tx"
)

// 默认方言（全局）。可由 SetDefaultDialect 修改；读写在 defaultDialectMu 下，
// 消除原无锁访问的 data race。
var (
	defaultDialectMu sync.RWMutex
	defaultDialect   dialect.Dialect = dialect.PostgresDialect
)

// SetDefaultDialect 设置全局默认方言（影响 From/Insert/... 等全局入口）。
func SetDefaultDialect(d dialect.Dialect) {
	defaultDialectMu.Lock()
	defaultDialect = d
	defaultDialectMu.Unlock()
}

// DefaultDialect 返回当前全局默认方言。
func DefaultDialect() dialect.Dialect {
	defaultDialectMu.RLock()
	defer defaultDialectMu.RUnlock()
	return defaultDialect
}

// DB 是执行查询所需的最小接口（*sql.DB / *sql.Tx 满足）。
type DB = query.QueryExecer

// Open 打开数据库连接，返回原始 *sql.DB（供 Close/Ping）和 ctx 感知的 DB。
// d 作为全局默认方言（调 SetDefaultDialect）。
//
// 返回的 DB 句柄自带方言：之后即使再 SetDefaultDialect/Open 另一个库，
// 用这个句柄执行的语句仍按 d 渲染。多库场景建议改用 New(db, WithDialect(d))
// 创建独立 Engine，完全不碰全局默认方言。
func Open(driverName, dsn string, d dialect.Dialect) (*sql.DB, DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, nil, err
	}
	SetDefaultDialect(d)
	return db, &ctxExecer{Execer: tx.WrapDB(db), d: d}, nil
}

// tableMeta 返回 t 的元数据。Register 之前 *meta.Table 变量是 nil（常见于启动时忘了调
// model.RegisterAll）：带着 nil 的表构造查询只会在很深的地方空指针 panic，这里直接指出原因。
func tableMeta[T any](t *meta.Table[T]) *meta.ModelMeta {
	if t == nil || t.Meta == nil {
		panic("fusion: nil *meta.Table — the table variable was not assigned; " +
			"call fusion.Register[T](\"table\") (e.g. in model.RegisterAll) before using it")
	}
	return t.Meta
}

// Register 注册模型并返回 Table[T]。name 为表名（空则用类型名蛇形化）。
// 默认用 DefaultDialect。
func Register[T any](name string) *meta.Table[T] {
	return meta.Register[T](name)
}

// From 返回绑定到 table、通过 db 执行的 Query[T]。
// 方言取句柄自带的（fusion.Open 的返回值），否则用全局默认方言。
//
// db 可以是裸 *sql.DB、fusion.Open/WrapDB 的返回值或 *sql.Tx。裸 *sql.DB 会被自动
// 包装：在 fusion.Tx 回调里传同一个 ctx 即自动走事务（见 tx.Execer）。
func From[T any](t *meta.Table[T], db DB) *query.Query[T] {
	return query.New[T](t, dialectOf(db), asExecer(db))
}

// FromDialect 同 From，但指定方言（覆盖句柄自带/全局默认）。
func FromDialect[T any](t *meta.Table[T], db DB, d dialect.Dialect) *query.Query[T] {
	return query.New[T](t, d, asExecer(db))
}

// Insert 返回绑定到 target 实体的 Inserter（插入 target 中已 Set 的字段）。
// 无 Where 的 Update 自动按主键更新；Insert 支持 .OnConflict 做 Upsert。
func Insert[T any](t *meta.Table[T], db DB, target *T) *query.Inserter[T] {
	return query.NewInsert[T](t, dialectOf(db), asExecer(db), target)
}

// InsertBatch 批量插入。各行按“已 Set 的列集合”分组，每组一条多行 INSERT，没 Set 的列由数据库默认值填充；
// 需要多条语句时整体在一个事务里（已在事务中则用 SAVEPOINT）。
// 没有 RETURNING 的数据库（MySQL）在行里没提供自增主键时逐行插入，每行各自回填主键。
func InsertBatch[T any](t *meta.Table[T], db DB, targets []*T) *query.Inserter[T] {
	return query.NewInsertBatch[T](t, dialectOf(db), asExecer(db), targets)
}

// Upsert 是 Insert 的别名，语义提示用 OnConflict（INSERT...ON CONFLICT/ON DUPLICATE KEY）。
// 用法：fusion.Upsert(Users, db, &u).OnConflict([]string{"id"}, []string{"name"}).Exec(ctx)
func Upsert[T any](t *meta.Table[T], db DB, target *T) *query.Inserter[T] {
	return query.NewInsert[T](t, dialectOf(db), asExecer(db), target)
}

// InsertDialect 同 Insert，但指定方言。
func InsertDialect[T any](t *meta.Table[T], db DB, d dialect.Dialect, target *T) *query.Inserter[T] {
	return query.NewInsert[T](t, d, asExecer(db), target)
}

// Update 返回绑定到 target 实体的 Updater（仅更新 set==true 的字段，见 #3）。
func Update[T any](t *meta.Table[T], db DB, target *T) *query.Updater[T] {
	return query.NewUpdate[T](t, dialectOf(db), asExecer(db), target)
}

// UpdateDialect 同 Update，但指定方言。
func UpdateDialect[T any](t *meta.Table[T], db DB, d dialect.Dialect, target *T) *query.Updater[T] {
	return query.NewUpdate[T](t, d, asExecer(db), target)
}

// Delete 返回 Deleter。
func Delete[T any](t *meta.Table[T], db DB) *query.Deleter[T] {
	return query.NewDelete[T](t, dialectOf(db), asExecer(db))
}

// DeleteDialect 同 Delete，但指定方言。
func DeleteDialect[T any](t *meta.Table[T], db DB, d dialect.Dialect) *query.Deleter[T] {
	return query.NewDelete[T](t, d, asExecer(db))
}

// DeleteByID 按主键删除单条（无需手动 Where）。
// id 为单个标量，绑定到模型的【首个】主键列（适用于单列主键）。
// 模型是复合主键时 Exec 返回错误：请改用 DeleteByIDs 传入全部主键列，避免只按首列匹配而多删。
// 复合主键请用 DeleteByIDs 传入"列名→值"映射。
func DeleteByID[T any](t *meta.Table[T], db DB, id any) *query.Deleter[T] {
	pkCols := tableMeta(t).PrimaryKeyColumns()
	if len(pkCols) == 0 {
		return query.NewDeleteByID[T](t, dialectOf(db), asExecer(db), nil)
	}
	return query.NewDeleteByID[T](t, dialectOf(db), asExecer(db), map[string]any{pkCols[0]: id})
}

// DeleteByIDs 按主键删除单条，支持复合主键。
// ids 为"主键列名 → 值"映射，如 map[string]any{"user_id": 1, "role_id": 2}。
// 必须提供全部主键列；缺列或多出未知列名时 Exec 返回错误（不会退化为更大范围的删除）。
func DeleteByIDs[T any](t *meta.Table[T], db DB, ids map[string]any) *query.Deleter[T] {
	return query.NewDeleteByID[T](t, dialectOf(db), asExecer(db), ids)
}

// Raw 执行原始 SQL，扫描进 *[]T。out 必须指向模型类型的切片（T 是全包装模型；
// 已注册则复用注册元数据，未注册则按模型结构分析，不占用“类型→表名”注册槽位）。
// 这是兜底机制（见设计目标：最终允许 raw 语句）。
func Raw[T any](out *[]T, ctx context.Context, db DB, sqlStr string, args ...any) error {
	m, err := meta.Analyze[T]()
	if err != nil {
		return fmt.Errorf("fusion: raw query: %w", err)
	}
	db = asExecer(db)
	ctx = logging.CtxFrom(ctx, db)
	start := time.Now()
	rows, err := db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		logging.LogQuery(ctx, logging.QueryInfo{Op: "SELECT", SQL: sqlStr, Args: args, Duration: time.Since(start), Err: err})
		return fmt.Errorf("fusion: raw query: %w", err)
	}
	defer rows.Close()
	res, err := scan.All[T](rows, m)
	logging.LogQuery(ctx, logging.QueryInfo{Op: "SELECT", SQL: sqlStr, Args: args, Duration: time.Since(start), RowsAffected: int64(len(res)), Err: err})
	if err != nil {
		return err
	}
	*out = res
	return nil
}

// Exec 执行原始写 SQL（INSERT/UPDATE/DELETE，含 ON CONFLICT 累加等复杂语句）。
// 与 Raw 对称：Raw 用于扫描 SELECT 结果，Exec 用于不扫描的写操作。
// db 若是裸 *sql.DB、fusion.Open/WrapDB 的返回值则事务感知（Tx 回调内走事务连接）。
// 适合：OnConflict 不支持的累加语义、批量 UPDATE FROM、DDL 局部补丁等。
// 返回 sql.Result（可取 RowsAffected）。
func Exec(ctx context.Context, db DB, sqlStr string, args ...any) (sql.Result, error) {
	db = asExecer(db)
	ctx = logging.CtxFrom(ctx, db)
	start := time.Now()
	res, err := db.ExecContext(ctx, sqlStr, args...)
	var rowsAffected int64
	if err == nil && res != nil {
		rowsAffected, _ = res.RowsAffected()
	}
	logging.LogQuery(ctx, logging.QueryInfo{Op: "EXEC", SQL: sqlStr, Args: args, Duration: time.Since(start), RowsAffected: rowsAffected, Err: err})
	if err != nil {
		return nil, fmt.Errorf("fusion: exec: %w", err)
	}
	return res, nil
}

// ExecReturning 执行原始写 SQL 并扫描 RETURNING 子句的结果（PostgreSQL/SQLite）。
// 兼具 Exec（写）与 Raw（扫描）的能力，适合 INSERT ... RETURNING "id" 之类场景。
// out 必须指向模型类型的切片。
func ExecReturning[T any](out *[]T, ctx context.Context, db DB, sqlStr string, args ...any) error {
	m, err := meta.Analyze[T]()
	if err != nil {
		return fmt.Errorf("fusion: exec returning: %w", err)
	}
	db = asExecer(db)
	ctx = logging.CtxFrom(ctx, db)
	start := time.Now()
	rows, err := db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		logging.LogQuery(ctx, logging.QueryInfo{Op: "EXEC", SQL: sqlStr, Args: args, Duration: time.Since(start), Err: err})
		return fmt.Errorf("fusion: exec returning: %w", err)
	}
	defer rows.Close()
	res, err := scan.All[T](rows, m)
	logging.LogQuery(ctx, logging.QueryInfo{Op: "EXEC", SQL: sqlStr, Args: args, Duration: time.Since(start), RowsAffected: int64(len(res)), Err: err})
	if err != nil {
		return err
	}
	*out = res
	return nil
}

// --- 事务（见 docs/DESIGN.md #6）---

// TxMode 事务嵌套模式（savepoint / reuse）。
type TxMode = tx.Mode

const (
	// TxModeSavepoint 嵌套用 SAVEPOINT，支持部分回滚。
	TxModeSavepoint = tx.TxModeSavepoint
	// TxModeReuse 嵌套复用外层事务。
	TxModeReuse = tx.TxModeReuse
)

// SetDefaultTxMode 设置全局默认事务模式。
func SetDefaultTxMode(m TxMode) { tx.SetDefaultMode(m) }

// Tx 在事务中执行 fn。fn 返回 nil 提交，返回 error 回滚。
// 嵌套时按默认模式（或传入 mode）处理。db 应为 *sql.DB。
//
// fn 中的 From/Insert/Update/Delete 只要用同一个 db（裸 *sql.DB，或 fusion.Open/WrapDB 的句柄）
// 并传 fn 收到的 ctx，就自动走这个事务；ctx 里带着 A 库的事务却用 B 库执行时返回
// ErrTxCrossDatabase（见 tx.RunnerFor）。
func Tx(ctx context.Context, db *sql.DB, fn func(ctx context.Context) error) error {
	return tx.Tx(ctx, db, tx.DefaultMode(), fn)
}

// TxRunner 返回 ctx 里的当前事务（*sql.Tx）；不在事务中返回 nil。
// 用于必须在同一事务连接上执行的原生语句，例如 PostgreSQL 行级安全：
//
//	fusion.Tx(ctx, db, func(ctx context.Context) error {
//		_, err := fusion.TxRunner(ctx).ExecContext(ctx, "SET LOCAL app.store_id = $1", 7)
//		...
//	})
//
// 它返回的是标准库事务，绕过 fusion 的方言/日志，仅用于 fusion 没有覆盖的语句。
func TxRunner(ctx context.Context) tx.Runner { return tx.FromContext(ctx) }

// TxWithMode 同 Tx，但指定本次事务的模式（覆盖默认）。
func TxWithMode(ctx context.Context, db *sql.DB, mode TxMode, fn func(ctx context.Context) error) error {
	return tx.Tx(ctx, db, mode, fn)
}

// TxOption 配置事务的隔离级别/只读/死锁重试（函数式选项）。
type TxOption = tx.Option

// WithIsolation 设置事务隔离级别。
func WithIsolation(level sql.IsolationLevel) TxOption {
	return func(o *tx.Options) {
		if o.TxOptions == nil {
			o.TxOptions = &sql.TxOptions{}
		}
		o.TxOptions.Isolation = level
	}
}

// WithReadOnly 设置事务为只读。
func WithReadOnly() TxOption {
	return func(o *tx.Options) {
		if o.TxOptions == nil {
			o.TxOptions = &sql.TxOptions{}
		}
		o.TxOptions.ReadOnly = true
	}
}

// WithRetry 配置死锁/序列化失败时的重试。max 为最大重试次数（不含首次）。
// base/maxDelay 为退避初始/上限（≤0 时用默认 5ms/100ms）。
// 仅顶层事务重试；fn 必须幂等。
func WithRetry(max int, base, maxDelay time.Duration) TxOption {
	return func(o *tx.Options) {
		o.RetryDeadlocks = max
		o.RetryBaseDelay = base
		o.RetryMaxDelay = maxDelay
	}
}

// TxWith 在事务中执行 fn，支持隔离级别/只读/死锁重试（函数式选项）。
// 不传选项时等价于 Tx。示例：
//
//	fusion.TxWith(ctx, db,
//	    fusion.WithIsolation(sql.LevelSerializable),
//	    fusion.WithRetry(3, 5*time.Millisecond, 100*time.Millisecond),
//	    func(ctx context.Context) error { ... })
func TxWith(ctx context.Context, db *sql.DB, fn func(ctx context.Context) error, opts ...TxOption) error {
	o := &tx.Options{}
	for _, opt := range opts {
		opt(o)
	}
	return tx.TxWithOpts(ctx, db, tx.DefaultMode(), o, fn)
}

// --- 钩子（见 docs/DESIGN.md 钩子部分）---

// HookEvent 钩子事件类型。
type HookEvent = hook.Event

const (
	BeforeCreate = hook.BeforeCreate
	AfterCreate  = hook.AfterCreate
	BeforeUpdate = hook.BeforeUpdate
	AfterUpdate  = hook.AfterUpdate
	BeforeDelete = hook.BeforeDelete
	AfterDelete  = hook.AfterDelete
)

// HookFunc 钩子回调类型。
type HookFunc = hook.Func

// OnHook 为模型注册钩子，返回注销函数。modelPtr 应为指向模型的指针（如 (*User)(nil)）。
func OnHook(modelPtr any, event HookEvent, fn HookFunc) (unregister func()) {
	return hook.Register(modelPtr, event, fn)
}

// --- 日志与查询拦截（见 docs/DESIGN.md 日志部分）---

// QueryInfo 携带一次 SQL 执行的全部信息。
type QueryInfo = logging.QueryInfo

// QueryHook 查询拦截器类型。
type QueryHook = logging.QueryHook

// SetLogger 设置全局 slog.Logger。slog 可桥接 zap/zerolog/标准库。
// 传入 nil 等同于丢弃所有日志。
// 未调用时默认为 Level=Warn 的 stderr text logger（记慢查询和错误，SQL 需 Debug 级才看）。
func SetLogger(l *slog.Logger) { logging.SetLogger(l) }

// Logger 返回当前全局 logger。
func Logger() *slog.Logger { return logging.Logger() }

// AddQueryHook 注册查询拦截器，返回注销函数。
// 每个 SQL 执行完成后调用，可拿到 QueryInfo（含 SQL/参数/耗时/RowsAffected/错误），
// 供审计/慢查询/trace。
func AddQueryHook(h QueryHook) (unregister func()) { return logging.AddQueryHook(h) }

// SetSlowThreshold 设置慢查询阈值（默认 200ms）。超过则 Warn 级记录。
func SetSlowThreshold(d time.Duration) { logging.SetSlowThreshold(d) }

// NewDebugSQLHandler 创建面向调试的 slog.Handler，把每条查询日志渲染成
// 一行可直接复制粘贴到 SQL 工具执行的纯文本 SQL（不经过 slog 的引号转义，
// PG 双引号标识符 "user_id" 原样保留）。自带 SQL 组装，不依赖全局开关。
//
// 调试用法（临时替换全局 logger；生产保持默认结构化 handler 不变）：
//
//	fusion.SetLogger(slog.New(fusion.NewDebugSQLHandler(os.Stderr, slog.LevelDebug)))
func NewDebugSQLHandler(w io.Writer, level slog.Leveler) slog.Handler {
	return logging.NewDebugSQLHandler(w, level)
}

// AddSensitiveColumn 追加需脱敏的列名（大小写不敏感）。
// 日志中匹配列名对应的参数值会被替换为 "***"（避免 password/token 等进日志）。
// 默认已含 password/passwd/secret/token/api_key/access_token/refresh_token/private_key/credential。
func AddSensitiveColumn(names ...string) { logging.AddSensitiveColumn(names...) }

// SetSensitiveColumns 覆盖脱敏列名集合（传 nil 清空）。
func SetSensitiveColumns(names []string) { logging.SetSensitiveColumns(names) }

// SetRedactionEnabled 开关按列脱敏（默认开）。关闭后日志原样输出参数。
func SetRedactionEnabled(enabled bool) { logging.SetRedactionEnabled(enabled) }

// --- 关联注册（见 docs/DESIGN.md 决策 5、#2、#7）---
//
// 用回调式取字段（func(u *User) any { return &u.Posts }），完全类型安全零字符串。
// 注册一次后，Preload("Posts") 即可预加载。

// HasMany 注册一对多关联（如 User→Posts）。
//   - relField:  func(u *User) any { return &u.Posts }
//   - childFK:   func(p *Post) any { return &p.UID }（子表外键）
//   - parentRef: func(u *User) any { return &u.ID }（父主键）
func HasMany(relField, childFK, parentRef any) *relation.RelMeta {
	return relation.HasMany(relField, childFK, parentRef)
}

// HasOne 注册一对一关联。
func HasOne(relField, childFK, parentRef any) *relation.RelMeta {
	return relation.HasOne(relField, childFK, parentRef)
}

// BelongsTo 注册多对一关联（如 User→Dept）。
//   - relField:  func(u *User) any { return &u.Dept }
//   - parentFK:  func(u *User) any { return &u.DeptID }（父表外键）
//   - ref:       func(d *Dept) any { return &d.ID }（引用表主键）
func BelongsTo(relField, parentFK, ref any) *relation.RelMeta {
	return relation.BelongsTo(relField, parentFK, ref)
}

// ManyToMany 注册多对多关联（如 User↔Posts 经连接表）。
//   - relField:    func(u *User) any { return &u.Posts }
//   - joinLeftFK:  func(j *UserPost) any { return &j.UserID }
//   - joinRightFK: func(j *UserPost) any { return &j.PostID }
//   - parentRef:   func(u *User) any { return &u.ID }
//   - childRef:    func(p *Post) any { return &p.ID }
func ManyToMany(relField, joinLeftFK, joinRightFK, parentRef, childRef any) *relation.RelMeta {
	return relation.ManyToMany(relField, joinLeftFK, joinRightFK, parentRef, childRef)
}

// --- 集合复合查询（UNION/INTERSECT/EXCEPT）---
//
// 各入口接收同类型 T 的多个 *Query[T]，返回 *Compound[T]，可链式 .OrderBy/.Limit/.All。
// 所有 arm 列结构须一致；ORDER/LIMIT/OFFSET 作用于整体。

// Union 构造 UNION（去重）复合查询。
func Union[T any](first *query.Query[T], others ...*query.Query[T]) *query.Compound[T] {
	return query.Union(first, others...)
}

// UnionAll 构造 UNION ALL（不去重）。
func UnionAll[T any](first *query.Query[T], others ...*query.Query[T]) *query.Compound[T] {
	return query.UnionAll(first, others...)
}

// Intersect 构造 INTERSECT。
func Intersect[T any](first *query.Query[T], others ...*query.Query[T]) *query.Compound[T] {
	return query.Intersect(first, others...)
}

// Except 构造 EXCEPT。
func Except[T any](first *query.Query[T], others ...*query.Query[T]) *query.Compound[T] {
	return query.Except(first, others...)
}

// --- 灵活 Join + 投影 + 聚合（见 docs/DESIGN.md 决策 4）---

// JOIN 类型常量。
const (
	InnerJoin = "INNER"
	LeftJoin  = "LEFT"
	RightJoin = "RIGHT"
	FullJoin  = "FULL"
)

// SelectItem 投影项类型（col.SelectItem 的别名）。
type SelectItem = col.SelectItem

// Count 聚合函数（COUNT(*) 或 COUNT(col)）。
func Count[T any](c ...col.Col[T]) col.SelectItem { return col.Count[T](c...) }

// Sum 聚合函数。
func Sum[T any](c col.Col[T]) col.SelectItem { return col.Sum[T](c) }

// Avg 聚合函数。
func Avg[T any](c col.Col[T]) col.SelectItem { return col.Avg[T](c) }

// Min 聚合函数。
func Min[T any](c col.Col[T]) col.SelectItem { return col.Min[T](c) }

// Max 聚合函数。
func Max[T any](c col.Col[T]) col.SelectItem { return col.Max[T](c) }

// Scalar 把任意标量表达式作为投影项：列、参数、算术、函数、CASE、带参数的原始片段都可以
// （表达式类型是 expr.Scalar），须起别名（As）才能让 AllInto 按列名对上字段；
// 同一个值可以直接用在 GroupBy / OrderBy 里。
//
//	day := fusion.Scalar(expr.RawExpr("(? AT TIME ZONE ?)::date", expr.OwnCol(Apts.Proto.StartAt), tz)).As("day")
//	fusion.From(Apts, db).Select(day, fusion.SumOf(expr.OwnCol(Apts.Proto.Amount)).As("rev")).
//	    GroupBy(day).OrderBy(day.Asc()).AllInto(ctx, &rows)
func Scalar(v expr.Scalar) col.SelectItem { return col.Scalar(v) }

// CountDistinct 去重计数 COUNT(DISTINCT col)。
func CountDistinct[T any](c col.Col[T]) col.SelectItem { return col.CountDistinct[T](c) }

// CountOf 聚合 COUNT(表达式)。没有参数的 COUNT(*) 用 Count[T]()。
func CountOf(v expr.Scalar) col.SelectItem { return col.CountOf(v) }

// SumOf 聚合 SUM(表达式)：条件求和 / 条件计数把“只统计满足条件的行”写进 CASE，
// SumOf(expr.Case().When(cond, expr.Literal(1)).Else(expr.Literal(0)))。
func SumOf(v expr.Scalar) col.SelectItem { return col.SumOf(v) }

// AvgOf 聚合 AVG(表达式)。
func AvgOf(v expr.Scalar) col.SelectItem { return col.AvgOf(v) }

// MinOf 聚合 MIN(表达式)。
func MinOf(v expr.Scalar) col.SelectItem { return col.MinOf(v) }

// MaxOf 聚合 MAX(表达式)。
func MaxOf(v expr.Scalar) col.SelectItem { return col.MaxOf(v) }

// --- 窗口函数（必须配 .Over(partition, order)）---
// 用法：fusion.RowNumber().Over(nil, []string{"age DESC"}).As("rn")
//       fusion.Sum(Users.Proto.Salary).Over([]string{"dept_id"}, nil).As("dept_total")

// RowNumber 窗口函数 ROW_NUMBER()。须配 .Over。
func RowNumber() col.SelectItem { return col.RowNumber() }

// Rank 窗口函数 RANK()。
func Rank() col.SelectItem { return col.Rank() }

// DenseRank 窗口函数 DENSE_RANK()。
func DenseRank() col.SelectItem { return col.DenseRank() }

// Lag 窗口函数 LAG(col)（向前 1 行）。
func Lag[T any](c col.Col[T]) col.SelectItem { return col.Lag[T](c) }

// Lead 窗口函数 LEAD(col)（向后 1 行）。
func Lead[T any](c col.Col[T]) col.SelectItem { return col.Lead[T](c) }

// --- 子查询（见 docs/DESIGN.md）---
// 子查询接受 Query 对象（实现 SubqueryProvider），自动 build 子 SQL，
// 参数并入外层，占位符自动重写，零字符串硬编码。

// SubqueryProvider 子查询提供者接口（Query 实现）。
type SubqueryProvider = expr.SubqueryProvider

// Exists 生成 EXISTS 子查询表达式。
func Exists(sub SubqueryProvider) expr.Expr { return expr.Exists(sub) }

// NotExists 生成 NOT EXISTS 子查询表达式。
func NotExists(sub SubqueryProvider) expr.Expr { return expr.NotExists(sub) }

// InSubquery 生成 column IN (子查询) 表达式。column 是稳定的列引用（"表名.列名"，如 "jobs.id"），
// 子查询只 SELECT 这一列。配合 ForUpdateSkipLocked 可以一条语句认领队列任务（PostgreSQL）：
//
//	free := fusion.From(Jobs, db).Select(Jobs.Proto.ID.As("id")).Where(Jobs.Proto.OwnerID.IsNull()).
//	    OrderBy(Jobs.Proto.ID.Asc()).Limit(1).ForUpdateSkipLocked()
//	fusion.Update(Jobs, db, &Job{}).Where(fusion.InSubquery("jobs.id", free)).SetExpr(...).ExecReturning(ctx)
//
// MySQL 不允许在 UPDATE 的子查询里引用被更新的表（错误 1093），请用“先 SELECT … FOR UPDATE SKIP LOCKED 再 UPDATE”。
func InSubquery(column string, sub SubqueryProvider) expr.Expr { return expr.InSubquery(column, sub) }

// NotInSubquery 生成 column NOT IN (子查询) 表达式（用法同 InSubquery）。
func NotInSubquery(column string, sub SubqueryProvider) expr.Expr {
	return expr.NotInSubquery(column, sub)
}

// --- 反向迁移：数据库 schema 内省（见 docs） ---
//
// 运行时元数据路线：读数据库 → schema.Catalog（缓存），用于校验模型漂移、
// 从外键自动注册关联。不生成 .go 源码。详见 schema 包文档。

// Catalog 是数据库 schema 内省结果（表名 → Table）。
type Catalog = schema.Catalog

// SchemaTable 是单张表的数据库侧结构信息。
type SchemaTable = schema.Table

// LoadSchema 内省数据库 schema，构建 Catalog 缓存。
// tables 为空则内省当前 schema 下所有用户表。d 为方言（决定内省 SQL）。
// q 可为 *sql.DB 或 *sql.Tx（在事务内可重复读一致地内省）。
func LoadSchema(ctx context.Context, q Queryer, d dialect.Dialect, tables ...string) (*Catalog, error) {
	return schema.Load(ctx, q, d, tables...)
}

// SchemaDiff 描述一处模型与数据库 schema 的不一致。
type SchemaDiff = schema.Diff

// BindModel 比较已注册模型与数据库内省结果，返回差异列表（空=一致）。
// tab 为 fusion.Register 的返回值（如 Users），满足 meta.TableOf 接口。
func BindModel(cat *Catalog, tab meta.TableOf) []SchemaDiff {
	return schema.Bind(cat, tab)
}

// MustBind 同 BindModel，但有差异时 panic（启动期 fail-fast，抓模型/schema 漂移）。
func MustBind(cat *Catalog, tab meta.TableOf) {
	mustBind(schema.Bind(cat, tab), tab)
}

// BindOptions 控制 BindModelWith 的比对项（如可空性）。
type BindOptions = schema.Options

// BindModelWith 同 BindModel，并按 opts 追加比对项：
//
//	fusion.BindModelWith(cat, Users, fusion.BindOptions{Nullable: true})
//
// 可空性比对只报有损的方向（库列允许 NULL、模型却用非指针 Col[T] 接收）。
func BindModelWith(cat *Catalog, tab meta.TableOf, opts BindOptions) []SchemaDiff {
	return schema.BindWith(cat, tab, opts)
}

// MustBindWith 同 BindModelWith，但有差异时 panic。
func MustBindWith(cat *Catalog, tab meta.TableOf, opts BindOptions) {
	mustBind(schema.BindWith(cat, tab, opts), tab)
}

func mustBind(diffs []SchemaDiff, tab meta.TableOf) {
	if len(diffs) > 0 {
		panic(fmt.Sprintf("fusion: schema/model drift detected for %s:\n%s",
			tab.ModelMeta().Type.String(), formatDiffs(diffs)))
	}
}

// AutoRegisterRelations 扫描 Catalog 外键，自动注册未手动声明的关联（手动优先）。
//   - 从外键推断 belongs_to（子表）+ has_many（引用表），按命名约定匹配模型字段。
//   - 手写 relation.HasMany/BelongsTo 已注册的关联不被覆盖。
//   - DB 无外键时 no-op，完全靠手写关联。
//
// 注册后即可 Preload（如 posts.dept_id → depts.id，自动等价于
// fusion.BelongsTo(...)/fusion.HasMany(...)）。
func AutoRegisterRelations(cat *Catalog) {
	schema.AutoRegisterRelations(cat)
}

// formatDiffs 把 Diff 列表格式化为多行字符串。
func formatDiffs(diffs []SchemaDiff) string {
	out := ""
	for _, d := range diffs {
		out += fmt.Sprintf("  [%s] %s: %s\n", d.Kind, d.Table, d.Detail)
	}
	return out
}

// Queryer 是 LoadSchema 所需的最小查询接口（*sql.DB / *sql.Tx 满足）。
type Queryer = schema.Queryer
