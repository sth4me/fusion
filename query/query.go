// Package query 提供类型安全的查询构建器 Query[T]。
//
// Query[T] 通过链式调用配置 Where/OrderBy/Limit/Offset，最终 All/One 执行查询
// 并扫描进 []T。字段引用通过 col.Col[T] 的描述符方法（Eq/Gt/Asc 等）实现。
//
// 详见 docs/DESIGN.md 决策 1、2、3。
package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/sth4me/fusion/builder"
	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/logging"
	"github.com/sth4me/fusion/meta"
	"github.com/sth4me/fusion/relation"
	"github.com/sth4me/fusion/scan"
	"github.com/sth4me/fusion/tx"
)

// 查询无结果：One() 查无结果直接返回标准库 sql.ErrNoRows，fusion 不另造 sentinel。
// 用 errors.Is(err, sql.ErrNoRows) 判断即可（标准库惯用法）。

// ErrStopIterate 由 Iterate 的回调返回，表示“读够了，正常提前结束”（不算错误）。
var ErrStopIterate = errors.New("fusion: stop iteration")

// Query 是 SELECT 查询构建器。
//
// Query 是可变的构建器，不应在多个 goroutine 间共享同一个实例；需要基于同一个
// 基础查询派生多条查询时用 Clone。
type Query[T any] struct {
	table  *meta.Table[T]
	d      dialect.Dialect
	execer queryExecer

	where    expr.Expr
	orders   []builder.OrderItem
	limit    int
	offset   int
	preloads []string // 要预加载的关联字段名（点号路径）

	selectCols []builder.SelectItem // 投影列（空则整表）
	joins      []builder.JoinSpec   // JOIN 子句
	groupBy    []builder.GroupItem  // GROUP BY
	having     expr.Expr            // HAVING
	distinct   bool
	alias      string            // 主表别名（Join/投影场景需要）
	lockClause string            // 锁子句（FOR UPDATE 等）
	ctes       []builder.CTESpec // WITH 子句（CTE）
	unscoped   bool              // true=跳过软删除自动过滤（查询含已删除行）

	// err 是构造期就确定会失败的原因（如 PreloadRel 的回调与查询模型不一致），执行时返回。
	err error
}

// QueryExecer 抽象执行 SQL 的能力（*sql.DB 或 *sql.Tx 都满足）。
type QueryExecer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// queryExecer 是 QueryExecer 的包内别名。
type queryExecer = QueryExecer

// normalizeExecer 让直接传进来的裸 *sql.DB 也具备事务感知：
// ctx 里带着同一个库的事务时自动走事务（见 tx.Execer）。其它实现原样使用。
func normalizeExecer(execer queryExecer) queryExecer {
	switch x := execer.(type) {
	case *sql.DB:
		return tx.WrapDB(x)
	case nil:
		return tx.WrapRunner(nil)
	}
	return execer
}

// requireTable 拦住 nil 的 *meta.Table：Register 之前 Table 变量是 nil（常见于启动时忘了调
// model.RegisterAll），带着它构造查询只会在很深的地方空指针 panic。这里在构造处就指出原因。
func requireTable[T any](t *meta.Table[T]) {
	if t == nil || t.Meta == nil {
		panic("fusion: nil *meta.Table — the table variable was not assigned; " +
			"call fusion.Register[T](\"table\") (e.g. in model.RegisterAll) before using it")
	}
}

// New 构造一个绑定到 table、通过 execer 执行的 Query。
func New[T any](table *meta.Table[T], d dialect.Dialect, execer queryExecer) *Query[T] {
	requireTable(table)
	return &Query[T]{table: table, d: d, execer: normalizeExecer(execer)}
}

// Where 追加 WHERE 条件（仅接受 Expr，见决策2）。多次调用按 AND 叠加
// （等价于 Where(c1.And(c2))）；布尔逻辑仍由表达式构建器负责。
func (q *Query[T]) Where(e expr.Expr) *Query[T] {
	q.where = q.where.And(e)
	return q
}

// OrderBy 追加排序子句（col.Order，即 Col.Asc()/Desc() 的返回值）。
func (q *Query[T]) OrderBy(orders ...builder.OrderItem) *Query[T] {
	q.orders = append(q.orders, orders...)
	return q
}

// Limit 设置 LIMIT。
func (q *Query[T]) Limit(n int) *Query[T] {
	q.limit = n
	return q
}

// Offset 设置 OFFSET。
func (q *Query[T]) Offset(n int) *Query[T] {
	q.offset = n
	return q
}

// Preload 添加要预加载的关联字段名（eager loading，IN 批量策略避免 N+1）。
// 可多次调用加载多个关联；支持点号嵌套路径（如 "Posts.Comments"，每一层一次 IN 批量，
// 查询次数只等于路径长度）。不调用则不查关联（默认行为，见文档决策 7）。
//
// 关联名写字符串，写错要到执行时才报“relation not registered”；
// 想在构造期就拿到类型安全请用 PreloadRel。
func (q *Query[T]) Preload(fieldNames ...string) *Query[T] {
	q.preloads = append(q.preloads, fieldNames...)
	return q
}

// PreloadRel 是 Preload 的类型安全版：用取字段的回调声明要预加载的关联，
// 关联名由字段名推出，写错字段名在编译期就能发现。
//
// 一个回调声明一段；多个回调依次声明嵌套路径：
//
//	fusion.From(Users, db).
//	    PreloadRel(func(u *User) any { return &u.Posts }, func(p *Post) any { return &p.Comments }).
//	    All(ctx) // 等价于 Preload("Posts.Comments")
//
// 回调与查询模型对不上时，All/One 返回错误（不是 panic）。
func (q *Query[T]) PreloadRel(pickers ...any) *Query[T] {
	if q.err != nil || len(pickers) == 0 {
		return q
	}
	names := make([]string, 0, len(pickers))
	var owner reflect.Type
	for k, p := range pickers {
		ref, err := relation.ResolveField(p)
		if err != nil {
			q.err = fmt.Errorf("fusion: PreloadRel: picker #%d: %w", k+1, err)
			return q
		}
		if k == 0 {
			if ref.OwnerType != q.table.Meta.Type {
				q.err = fmt.Errorf("fusion: PreloadRel: picker #%d reads %s.%s but the query is on %s",
					k+1, ref.OwnerType, ref.Name, q.table.Meta.Type)
				return q
			}
		} else if prev := relation.Lookup(owner, names[k-1]); prev != nil && prev.ChildType != nil && prev.ChildType != ref.OwnerType {
			// 上一段关联尚未注册时留到执行期，由 PreloadPath 统一报“relation not registered”。
			q.err = fmt.Errorf("fusion: PreloadRel: picker #%d reads %s.%s, but %s.%s loads %s",
				k+1, ref.OwnerType, ref.Name, prev.ParentType, names[k-1], prev.ChildType)
			return q
		}
		owner = ref.OwnerType
		names = append(names, ref.Name)
	}
	q.preloads = append(q.preloads, strings.Join(names, "."))
	return q
}

// Select 设置投影列（灵活 Join / 聚合查询用）。配合 AllInto 扫描进投影结构体。
func (q *Query[T]) Select(items ...builder.SelectItem) *Query[T] {
	q.selectCols = append(q.selectCols, items...)
	return q
}

// Join 添加 JOIN 子句。kind 为 "INNER"/"LEFT"/"RIGHT"/"FULL"，
// joinedTable 为已注册的 Table（TableOf 接口，如 Depts），alias 为连接表别名，
// on 为 EqCol 组成的 ON 条件。
//
// 并发安全：列引用用稳定表名（注册时确定），别名在 render 时由 builder 映射替换。
// on 可在任意时刻构造（无需先 As），因为 ref() 始终返回 "表名.列名"。
//
// 用法：
//
//	fusion.From(Users, db).As("u").
//	    Join(fusion.InnerJoin, Depts, "d", Users.Proto.DeptID.EqCol(Depts.Proto.ID))
func (q *Query[T]) Join(kind string, joinedTable meta.TableOf, alias string, on expr.Expr) *Query[T] {
	q.joins = append(q.joins, builder.JoinSpec{
		Kind:  kind,
		Table: joinedTable.ModelMeta().Table,
		Alias: alias,
		On:    on,
	})
	return q
}

// GroupBy 添加 GROUP BY 列引用。
func (q *Query[T]) GroupBy(items ...builder.GroupItem) *Query[T] {
	q.groupBy = append(q.groupBy, items...)
	return q
}

// Having 追加 HAVING 条件（聚合后的过滤）。多次调用按 AND 叠加（与 Where 一致）。
func (q *Query[T]) Having(e expr.Expr) *Query[T] {
	q.having = q.having.And(e)
	return q
}

// Distinct 设置去重。
func (q *Query[T]) Distinct() *Query[T] {
	q.distinct = true
	return q
}

// Unscoped 关闭软删除自动过滤：查询结果包含已软删除的行。
// 仅对声明了 col.SoftDelete 字段的模型生效；普通模型无影响。
func (q *Query[T]) Unscoped() *Query[T] {
	q.unscoped = true
	return q
}

// ForUpdate 加 FOR UPDATE 锁子句（事务内悲观锁）。SQLite 不支持行锁，执行时返回错误。
func (q *Query[T]) ForUpdate() *Query[T] {
	q.lockClause = "FOR UPDATE"
	return q
}

// ForShare 加 FOR SHARE 锁子句。
func (q *Query[T]) ForShare() *Query[T] {
	q.lockClause = "FOR SHARE"
	return q
}

// ForUpdateNoWait 加 FOR UPDATE NOWAIT（锁失败立即报错）。
func (q *Query[T]) ForUpdateNoWait() *Query[T] {
	q.lockClause = "FOR UPDATE NOWAIT"
	return q
}

// ForUpdateSkipLocked 加 FOR UPDATE SKIP LOCKED：已经被别的事务锁住的行直接跳过，不等待。
// 典型用途是从队列里认领一条——多个 worker 并发执行同一条 LIMIT 1 的查询，各拿到不同的行：
//
//	fusion.From(Jobs, db).Where(Jobs.Proto.Owner.IsNull()).
//	    OrderBy(Jobs.Proto.CreatedAt.Asc()).Limit(1).ForUpdateSkipLocked().One(ctx)
//
// PostgreSQL 8.1+ / MySQL 8.0+ / MariaDB 10.6+。SQLite 没有行锁，执行时返回错误。
func (q *Query[T]) ForUpdateSkipLocked() *Query[T] {
	q.lockClause = "FOR UPDATE SKIP LOCKED"
	return q
}

// As 设置主表别名（仅存到 Query 实例，render 时由 builder 用 表名→别名 映射替换）。
// 不修改全局 Proto，并发安全。Join/聚合场景需要 As 才能在 SQL 输出表别名。
func (q *Query[T]) As(alias string) *Query[T] {
	q.alias = alias
	return q
}

// With 附加一个 CTE（WITH 子句）。可多次调用附加多个。
// name 为 CTE 名（主查询/递归中用 name 引用）；sqlStr 为 CTE 体（占位符用 ?，参数在 args）；
// recursive=true 时整体渲染为 WITH RECURSIVE；columns 可选（CTE 列名列表）。
// CTE 体的参数并入外层，占位符自动重写。
func (q *Query[T]) With(name, sqlStr string, args []any, recursive bool, columns ...string) *Query[T] {
	q.ctes = append(q.ctes, builder.CTESpec{
		Name:      name,
		Recursive: recursive,
		Columns:   columns,
		SQL:       sqlStr,
		Args:      args,
	})
	return q
}

// Clone 返回查询的独立副本：之后在副本上追加的 Where/OrderBy/Preload 等都不影响原查询。
// 用于从同一个基础查询派生多条查询；表达式树本身不可变，副本之间可以安全地各自使用
// （但同一个 Query 实例仍不能被多个 goroutine 同时修改）。
func (q *Query[T]) Clone() *Query[T] {
	c := *q
	c.orders = append([]builder.OrderItem(nil), q.orders...)
	c.preloads = append([]string(nil), q.preloads...)
	c.selectCols = append([]builder.SelectItem(nil), q.selectCols...)
	c.joins = append([]builder.JoinSpec(nil), q.joins...)
	c.groupBy = append([]builder.GroupItem(nil), q.groupBy...)
	c.ctes = append([]builder.CTESpec(nil), q.ctes...)
	return &c
}

// buildSelectQuery 把 Query 的字段组装成 builder.SelectQuery。
// 若模型有软删除字段且未 Unscoped，自动追加 WHERE deleted_at IS NULL。
func (q *Query[T]) buildSelectQuery() builder.SelectQuery {
	where := q.where
	if !q.unscoped {
		where = where.And(builder.SoftDeleteFilter(q.table.Meta))
	}
	return builder.SelectQuery{
		Alias:      q.alias,
		SelectCols: q.selectCols,
		Joins:      q.joins,
		Where:      where,
		GroupBy:    q.groupBy,
		Having:     q.having,
		Orders:     q.orders,
		Distinct:   q.distinct,
		Limit:      q.limit,
		Offset:     q.offset,
		LockClause: q.lockClause,
		CTEs:       q.ctes,
	}
}

// validate 返回构造期就确定的问题，以及方言层面肯定执行不了的配置。
func (q *Query[T]) validate() error {
	if q.err != nil {
		return q.err
	}
	if q.lockClause != "" && q.d.Name() == "sqlite" {
		return fmt.Errorf("fusion: SQLite 不支持 %s（SQLite 的写事务本身串行，没有行级锁）；需要排队写入请在应用层加锁或改用 PostgreSQL/MySQL", q.lockClause)
	}
	return nil
}

// execLog 记一条语句的执行上下文；执行完成后调 done 记日志（成败都记）。
type execLog struct {
	ctx   context.Context // 已带上执行器的日志覆盖（见 logging.CtxFrom）
	op    string
	sql   string
	args  []any
	start time.Time
}

func beginLog(ctx context.Context, execer any, op, sqlStr string, args []any) *execLog {
	return &execLog{ctx: logging.CtxFrom(ctx, execer), op: op, sql: sqlStr, args: args, start: time.Now()}
}

func (l *execLog) done(rows int64, err error) {
	logging.LogQuery(l.ctx, logging.QueryInfo{
		Op: l.op, SQL: l.sql, Args: l.args,
		Duration: time.Since(l.start), RowsAffected: rows, Err: err,
	})
}

func (q *Query[T]) log(ctx context.Context, sqlStr string, args []any) *execLog {
	return beginLog(ctx, q.execer, "SELECT", sqlStr, args)
}

// queryRows 执行 SELECT；出错时记日志并带上 SQL 片段返回。
func (q *Query[T]) queryRows(ctx context.Context, sqlStr string, args []any) (*sql.Rows, *execLog, error) {
	l := q.log(ctx, sqlStr, args)
	rows, err := q.execer.QueryContext(l.ctx, sqlStr, args...)
	if err != nil {
		l.done(0, err)
		return nil, l, fmt.Errorf("fusion: query: %w (sql=%s)", err, sqlStr)
	}
	return rows, l, nil
}

// AllInto 执行查询，扫描进 out 指向的 []V 切片（投影结构体）。
// 用于灵活 Join / 聚合查询的结果承载（V 是自定义投影结构体，非模型 T）。
// V 已注册则用注册元数据；未注册则按结构体现场分析（不必为了投影去 Register）。
// 结果集里 V 没有对应字段的列被丢弃；V 的普通 Go 字段（非 col.Col）也能直接接收。
func (q *Query[T]) AllInto(ctx context.Context, out any) error {
	if err := q.validate(); err != nil {
		return err
	}
	rv := reflect.ValueOf(out)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return fmt.Errorf("fusion: AllInto requires *[]V, got nil")
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Slice || !rv.CanSet() {
		return fmt.Errorf("fusion: AllInto requires *[]V, got %T", out)
	}
	elemType := rv.Type().Elem()
	m, err := meta.AnalyzeType(elemType)
	if err != nil {
		return fmt.Errorf("fusion: AllInto: %w", err)
	}

	sq := q.buildSelectQuery()
	sqlStr, args := builder.BuildSELECT(q.table.Meta, sq, q.d)
	rows, l, err := q.queryRows(ctx, sqlStr, args)
	if err != nil {
		return err
	}
	defer rows.Close()
	result, scanErr := scan.AllRaw(rows, m, elemType)
	var n int64
	if result != nil {
		n = int64(reflect.ValueOf(result).Len())
	}
	l.done(n, scanErr)
	if scanErr != nil {
		return scanErr
	}
	rv.Set(reflect.ValueOf(result))
	return nil
}

// All 执行查询，扫描进 []T。
func (q *Query[T]) All(ctx context.Context) ([]T, error) {
	if err := q.validate(); err != nil {
		return nil, err
	}
	sq := q.buildSelectQuery()
	sqlStr, args := builder.BuildSELECT(q.table.Meta, sq, q.d)

	rows, l, err := q.queryRows(ctx, sqlStr, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result, scanErr := scan.All[T](rows, q.table.Meta)
	// 显式 Close rows，释放连接（连接池只有 1 个连接时 Preload 子查询才能拿到连接）
	_ = rows.Close()
	l.done(int64(len(result)), scanErr)
	if scanErr != nil {
		return result, scanErr
	}
	// Preload 回填（IN 批量，避免 N+1）
	if len(q.preloads) > 0 {
		if err := q.runPreloads(l.ctx, result); err != nil {
			return result, err
		}
	}
	return result, nil
}

// runPreloads 对 result 执行所有已配置的 Preload。
// 支持点号路径嵌套（如 "Posts.Comments"），逐层批量预加载。
func (q *Query[T]) runPreloads(ctx context.Context, result []T) error {
	for _, field := range q.preloads {
		path := strings.Split(field, ".")
		// 传切片指针使元素可寻址（Preload 内部反射回填字段）
		if err := relation.PreloadPath(ctx, q.execer, q.d, &result, path); err != nil {
			return fmt.Errorf("fusion: Preload %q: %w", field, err)
		}
	}
	return nil
}

// One 执行查询，返回第一行（自动加 LIMIT 1）。无结果返回 sql.ErrNoRows。
// 复用 buildSelectQuery 以保留 Alias/Join/SelectCols/GroupBy/Having/LockClause
// （否则 ForUpdate().One() 会静默丢锁、As().Join().One() 会丢 join）。
func (q *Query[T]) One(ctx context.Context) (T, error) {
	var zero T
	if err := q.validate(); err != nil {
		return zero, err
	}
	sq := q.buildSelectQuery()
	sq.Limit = 1 // 在值拷贝上覆盖，不动原 Query 状态
	sqlStr, args := builder.BuildSELECT(q.table.Meta, sq, q.d)

	rows, l, err := q.queryRows(ctx, sqlStr, args)
	if err != nil {
		return zero, err
	}
	defer rows.Close()
	result, scanErr := scan.One[T](rows, q.table.Meta)
	rowsN := int64(1)
	if scanErr != nil {
		rowsN = 0
	}
	_ = rows.Close()
	l.done(rowsN, scanErr)
	if scanErr != nil {
		// 查无结果：scan 返回 sql.ErrNoRows（标准库 sentinel，fusion 不另造）。
		// 用 errors.Is(err, sql.ErrNoRows) 判断。
		return result, scanErr
	}
	// Preload 回填（单实体包成切片）
	if len(q.preloads) > 0 {
		single := []T{result}
		if err := q.runPreloads(l.ctx, single); err != nil {
			return result, err
		}
		result = single[0]
	}
	return result, nil
}

// Iterate 逐行流式处理：每读到一行就调用 fn，内存中只保留当前行（大结果集导出、批处理用）。
//
//   - fn 返回 error 立即停止并返回该错误；返回 io.EOF 或 ErrStopIterate 视为正常提前结束，返回 nil。
//   - 查询本身出错（含迭代中途的扫描错误、连接中断）以 error 返回，不会静默截断成“少了几行”。
//   - 不能与 Preload 同时使用：流式读取无法边读边回填关联，配置了 Preload 的查询调用 Iterate
//     直接返回错误（以前是静默忽略，关联处于“未加载”状态）。需要关联请用 All，
//     或去掉 Preload 后按主键分段（Where(pk > last).Limit(n)）自己驱动。
//
// 迭代期间结果集占着一个连接：连接池上限设为 1 时，不要在 fn 里再发查询。
func (q *Query[T]) Iterate(ctx context.Context, fn func(T) error) error {
	if err := q.validate(); err != nil {
		return err
	}
	if len(q.preloads) > 0 {
		return fmt.Errorf("fusion: Iterate 不支持 Preload（流式读取无法边读边回填关联，%q 不会被加载）；"+
			"需要关联请用 All，或去掉 Preload 后按主键分段自己驱动", q.preloads[0])
	}
	if fn == nil {
		return fmt.Errorf("fusion: Iterate: fn is nil")
	}
	sq := q.buildSelectQuery()
	sqlStr, args := builder.BuildSELECT(q.table.Meta, sq, q.d)
	rows, l, err := q.queryRows(ctx, sqlStr, args)
	if err != nil {
		return err
	}
	defer rows.Close()

	cur, err := scan.NewCursor[T](rows, q.table.Meta)
	if err != nil {
		l.done(0, err)
		return err
	}
	var n int64
	for cur.Next() {
		if err := fn(cur.Get()); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, ErrStopIterate) {
				l.done(n, nil)
				return nil
			}
			l.done(n, nil)
			return err
		}
		n++
	}
	l.done(n, cur.Err())
	return cur.Err()
}

// SubquerySQL 生成子查询 SQL（不含外层括号）+ 参数，供 EXISTS/IN 子查询用。
// 实现 expr.SubqueryProvider。占位符由外层 render 时重写（参数并入外层）。
func (q *Query[T]) SubquerySQL() (string, []any) {
	sq := q.buildSelectQuery()
	return builder.BuildSubquerySQL(q.table.Meta, sq, q.d)
}

// Count 执行 COUNT 查询，返回“这条查询会返回多少行”：
//   - 普通查询：SELECT COUNT(*) FROM ... WHERE ...（带 JOIN 时数的是连接后的行数）。
//   - 带 GROUP BY / DISTINCT 的查询：原查询返回的是分组/去重后的行，Count 把它包成
//     子查询再数，返回组数/去重后的行数（LIMIT/OFFSET 照常生效，ORDER BY 被忽略）。
//
// 两种情况都保留 Where/Join/软删除过滤，去掉锁子句。
func (q *Query[T]) Count(ctx context.Context) (int64, error) {
	if err := q.validate(); err != nil {
		return 0, err
	}
	sq := q.buildSelectQuery()
	sq.Orders = nil
	sq.LockClause = ""

	var sqlStr string
	var args []any
	if len(sq.GroupBy) > 0 || sq.Distinct {
		// 有 LIMIT/OFFSET 时排序决定“落在窗口里的是哪些行”，要保留；没有窗口时排序对行数无影响。
		if sq.Limit > 0 || sq.Offset > 0 {
			sq.Orders = q.orders
		}
		inner, innerArgs := builder.BuildSELECT(q.table.Meta, sq, q.d)
		sqlStr = "SELECT COUNT(*) FROM (" + inner + ") AS " + q.d.QuoteIdent("_fusion_count")
		args = innerArgs
	} else {
		sq.SelectCols = []builder.SelectItem{col.Count[int64]()}
		sq.Limit = 0
		sq.Offset = 0
		sqlStr, args = builder.BuildSELECT(q.table.Meta, sq, q.d)
	}

	l := q.log(ctx, sqlStr, args)
	rows, err := q.execer.QueryContext(l.ctx, sqlStr, args...)
	if err != nil {
		l.done(0, err)
		return 0, fmt.Errorf("fusion: count: %w (sql=%s)", err, sqlStr)
	}
	defer rows.Close()
	var n int64
	if !rows.Next() {
		err = rows.Err()
		if err == nil {
			err = sql.ErrNoRows
		}
		l.done(0, err)
		return 0, fmt.Errorf("fusion: count: %w (sql=%s)", err, sqlStr)
	}
	if err := rows.Scan(&n); err != nil {
		l.done(0, err)
		return 0, fmt.Errorf("fusion: count: %w (sql=%s)", err, sqlStr)
	}
	l.done(1, nil)
	return n, nil
}

// 编译期断言：col.Order 实现 builder.OrderItem
var _ builder.OrderItem = col.Order{}
