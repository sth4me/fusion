package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/sth4me/fusion/builder"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/hook"
	"github.com/sth4me/fusion/meta"
	"github.com/sth4me/fusion/tx"
)

var (
	// ErrExpectAffectedMismatch 期望受影响行数不符（乐观锁冲突，见 Updater/Deleter.ExpectAffected）。
	// 调用方可用 errors.Is 识别并发冲突，映射为业务错误（如 409/400）。
	//
	// 注意 MySQL 默认按“实际发生变化的行数”计数：UPDATE 写入了与原值相同的数据时 RowsAffected
	// 为 0，会被判为不符。需要按“匹配到的行数”计数时在 DSN 里加 clientFoundRows=true。
	ErrExpectAffectedMismatch = errors.New("fusion: affected rows mismatch (optimistic lock conflict)")

	// ErrMissingWhereClause 表示不带条件的全表 DELETE 被护栏拦截（见 Deleter.AllRows）。
	ErrMissingWhereClause = errors.New("fusion: WHERE conditions required for delete (call .AllRows() to delete every row deliberately)")
)

// reflectValueElem 解引用 ptr 到 elem Value。
func reflectValueElem(ptr any) reflect.Value {
	rv := reflect.ValueOf(ptr)
	for rv.Kind() == reflect.Ptr {
		rv = rv.Elem()
	}
	return rv
}

// allColumnNames 返回模型全部物理列名（排除关联），按声明顺序。
func allColumnNames(m *meta.ModelMeta) []string {
	out := make([]string, 0, len(m.Columns))
	for _, f := range m.Columns {
		out = append(out, f.Column)
	}
	return out
}

// unsetPKCols 返回 provided 里没有出现的主键列。
func unsetPKCols(m *meta.ModelMeta, provided []string) []string {
	has := make(map[string]bool, len(provided))
	for _, c := range provided {
		has[c] = true
	}
	var out []string
	for _, pk := range m.PrimaryKeyColumns() {
		if !has[pk] {
			out = append(out, pk)
		}
	}
	return out
}

// checkColumn 校验列名是模型的真实列（空名/拼错都在发 SQL 之前报出来）。
// MySQL 的 ON DUPLICATE KEY UPDATE 不写冲突列，拼错的列名数据库根本看不到，只能靠这里拦。
func checkColumn(m *meta.ModelMeta, col, what string) error {
	if col == "" {
		return fmt.Errorf("fusion: %s: column name is empty (pass a column from the registered table's Proto, e.g. Users.Proto.Email, not from a hand-made instance)", what)
	}
	if m.FieldByColumn(col) == nil {
		return fmt.Errorf("fusion: %s: unknown column %q on table %s", what, col, m.Table)
	}
	return nil
}

// colNamesFromPickers 把列描述符转成列名，并校验它们属于当前模型。
func (i *Inserter[T]) colNames(cols []expr.ColumnRef, what string) []string {
	out := make([]string, len(cols))
	for k, c := range cols {
		out[k] = c.ColName()
		if tn := c.TableName(); tn != "" && tn != i.table.Meta.Table {
			i.err = fmt.Errorf("fusion: %s: column %q belongs to table %s, not %s", what, c.ColName(), tn, i.table.Meta.Table)
			return nil
		}
	}
	return out
}

// ------------------------------------------------------------------
// INSERT
// ------------------------------------------------------------------

// Inserter 是 INSERT 语句构建器。
type Inserter[T any] struct {
	table  *meta.Table[T]
	d      dialect.Dialect
	execer queryExecer

	// 单条插入目标。
	target *T
	// 批量插入目标（非空时走批量路径）。
	targets []*T
	// batch 为 true 表示这是批量 Inserter（即使 targets 为空/nil，报错也按批量语境）。
	batch bool
	// Upsert 配置。
	doUpsert       bool
	conflictFields []string
	updateFields   []string
	// conflictSets 自定义 SET 表达式（非空时覆盖 updateFields 的覆盖语义）。
	conflictSets []builder.UpsertSet
	// doNothing 为 true 时渲染“冲突即忽略”（ON CONFLICT ... DO NOTHING）。
	doNothing bool
	// returnAll 为 true 时把数据库里的整行回填进 target（见 ReturnAll）。
	returnAll bool

	// err 是构造期就确定会失败的原因（如传了别的表的列），执行时返回。
	err error
}

// NewInsert 构造单条 Inserter。
func NewInsert[T any](t *meta.Table[T], d dialect.Dialect, execer queryExecer, target *T) *Inserter[T] {
	requireTable(t)
	return &Inserter[T]{table: t, d: d, execer: normalizeExecer(execer), target: target}
}

// NewInsertBatch 构造批量 Inserter。
func NewInsertBatch[T any](t *meta.Table[T], d dialect.Dialect, execer queryExecer, targets []*T) *Inserter[T] {
	requireTable(t)
	return &Inserter[T]{table: t, d: d, execer: normalizeExecer(execer), targets: targets, batch: true}
}

// Batch 设置批量目标（覆盖单条 target）。
func (i *Inserter[T]) Batch(targets []*T) *Inserter[T] {
	i.targets = targets
	i.target = nil
	i.batch = true
	return i
}

// OnConflict 配置 UPSERT 冲突目标与更新列（字段列名）。
// 冲突时执行覆盖语义：col = excluded.col（PG/SQLite）/ col = VALUES(col)（MySQL）。
//
// 冲突目标与更新列建议改用类型化的写法，列名来自字段描述符，不必手写字符串：
//
//	OnConflictCols(Users.Proto.Email).DoUpdate(Users.Proto.Name, Users.Proto.Age)
func (i *Inserter[T]) OnConflict(conflictCols, updateCols []string) *Inserter[T] {
	i.doUpsert = true
	i.conflictFields = conflictCols
	i.updateFields = updateCols
	i.conflictSets = nil // 互斥：OnConflict 覆盖 OnConflictSet
	i.doNothing = false  // 互斥：OnConflict 覆盖 DoNothing
	return i
}

// OnConflictDoNothing 配置 UPSERT 的“冲突即忽略”（INSERT ... ON CONFLICT (...) DO NOTHING）。
// 存在冲突时静默跳过，不报错、不覆盖。语义：幂等写入（重复请求/并发初始化不重复创建）。
// 与 OnConflict/OnConflictSet 互斥：后调的覆盖前者。conflictCols 可为空（任意唯一约束冲突都忽略）。
//
// MySQL 不支持 DO NOTHING（无对应语法；INSERT IGNORE 忽略所有错误而非仅唯一键冲突，
// 语义不等价）。MySQL 下调用返回 error：Exec 时校验方言后报错，需要时用 Raw 兜底。
//
// 用法：engine.Insert(Roles, &r).OnConflictDoNothing([]string{"role_code"}).Exec(ctx)
func (i *Inserter[T]) OnConflictDoNothing(conflictCols []string) *Inserter[T] {
	i.doUpsert = true
	i.conflictFields = conflictCols
	i.updateFields = nil // 互斥：DO NOTHING 无 SET
	i.conflictSets = nil // 互斥
	i.doNothing = true
	return i
}

// OnConflictSet 配置 UPSERT 冲突目标与自定义 SET 表达式（支持累加/算术等）。
// 与 OnConflict 互斥：后调的覆盖前者。
//
// 用法（库存累加：冲突时 available = stocks.available + excluded.available）：
//
//	engine.Insert(Stocks, po).
//	    OnConflictSet(
//	        []string{"sku_id", "location_id"},
//	        []builder.UpsertSet{
//	            {Col: "available", Value: expr.Add(expr.Column("stocks", "available"), expr.Excluded("available"))},
//	            {Col: "version",   Value: expr.Add(expr.Column("stocks", "version"), expr.Literal(1))},
//	        },
//	    ).Exec(ctx)
//
// Col 接收裸列名（自动引用），conflictCols 同 OnConflict 也是裸列名。
func (i *Inserter[T]) OnConflictSet(conflictCols []string, sets []builder.UpsertSet) *Inserter[T] {
	i.doUpsert = true
	i.conflictFields = conflictCols
	i.updateFields = nil // 互斥
	i.conflictSets = sets
	i.doNothing = false // 互斥：OnConflictSet 覆盖 DoNothing
	return i
}

// OnConflictCols 是类型化的冲突目标：直接传字段描述符，不必手写列名。
// 之后接一个动作：DoUpdate（覆盖）、DoUpdateSet（表达式）或 DoNothing（忽略）。
//
//	engine.Insert(Stocks, &s).
//	    OnConflictCols(Stocks.Proto.SkuID, Stocks.Proto.LocationID).
//	    DoUpdateSet(builder.SetExprOf(Stocks.Proto.Qty,
//	        expr.Add(expr.OwnCol(Stocks.Proto.Qty), expr.ExcludedCol(Stocks.Proto.Qty)))).
//	    Exec(ctx)
//
// MySQL 不需要冲突列（ON DUPLICATE KEY 自动判定），传了也会被忽略——但仍建议传，
// 这样同一段代码在三种库上语义一致，列名拼错也能在发 SQL 前被发现。
func (i *Inserter[T]) OnConflictCols(cols ...expr.ColumnRef) *Inserter[T] {
	names := i.colNames(cols, "OnConflictCols")
	if i.err != nil {
		return i
	}
	i.doUpsert = true
	i.conflictFields = names
	i.updateFields = nil
	i.conflictSets = nil
	i.doNothing = false
	return i
}

// DoUpdate 指定冲突时的覆盖更新列（col = excluded.col / col = VALUES(col)），列来自字段描述符。
// 可单独使用，也可接在 OnConflictCols 之后。
func (i *Inserter[T]) DoUpdate(cols ...expr.ColumnNamer) *Inserter[T] {
	i.doUpsert = true
	i.updateFields = make([]string, len(cols))
	for k, c := range cols {
		i.updateFields[k] = c.ColName()
	}
	i.conflictSets = nil
	i.doNothing = false
	return i
}

// DoUpdateSet 指定冲突时的表达式赋值（累加/条件更新等），列与右值都来自 builder/expr：
//
//	builder.SetExprOf(Stocks.Proto.Qty, expr.Add(expr.OwnCol(Stocks.Proto.Qty), expr.ExcludedCol(Stocks.Proto.Qty)))
//	builder.SetCol(Stocks.Proto.UpdatedAt, time.Now())
//
// 可单独使用，也可接在 OnConflictCols 之后。
func (i *Inserter[T]) DoUpdateSet(sets ...builder.UpsertSet) *Inserter[T] {
	i.doUpsert = true
	i.updateFields = nil
	i.conflictSets = sets
	i.doNothing = false
	return i
}

// DoNothing 指定冲突时忽略这条插入（幂等写入）。MySQL 不支持，Exec 返回错误。
// 可单独使用，也可接在 OnConflictCols 之后。
func (i *Inserter[T]) DoNothing() *Inserter[T] {
	i.doUpsert = true
	i.updateFields = nil
	i.conflictSets = nil
	i.doNothing = true
	return i
}

// ReturnAll 让数据库生成的列（默认值、触发器维护的字段、SERIAL 主键等）在插入后回填进 target。
//   - PostgreSQL / SQLite：INSERT ... RETURNING <全部列>。
//   - MySQL（没有 RETURNING）：插入后按主键回读整行。主键需要在语句执行后拿得到：
//     插入时提供了主键、是自增主键（LastInsertId 回填）、或是未提供自增主键的 Upsert
//     （语句带 LAST_INSERT_ID(pk)，见 lastInsertIDPK）都满足。
//
// 回填只覆盖字段的值，不改变 set 标志：调用方 Set 过的字段之后仍参与局部更新。
func (i *Inserter[T]) ReturnAll() *Inserter[T] {
	i.returnAll = true
	return i
}

// collect 按模型列顺序收集 target 上所有已 Set 字段的列名与 SQL 值。
func (i *Inserter[T]) collect(target *T) (cols []string, vals []any, err error) {
	for _, e := range i.table.Meta.CollectFields(target) {
		if !e.Valuer.IsSet() {
			continue
		}
		v, verr := e.Valuer.SQLValue()
		if verr != nil {
			return nil, nil, fmt.Errorf("fusion: field %s: %w", e.Column, verr)
		}
		cols = append(cols, e.Column)
		vals = append(vals, v)
	}
	return cols, vals, nil
}

// insertGroup 是“已 Set 的列集合完全相同”的一批行：一条多行 INSERT 的素材。
type insertGroup[T any] struct {
	cols    []string // 列（顺序 = 模型声明顺序）
	targets []*T
	rows    [][]any // 与 targets 一一对应，每行按 cols 排列
}

// groupTargets 收集各行要插入的列并按列集合分组（保持首次出现的顺序）。
// withHooks 为 true 时先逐个触发 BeforeCreate 钩子（钩子里可以 Set 字段，所以必须在收集之前）。
func (i *Inserter[T]) groupTargets(ctx context.Context, targets []*T, withHooks bool) ([]*insertGroup[T], error) {
	if len(targets) == 0 {
		return nil, errors.New("fusion: InsertBatch: no targets")
	}
	var groups []*insertGroup[T]
	byCols := map[string]*insertGroup[T]{}
	for k, t := range targets {
		if t == nil {
			return nil, fmt.Errorf("fusion: InsertBatch: targets[%d] is nil", k)
		}
		if withHooks {
			if err := hook.Trigger(ctx, t, hook.BeforeCreate); err != nil {
				return nil, fmt.Errorf("fusion: BeforeCreate hook: %w", err)
			}
		}
		cols, vals, err := i.collect(t)
		if err != nil {
			return nil, fmt.Errorf("fusion: InsertBatch: targets[%d]: %w", k, err)
		}
		if err := i.validate(cols); err != nil {
			return nil, fmt.Errorf("fusion: InsertBatch: targets[%d]: %w", k, err)
		}
		key := strings.Join(cols, "\x00")
		g := byCols[key]
		if g == nil {
			g = &insertGroup[T]{cols: cols}
			byCols[key] = g
			groups = append(groups, g)
		}
		g.targets = append(g.targets, t)
		g.rows = append(g.rows, vals)
	}
	return groups, nil
}

// validate 校验 upsert 配置与本次要插入的列：列是否真实存在、方言是否支持、动作是否完整。
func (i *Inserter[T]) validate(cols []string) error {
	if i.err != nil {
		return i.err
	}
	if len(cols) == 0 {
		return errors.New("fusion: insert: no fields set on target (call Set on at least one column)")
	}
	if !i.doUpsert {
		return nil
	}
	m := i.table.Meta
	mysql := i.d.Name() == "mysql"
	for _, c := range i.conflictFields {
		if err := checkColumn(m, c, "OnConflict"); err != nil {
			return err
		}
	}
	// PG/SQLite 的 DO UPDATE 必须指明冲突目标；MySQL 的 ON DUPLICATE KEY 不需要。
	needTarget := !mysql && len(i.conflictFields) == 0
	switch {
	case i.doNothing:
		if mysql {
			return fmt.Errorf("fusion: OnConflictDoNothing 不支持 MySQL（无 DO NOTHING 语法；" +
				"INSERT IGNORE 忽略所有错误而非仅唯一键冲突，语义不等价）。" +
				"需要幂等插入请用 fusion.Raw 写 INSERT IGNORE，或先查再插")
		}
	case len(i.conflictSets) > 0:
		for _, s := range i.conflictSets {
			if err := checkColumn(m, s.Col, "OnConflictSet"); err != nil {
				return err
			}
		}
		if needTarget {
			return errors.New("fusion: OnConflictSet 需要冲突目标列（PG/SQLite 的 ON CONFLICT (…) DO UPDATE 必须指明冲突列）")
		}
	case len(i.updateFields) > 0:
		for _, c := range i.updateFields {
			if err := checkColumn(m, c, "OnConflict"); err != nil {
				return err
			}
		}
		if needTarget {
			return errors.New("fusion: OnConflict 需要冲突目标列（PG/SQLite 的 ON CONFLICT (…) DO UPDATE 必须指明冲突列）")
		}
	default:
		return errors.New("fusion: OnConflict 之后没有指定冲突时的动作：" +
			"接 .DoUpdate(cols...)（覆盖）、.DoUpdateSet(sets...)（表达式赋值）或 .DoNothing()（忽略）")
	}
	// MySQL 没有 RETURNING，ReturnAll 靠插入后按主键回读。未提供主键的 Upsert 只有在语句带上
	// LAST_INSERT_ID(pk) 时才拿得到可靠的主键（见 lastInsertIDPK）。
	if mysql && i.returnAll && i.doUpsert && len(unsetPKCols(m, cols)) > 0 && i.lastInsertIDPK(cols) == "" {
		return errors.New("fusion: MySQL 的 ReturnAll 需要插入时提供主键：MySQL 没有 RETURNING，插入后要按主键回读，" +
			"而这次 Upsert 没有提供主键、冲突更新时又给主键赋了值，回读哪一行无法确定")
	}
	return nil
}

// lastInsertIDPK 返回要用 LAST_INSERT_ID(pk) 回填的主键列（没有则返回空串）。
//
// 没有 RETURNING 的 MySQL 只能靠 LastInsertId 拿到自增主键，而 ON DUPLICATE KEY UPDATE 的
// LastInsertId 只有“插入新行”时才可靠。按受影响行数区分（1 新插入 / 2 更新了已有行 / 0 值未变化）
// 又会被 DSN 的 clientFoundRows=true 打乱——那时“值未变化”也计 1。让语句自己带上
// pk = LAST_INSERT_ID(pk)，三种结果下 LastInsertId 都等于这一行的主键，回填不再看受影响行数。
//
// 条件：恰好一个主键列没提供、它是整型（LAST_INSERT_ID 只接受整数，字符串主键会直接报错）、
// 且调用方的冲突更新没有给这一列赋值（避免同一列赋值两次）。不满足时退回到按受影响行数判断。
func (i *Inserter[T]) lastInsertIDPK(cols []string) string {
	if !i.doUpsert || i.doNothing || i.d.SupportsReturning() {
		return ""
	}
	if _, ok := i.d.(dialect.LastInsertIDPker); !ok {
		return ""
	}
	unset := unsetPKCols(i.table.Meta, cols)
	if len(unset) != 1 {
		return ""
	}
	pk := unset[0]
	if !i.integerColumn(pk) {
		return ""
	}
	for _, c := range i.updateFields {
		if c == pk {
			return ""
		}
	}
	for _, s := range i.conflictSets {
		if s.Col == pk {
			return ""
		}
	}
	return pk
}

// integerColumn 报告某列的 Go 类型是否是整型（Col[int64]、Col[uint]、Col[*int32] 都算）。
func (i *Inserter[T]) integerColumn(col string) bool {
	fm := i.table.Meta.FieldByColumn(col)
	if fm == nil {
		return false
	}
	// 沿字段路径在模型类型上定位（不需要实例；字段可能在嵌入结构体里）
	t := i.table.Meta.Type
	for _, idx := range fm.IndexPath {
		if t.Kind() != reflect.Struct {
			return false
		}
		t = t.Field(idx).Type
	}
	// Col[T].Get() T：借方法签名取出类型参数 T（方法是指针接收者，所以取指针类型的方法集）
	m, ok := reflect.PointerTo(t).MethodByName("Get")
	if !ok || m.Type.NumOut() != 1 {
		return false
	}
	e := m.Type.Out(0)
	if e.Kind() == reflect.Pointer {
		e = e.Elem()
	}
	switch e.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

// rowByRow 报告这一组是否必须逐行插入：
//   - 没有 RETURNING 的方言（MySQL）：多行 INSERT 只能拿到首个自增 ID，行里没提供主键时逐行插入才能各自回填；
//   - DO NOTHING 且需要知道“哪一行被跳过”：RETURNING 不返回被忽略的行，按行序对不上。
func (i *Inserter[T]) rowByRow(g *insertGroup[T]) bool {
	if len(g.rows) <= 1 {
		return false
	}
	unset := unsetPKCols(i.table.Meta, g.cols)
	if !i.d.SupportsReturning() {
		return len(unset) == 1
	}
	return i.doNothing && (len(unset) > 0 || i.returnAll)
}

// insertQuery 组装 builder.InsertQuery。
func (i *Inserter[T]) insertQuery(cols []string) builder.InsertQuery {
	q := builder.InsertQuery{
		Cols:           cols,
		DoUpsert:       i.doUpsert,
		ConflictCols:   i.conflictFields,
		UpdateCols:     i.updateFields,
		ConflictSets:   i.conflictSets,
		DoNothing:      i.doNothing,
		LastInsertIDPK: i.lastInsertIDPK(cols),
	}
	if i.returnAll {
		q.ReturningAll = true
	} else {
		q.ReturningCols = i.table.Meta.PrimaryKeyColumns()
	}
	return q
}

// returningCols 是 INSERT 语句向数据库要回的列（方言不支持 RETURNING 时不会出现在 SQL 里）。
func (i *Inserter[T]) returningCols() []string {
	if i.returnAll {
		return allColumnNames(i.table.Meta)
	}
	return i.table.Meta.PrimaryKeyColumns()
}

// SQL 渲染最终 SQL 与参数，不执行。供调试日志、单元测试或自定义执行路径用。
// 单条场景：渲染单行 INSERT；批量场景：渲染第一条语句——各行“已 Set 的列集合”不一致、
// 或需要逐行回填主键时会拆成多条语句，其余语句不会出现在这里。
// 不触发 BeforeCreate 钩子（钩子在 Exec 路径触发）。
func (i *Inserter[T]) SQL() (string, []any, error) {
	if i.batch {
		groups, err := i.groupTargets(context.Background(), i.targets, false)
		if err != nil {
			return "", nil, err
		}
		g := groups[0]
		if i.rowByRow(g) {
			sqlStr, args := builder.BuildINSERT(i.table.Meta, i.insertQuery(g.cols), g.rows[0], i.d)
			return sqlStr, args, nil
		}
		sqlStr, args := builder.BuildINSERTBatch(i.table.Meta, i.insertQuery(g.cols), g.rows, i.d)
		return sqlStr, args, nil
	}
	if i.target == nil {
		return "", nil, fmt.Errorf("fusion: Inserter.SQL: target 未设置")
	}
	cols, vals, err := i.collect(i.target)
	if err != nil {
		return "", nil, err
	}
	if err := i.validate(cols); err != nil {
		return "", nil, err
	}
	sqlStr, args := builder.BuildINSERT(i.table.Meta, i.insertQuery(cols), vals, i.d)
	return sqlStr, args, nil
}

// Exec 执行 INSERT（单条或批量，取决于 target/targets）。
func (i *Inserter[T]) Exec(ctx context.Context) error {
	_, err := i.ExecRows(ctx)
	return err
}

// ExecRows 同 Exec，并返回数据库报告的受影响行数。
// 普通插入即插入的行数；DO NOTHING 时被冲突跳过的行不计入。
// 注意 MySQL 的 ON DUPLICATE KEY UPDATE：新插入的行计 1、更新了已有行的计 2、值未变化的计 0
// （DSN 开了 clientFoundRows 时计 1），所以 Upsert 在 MySQL 上的返回值不等于行数。
func (i *Inserter[T]) ExecRows(ctx context.Context) (int64, error) {
	if i.batch {
		return i.execBatch(ctx)
	}
	return i.execSingle(ctx)
}

// execSingle 单条插入。
func (i *Inserter[T]) execSingle(ctx context.Context) (int64, error) {
	if i.target == nil {
		return 0, errors.New("fusion: Insert: target is nil")
	}
	if err := hook.Trigger(ctx, i.target, hook.BeforeCreate); err != nil {
		return 0, fmt.Errorf("fusion: BeforeCreate hook: %w", err)
	}
	cols, vals, err := i.collect(i.target)
	if err != nil {
		return 0, err
	}
	if err := i.validate(cols); err != nil {
		return 0, err
	}
	n, err := i.execOne(ctx, i.target, cols, vals)
	if err != nil {
		return n, err
	}
	if err := hook.Trigger(ctx, i.target, hook.AfterCreate); err != nil {
		return n, fmt.Errorf("fusion: AfterCreate hook: %w", err)
	}
	return n, nil
}

// execBatch 批量插入：各行按“已 Set 的列集合”分组，每组一条多行 INSERT。
//
// 以前是把所有行的列取并集、行里缺的列填 NULL：只要有一行漏 Set 了一个 NOT NULL 且没有
// 默认值的列，整批都会失败。分组后每组内部列集合一致，缺省列交给数据库默认值处理。
//
// 需要多条语句时（多个分组、或逐行回填主键）整体包在一个事务里——已经身处事务时用
// SAVEPOINT——不会出现“插了一半”。
func (i *Inserter[T]) execBatch(ctx context.Context) (int64, error) {
	groups, err := i.groupTargets(ctx, i.targets, true)
	if err != nil {
		return 0, err
	}
	stmts := 0
	for _, g := range groups {
		if i.rowByRow(g) {
			stmts += len(g.rows)
		} else {
			stmts++
		}
	}

	total := int64(0)
	run := func(ctx context.Context) error {
		for _, g := range groups {
			n, err := i.execGroup(ctx, g)
			total += n
			if err != nil {
				return err
			}
		}
		return nil
	}
	switch {
	case stmts <= 1:
		err = run(ctx)
	default:
		// 执行器背后有 *sql.DB 时才能开事务；测试桩等自定义执行器退化为顺序执行。
		if b, ok := i.execer.(tx.Beginner); ok {
			err = tx.Tx(ctx, b, tx.DefaultMode(), run)
		} else {
			err = run(ctx)
		}
	}
	if err != nil {
		return total, err
	}

	// AfterCreate 钩子逐条触发（整批成功之后）
	for _, t := range i.targets {
		if err := hook.Trigger(ctx, t, hook.AfterCreate); err != nil {
			return total, fmt.Errorf("fusion: AfterCreate hook: %w", err)
		}
	}
	return total, nil
}

// execGroup 执行一个分组：一条多行 INSERT，或（需要逐行回填时）逐行 INSERT。
func (i *Inserter[T]) execGroup(ctx context.Context, g *insertGroup[T]) (int64, error) {
	if i.rowByRow(g) {
		var total int64
		for k, t := range g.targets {
			n, err := i.execOne(ctx, t, g.cols, g.rows[k])
			total += n
			if err != nil {
				return total, err
			}
		}
		return total, nil
	}

	iq := i.insertQuery(g.cols)
	sqlStr, args := builder.BuildINSERTBatch(i.table.Meta, iq, g.rows, i.d)
	l := beginLog(ctx, i.execer, "INSERT", sqlStr, args)
	if ret := i.returningCols(); i.d.SupportsReturning() && len(ret) > 0 {
		// DO UPDATE / 普通插入：每个输入行恰好返回一行，顺序与 VALUES 一致（需要区分“哪行被跳过”的
		// DO NOTHING 已由 rowByRow 拆成逐行）。
		return i.execReturningRows(l, sqlStr, args, ret, g.targets, false)
	}
	res, err := i.execer.ExecContext(l.ctx, sqlStr, args...)
	if err != nil {
		l.done(0, err)
		return 0, fmt.Errorf("fusion: batch insert: %w (sql=%s)", err, sqlStr)
	}
	n, _ := res.RowsAffected()
	l.done(n, nil)
	// 多行 INSERT 的 LastInsertId 是第一个新生成的主键，只回填给第一行。
	// Upsert 时的可靠性判断与 execOne 一致（走到这里的多行语句不需要回填，实际只有单行分组会命中）。
	if i.lastInsertIDReliable(iq, n) {
		i.backfillLastInsertID(res, g.cols, g.targets[0])
	}
	return n, nil
}

// lastInsertIDReliable 报告一条 Upsert 语句的 LastInsertId 能不能当作这一行的主键：
//   - 语句带了 pk = LAST_INSERT_ID(pk)（InsertQuery.LastInsertIDPK）：任何结果下都等于这一行的主键；
//   - 没带：受影响行数是 1 才说明“插入新行”了。更新了已有行（2）或值未变化（0）时 LastInsertId
//     不是这一行的主键，不能回填。注意 DSN 的 clientFoundRows=true 会让“值未变化”也计 1，
//     所以需要回填主键的 Upsert 都会带上 LAST_INSERT_ID(pk)，不依赖这里的行数。
func (i *Inserter[T]) lastInsertIDReliable(iq builder.InsertQuery, affected int64) bool {
	return !i.doUpsert || affected == 1 || iq.LastInsertIDPK != ""
}

// execOne 对单个 target 执行一条 INSERT，并把数据库生成/回读的列回填进 target。
func (i *Inserter[T]) execOne(ctx context.Context, target *T, cols []string, vals []any) (int64, error) {
	iq := i.insertQuery(cols)
	sqlStr, args := builder.BuildINSERT(i.table.Meta, iq, vals, i.d)
	l := beginLog(ctx, i.execer, "INSERT", sqlStr, args)

	if ret := i.returningCols(); i.d.SupportsReturning() && len(ret) > 0 {
		return i.execReturningRows(l, sqlStr, args, ret, []*T{target}, i.doNothing)
	}

	res, err := i.execer.ExecContext(l.ctx, sqlStr, args...)
	if err != nil {
		l.done(0, err)
		return 0, fmt.Errorf("fusion: insert: %w (sql=%s)", err, sqlStr)
	}
	n, _ := res.RowsAffected()
	l.done(n, nil)
	// MySQL 的 Upsert：LastInsertId 是否就是这一行的主键，见 lastInsertIDReliable。
	if i.lastInsertIDReliable(iq, n) {
		i.backfillLastInsertID(res, cols, target)
	}
	if i.returnAll {
		if err := i.reload(ctx, target); err != nil {
			return n, err
		}
	}
	return n, nil
}

// execReturningRows 执行 INSERT ... RETURNING，按返回行序把 retCols 回填进 targets。
// 返回回填的行数。skipMissing 为 true（DO NOTHING）时一行都没返回不算错误——
// 这一条被冲突跳过了，本来就没有新行。
func (i *Inserter[T]) execReturningRows(l *execLog, sqlStr string, args []any, retCols []string, targets []*T, skipMissing bool) (int64, error) {
	rows, err := i.execer.QueryContext(l.ctx, sqlStr, args...)
	if err != nil {
		l.done(0, err)
		return 0, fmt.Errorf("fusion: insert: %w (sql=%s)", err, sqlStr)
	}
	defer rows.Close()
	n := int64(0)
	for rows.Next() {
		if int(n) >= len(targets) {
			break
		}
		if err := rows.Scan(i.scanDests(targets[n], retCols)...); err != nil {
			l.done(n, err)
			return n, fmt.Errorf("fusion: insert returning: %w (sql=%s)", err, sqlStr)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		l.done(n, err)
		return n, fmt.Errorf("fusion: insert returning: %w (sql=%s)", err, sqlStr)
	}
	l.done(n, nil)
	if n == 0 && !skipMissing {
		// 不是 DO NOTHING 却没有返回行：插入被数据库侧取消（如 BEFORE INSERT 触发器返回 NULL）。
		return 0, fmt.Errorf("fusion: insert returning: %w (sql=%s)", sql.ErrNoRows, sqlStr)
	}
	return n, nil
}

// backfillLastInsertID 把 LastInsertId 回填进 target 中“本次 INSERT 没有提供的主键列”。
// 只有一个这样的列、且它是整型时才回填：LastInsertId 是一个整数，只能说明一列，也只可能是
// 整型主键的值（表里另有自增列时它说明的是那一列；复合主键里有多个列都没提供时无从判断
// 它属于哪一列）——这些情况下保持零值。
func (i *Inserter[T]) backfillLastInsertID(res sql.Result, cols []string, target *T) {
	unset := unsetPKCols(i.table.Meta, cols)
	if len(unset) != 1 {
		return
	}
	id, err := res.LastInsertId()
	if err != nil || id == 0 {
		return // 没有自增列（如表没有 AUTO_INCREMENT）时拿到 0
	}
	fm := i.table.Meta.FieldByColumn(unset[0])
	if fm == nil || !i.integerColumn(unset[0]) {
		return
	}
	if sc, ok := meta.FieldByPath(reflectValueElem(target), fm.IndexPath).Addr().Interface().(sql.Scanner); ok {
		_ = sc.Scan(id)
	}
}

// reload 按主键回读整行并覆盖 target 的全部列（没有 RETURNING 的方言实现 ReturnAll 用）。
func (i *Inserter[T]) reload(ctx context.Context, target *T) error {
	return reloadByPK(ctx, i.execer, i.d, i.table.Meta, target)
}

// scanDests 构造与 cols 一一对应的扫描目标（rows.Scan 用），写进 target。
func (i *Inserter[T]) scanDests(target *T, cols []string) []any {
	return scanDests(i.table.Meta, target, cols)
}

// scanDests 构造与 cols 一一对应的扫描目标（rows.Scan 用），写进 target。
// 回填只覆盖字段的值，不改变 set 标志（见 DESIGN「脏标志语义」）。
func scanDests[T any](m *meta.ModelMeta, target *T, cols []string) []any {
	rv := reflectValueElem(target)
	dest := make([]any, len(cols))
	for k, c := range cols {
		fm := m.FieldByColumn(c)
		if fm == nil {
			var discard any
			dest[k] = &discard
			continue
		}
		dest[k] = meta.FieldByPath(rv, fm.IndexPath).Addr().Interface()
	}
	return dest
}

// reloadByPK 按 target 上的主键回读整行并覆盖 target 的全部列。
// 没有 RETURNING 的数据库（MySQL）用它实现插入 / 更新后的整行回填；回填只写值，不改变 set 标志。
// 不加软删除过滤：要回读的就是刚写入的那一行（哪怕是 Unscoped 更新过的已软删除的行）。
func reloadByPK[T any](ctx context.Context, execer queryExecer, d dialect.Dialect, m *meta.ModelMeta, target *T) error {
	pkCols := m.PrimaryKeyColumns()
	if len(pkCols) == 0 {
		return fmt.Errorf("fusion: ReturnAll: 模型 %s 没有主键，无法回读（没有 RETURNING 的数据库靠按主键回读来回填）", m.Type)
	}
	byCol := map[string]any{}
	for _, e := range m.CollectFields(target) {
		v, err := e.Valuer.SQLValue()
		if err != nil {
			return fmt.Errorf("fusion: ReturnAll: field %s: %w", e.Column, err)
		}
		byCol[e.Column] = v
	}
	cols := allColumnNames(m)
	quoted := make([]string, len(cols))
	for k, c := range cols {
		quoted[k] = d.QuoteIdent(c)
	}
	conds := make([]string, len(pkCols))
	args := make([]any, len(pkCols))
	for k, pk := range pkCols {
		if byCol[pk] == nil {
			return fmt.Errorf("fusion: ReturnAll: target 的主键 %s 为 NULL，无法回读"+
				"（数据库没有 RETURNING，要按主键回读；请提供主键，或确认它是自增列）", pk)
		}
		conds[k] = d.QuoteIdent(pk) + " = " + d.Placeholder(k+1)
		args[k] = byCol[pk]
	}
	sqlStr := "SELECT " + strings.Join(quoted, ", ") + " FROM " + d.QuoteTable(m.Table) +
		" WHERE " + strings.Join(conds, " AND ")
	l := beginLog(ctx, execer, "SELECT", sqlStr, args)
	rows, err := execer.QueryContext(l.ctx, sqlStr, args...)
	if err != nil {
		l.done(0, err)
		return fmt.Errorf("fusion: ReturnAll: %w (sql=%s)", err, sqlStr)
	}
	defer rows.Close()
	if !rows.Next() {
		err = rows.Err()
		if err == nil {
			err = fmt.Errorf("刚写入的行按主键回读不到 (sql=%s)", sqlStr)
		}
		l.done(0, err)
		return fmt.Errorf("fusion: ReturnAll: %v", err)
	}
	if err := rows.Scan(scanDests(m, target, cols)...); err != nil {
		l.done(0, err)
		return fmt.Errorf("fusion: ReturnAll: %w", err)
	}
	l.done(1, nil)
	return nil
}

// eachReturningRow 执行一条带 RETURNING 的写语句，把返回的每一行交给 handle（scan 是这一行的
// rows.Scan）。返回的行数就是受影响的行数。用于 PostgreSQL / SQLite 的 UPDATE / DELETE … RETURNING。
func eachReturningRow(l *execLog, execer queryExecer, sqlStr string, args []any,
	handle func(n int64, scan func(dest ...any) error) error) (int64, error) {
	rows, err := execer.QueryContext(l.ctx, sqlStr, args...)
	if err != nil {
		l.done(0, err)
		return 0, fmt.Errorf("fusion: %s: %w (sql=%s)", l.op, err, sqlStr)
	}
	defer rows.Close()
	var n int64
	for rows.Next() {
		if err := handle(n, rows.Scan); err != nil {
			l.done(n, err)
			return n, fmt.Errorf("fusion: %s: %w (sql=%s)", l.op, err, sqlStr)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		l.done(n, err)
		return n, fmt.Errorf("fusion: %s: %w (sql=%s)", l.op, err, sqlStr)
	}
	l.done(n, nil)
	return n, nil
}

// ------------------------------------------------------------------
// UPDATE
// ------------------------------------------------------------------

// Updater 是 UPDATE 语句构建器（仅更新 set==true 的字段，见 #3）。
type Updater[T any] struct {
	table  *meta.Table[T]
	d      dialect.Dialect
	execer queryExecer
	target *T
	where  expr.Expr
	all    bool // 强制全字段更新（即使未 Set）

	setExprs []builder.UpsertSet // “列 = 表达式”赋值（见 SetExpr）
	unscoped bool                // 软删除模型：不过滤已删除行

	// expectAffected >0 时校验受影响行数必须等于该值（乐观锁用：WHERE version=? 冲突时
	// rows=0，默认静默成功会掩盖并发冲突；设 1 则 rows≠1 报错）。0=不校验（默认兼容）。
	expectAffected int

	// returnAll 为 true 时更新后把数据库里的整行回填进 target（见 ReturnAll）。
	returnAll bool

	// err 是构造期就确定会失败的原因，执行时返回。
	err error
}

// NewUpdate 构造 Updater。
func NewUpdate[T any](t *meta.Table[T], d dialect.Dialect, execer queryExecer, target *T) *Updater[T] {
	requireTable(t)
	return &Updater[T]{table: t, d: d, execer: normalizeExecer(execer), target: target}
}

// Where 追加更新条件。多次调用按 AND 叠加（与 Query.Where 语义一致）。
func (u *Updater[T]) Where(e expr.Expr) *Updater[T] {
	u.where = u.where.And(e)
	return u
}

// AllFields 强制更新所有字段（忽略 set 标志，见 #3 全量更新 opt）。
func (u *Updater[T]) AllFields() *Updater[T] {
	u.all = true
	return u
}

// Unscoped 关闭软删除过滤：允许更新已软删除的行（如恢复：把 deleted_at 设回 NULL）。
// 仅对声明了 col.SoftDelete 字段的模型有意义。
func (u *Updater[T]) Unscoped() *Updater[T] {
	u.unscoped = true
	return u
}

// ExpectAffected 要求本次 UPDATE 恰好影响 n 行，否则返回 ErrExpectAffectedMismatch。
// 典型用途：乐观锁更新（WHERE version=?）设 n=1——并发冲突时 rows=0，
// 不校验会静默“成功”导致重复确认/超卖等资金库存问题。
func (u *Updater[T]) ExpectAffected(n int) *Updater[T] {
	u.expectAffected = n
	return u
}

// ReturnAll 更新后把数据库里的整行回填进 target：SetExpr 算出来的新值、默认值、触发器维护的字段等。
// 回填只写值，不改变 set 标志：调用方 Set 过的字段之后仍参与局部更新。
//
//   - PostgreSQL / SQLite：UPDATE … RETURNING <全部列>，一条语句完成，读到的就是这次更新写入的值。
//   - MySQL（没有 RETURNING）：更新后按主键回读，要求 target 上有主键。
//
// 用于按主键（或其它能定位到一行的条件）更新单行；更新了多行时返回 error——
// 需要拿到所有被更新的行请用 ExecReturning。
func (u *Updater[T]) ReturnAll() *Updater[T] {
	u.returnAll = true
	return u
}

// ExecReturning 执行 UPDATE 并返回所有被更新的行（PostgreSQL / SQLite 的 UPDATE … RETURNING）。
// 典型用途：原子扣减后拿到新余额、批量改状态后知道到底改了哪些行。
// MySQL 没有 RETURNING，调用直接返回 error（不发出语句）；按主键更新单行时可以用 ReturnAll()。
func (u *Updater[T]) ExecReturning(ctx context.Context) ([]T, error) {
	if u.err != nil {
		return nil, u.err
	}
	if !u.d.SupportsReturning() {
		return nil, errors.New("fusion: MySQL 不支持 UPDATE … RETURNING；需要更新后的值请按主键更新单行并用 ReturnAll()，" +
			"或在事务里更新后再查一次")
	}
	var out []T
	_, err := u.exec(ctx, &out)
	return out, err
}

// SetExpr 追加一条“列 = 表达式”的赋值，和 Set 过的字段一起写进 SET 子句（排在它们之后）。
// 用于原子增减等不能在应用层先读后写的场景：
//
//	fusion.Update(Stocks, db, &s).
//	    Where(Stocks.Proto.SkuID.Eq(sku)).
//	    SetExpr(Stocks.Proto.Qty, expr.Sub(expr.OwnCol(Stocks.Proto.Qty), expr.Literal(1))).
//	    ExpectAffected(1).Exec(ctx)
//
// 右值用 expr.OwnCol（当前行的列）、expr.Literal（参数）、expr.Add/Sub/Mul 组合。
// 同一列不能既 Set 又 SetExpr（会生成重复赋值，数据库直接报错）。
func (u *Updater[T]) SetExpr(col expr.ColumnRef, v expr.UpsertValue) *Updater[T] {
	if u.err != nil {
		return u
	}
	name := col.ColName()
	if tn := col.TableName(); tn != "" && tn != u.table.Meta.Table {
		u.err = fmt.Errorf("fusion: SetExpr: column %q belongs to table %s, not %s", name, tn, u.table.Meta.Table)
		return u
	}
	if err := checkColumn(u.table.Meta, name, "SetExpr"); err != nil {
		u.err = err
		return u
	}
	u.setExprs = append(u.setExprs, builder.UpsertSet{Col: name, Value: v})
	return u
}

// buildPKWhere 用 target 的所有主键值构造 WHERE（pk1=? AND pk2=? ...）。
// 支持复合主键；单列主键时退化为 pk=?。
func (u *Updater[T]) buildPKWhere() (expr.Expr, error) {
	pkCols := u.table.Meta.PrimaryKeyColumns()
	if len(pkCols) == 0 {
		return expr.Expr{}, fmt.Errorf("fusion: update without Where requires a primary key")
	}
	byCol := map[string]any{}
	for _, e := range u.table.Meta.CollectFields(u.target) {
		v, err := e.Valuer.SQLValue()
		if err != nil {
			return expr.Expr{}, fmt.Errorf("fusion: field %s: %w", e.Column, err)
		}
		byCol[e.Column] = v
	}
	var where expr.Expr
	for _, pk := range pkCols {
		v, ok := byCol[pk]
		if !ok {
			return expr.Expr{}, fmt.Errorf("fusion: primary key %s not found on target", pk)
		}
		// pk = NULL / pk = 0 永远匹配不到行，UPDATE 会“成功”却影响 0 行——这几乎总是忘了给主键赋值
		// （对象不是从库里读出来的，或请求体里没带 id）。显式 Set(0) 视为调用方有意为之，不拦。
		if v == nil || (!u.pkExplicitlySet(pk) && isZeroValue(v)) {
			return expr.Expr{}, fmt.Errorf(
				"fusion: update without Where requires the primary key on target, but %s is %v "+
					"(load the row first, or call Where)", pk, v)
		}
		where = where.And(expr.LeafParam(pk, "=", v))
	}
	return where, nil
}

// pkExplicitlySet 报告 target 的主键列 pk 是否被显式 Set 过。
func (u *Updater[T]) pkExplicitlySet(pk string) bool {
	for _, e := range u.table.Meta.CollectFields(u.target) {
		if e.Column == pk {
			return e.Valuer.IsSet()
		}
	}
	return false
}

// isZeroValue 报告 SQL 值是否是其类型的零值（0 / "" / false 等；nil 另行处理）。
func isZeroValue(v any) bool {
	return v != nil && reflect.ValueOf(v).IsZero()
}

// Exec 执行 UPDATE（触发 BeforeUpdate/AfterUpdate 钩子）。
//
// 软删除模型自动追加 WHERE deleted_at IS NULL：已软删除的行不会被更新（需要时用 Unscoped）。
func (u *Updater[T]) Exec(ctx context.Context) error {
	_, err := u.ExecRows(ctx)
	return err
}

// ExecRows 同 Exec，并返回数据库报告的受影响行数（MySQL 默认是“实际变化的行数”，
// 见 ErrExpectAffectedMismatch 的说明）。
func (u *Updater[T]) ExecRows(ctx context.Context) (int64, error) {
	return u.exec(ctx, nil)
}

// exec 是 ExecRows / ExecReturning 的共同实现：collect 非空时把被更新的每一行收集进去。
func (u *Updater[T]) exec(ctx context.Context, collect *[]T) (int64, error) {
	if u.err != nil {
		return 0, u.err
	}
	if u.target == nil {
		return 0, errors.New("fusion: Update: target is nil")
	}
	// BeforeUpdate 钩子
	if err := hook.Trigger(ctx, u.target, hook.BeforeUpdate); err != nil {
		return 0, fmt.Errorf("fusion: BeforeUpdate hook: %w", err)
	}

	m := u.table.Meta
	var cols []string
	var vals []any
	for _, e := range m.CollectFields(u.target) {
		// 主键字段不参与更新（避免改主键）
		if e.IsPrimaryKey {
			continue
		}
		if !u.all && !e.Valuer.IsSet() {
			continue // 局部更新：跳过未 Set 的字段
		}
		v, err := e.Valuer.SQLValue()
		if err != nil {
			return 0, fmt.Errorf("fusion: field %s: %w", e.Column, err)
		}
		cols = append(cols, e.Column)
		vals = append(vals, v)
	}
	for _, se := range u.setExprs {
		for _, c := range cols {
			if c == se.Col {
				return 0, fmt.Errorf("fusion: update: column %s is both Set and SetExpr (assign it one way only)", c)
			}
		}
	}
	if len(cols) == 0 && len(u.setExprs) == 0 {
		return 0, fmt.Errorf("fusion: update with no fields (did you Set any field, or call SetExpr?)")
	}

	// 若未设 Where，自动用 target 主键构造（便捷：Update(t,db,&u).Exec 按主键更新）
	where := u.where
	if where.IsZero() {
		pkWhere, err := u.buildPKWhere()
		if err != nil {
			return 0, err
		}
		where = pkWhere
	}
	if !u.unscoped {
		where = where.And(builder.SoftDeleteFilter(m))
	}

	// 需要把更新后的行拿回来：有 RETURNING 的方言直接在语句上加 RETURNING；
	// 没有 RETURNING 的 MySQL 只能更新后按主键回读（回填进 target 这一种）。
	uq := builder.UpdateQuery{SetCols: cols, SetExprs: u.setExprs, Where: where}
	useReturning := (collect != nil || u.returnAll) && u.d.SupportsReturning()
	if useReturning {
		uq.ReturningCols = allColumnNames(m)
	}
	sqlStr, args := builder.BuildUPDATE(m, uq, vals, u.d)
	// MySQL 的 ReturnAll 要靠主键回读：主键是零值时回读注定失败，赶在发出 UPDATE 之前报错。
	if u.returnAll && !useReturning {
		if err := requireTargetPK(m, u.target); err != nil {
			return 0, err
		}
	}
	l := beginLog(ctx, u.execer, "UPDATE", sqlStr, args)

	var n int64
	if useReturning {
		var err error
		n, err = eachReturningRow(l, u.execer, sqlStr, args, func(k int64, scan func(dest ...any) error) error {
			if collect != nil {
				row := new(T)
				if err := scan(scanDests(m, row, uq.ReturningCols)...); err != nil {
					return err
				}
				*collect = append(*collect, *row)
				return nil
			}
			if k > 0 {
				return fmt.Errorf("更新了多行，ReturnAll 只回填 target 这一行；需要所有被更新的行请用 ExecReturning")
			}
			return scan(scanDests(m, u.target, uq.ReturningCols)...)
		})
		if err != nil {
			return n, err
		}
	} else {
		res, err := u.execer.ExecContext(l.ctx, sqlStr, args...)
		if err == nil && res != nil {
			n, _ = res.RowsAffected()
		}
		l.done(n, err)
		if err != nil {
			return 0, fmt.Errorf("fusion: update: %w (sql=%s)", err, sqlStr)
		}
		if u.returnAll {
			if err := reloadByPK(ctx, u.execer, u.d, m, u.target); err != nil {
				return n, err
			}
		}
	}
	// ExpectAffected 校验：受影响行数不符 = 并发冲突（乐观锁 version 被别的事务改动）
	if u.expectAffected > 0 && n != int64(u.expectAffected) {
		return n, fmt.Errorf("%w: affected %d, expected %d (sql=%s)", ErrExpectAffectedMismatch, n, u.expectAffected, sqlStr)
	}

	// AfterUpdate 钩子
	if err := hook.Trigger(ctx, u.target, hook.AfterUpdate); err != nil {
		return n, fmt.Errorf("fusion: AfterUpdate hook: %w", err)
	}
	return n, nil
}

// isPrimaryKey 判断列名是否为主键列（复合主键时多个列都算）。
// requireTargetPK 检查 target 上带着非零的主键：没有 RETURNING 的数据库靠它回读整行。
func requireTargetPK(m *meta.ModelMeta, target any) error {
	if len(m.PrimaryKeyColumns()) == 0 {
		return fmt.Errorf("fusion: 模型 %s 没有主键：数据库没有 RETURNING，ReturnAll 要按主键回读更新后的整行", m.Type)
	}
	for _, e := range m.CollectFields(target) {
		if !isPrimaryKey(m, e.Column) {
			continue
		}
		v, err := e.Valuer.SQLValue()
		if err != nil {
			return fmt.Errorf("fusion: field %s: %w", e.Column, err)
		}
		if v == nil || isZeroValue(v) {
			return fmt.Errorf("fusion: MySQL 没有 RETURNING，ReturnAll() 更新后按主键回读，但 target 的主键 %s 是零值（%v）；"+
				"请用带主键的对象（从库里读出来的，或手工 Set 主键），或改用 ExecRows", e.Column, v)
		}
	}
	return nil
}

func isPrimaryKey(m *meta.ModelMeta, col string) bool {
	for _, f := range m.Fields {
		if f.IsPrimaryKey && f.Column == col {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------------
// DELETE
// ------------------------------------------------------------------

// Deleter 是 DELETE 语句构建器。
type Deleter[T any] struct {
	table  *meta.Table[T]
	d      dialect.Dialect
	execer queryExecer
	where  expr.Expr

	unscoped bool // 软删除模型：执行物理 DELETE
	allRows  bool // 显式允许不带条件的全表删除

	expectAffected int
	// err 是构造期就确定会失败的原因（如 DeleteByIDs 缺主键列），执行时返回。
	err error
}

// NewDelete 构造 Deleter。
func NewDelete[T any](t *meta.Table[T], d dialect.Dialect, execer queryExecer) *Deleter[T] {
	requireTable(t)
	return &Deleter[T]{table: t, d: d, execer: normalizeExecer(execer)}
}

// NewDeleteByID 构造按主键删除的 Deleter（无需手动 Where）。
//
// id 按“列名 → 值”映射传入，支持复合主键：
//   - 单列主键：NewDeleteByID(t, d, ex, map[string]any{"id": 1})
//   - 复合主键：NewDeleteByID(t, d, ex, map[string]any{"user_id": 1, "role_id": 2})
//
// 必须提供全部主键列：只给一部分会按“部分主键”匹配而多删，所以缺列、多出未知列名、
// 值为 nil、模型没有主键，都会让 Exec 返回错误，而不是退化成更大范围的删除。
func NewDeleteByID[T any](t *meta.Table[T], d dialect.Dialect, execer queryExecer, id map[string]any) *Deleter[T] {
	requireTable(t)
	dl := &Deleter[T]{table: t, d: d, execer: normalizeExecer(execer)}
	m := t.Meta
	pkCols := m.PrimaryKeyColumns()
	if len(pkCols) == 0 {
		dl.err = fmt.Errorf("fusion: DeleteByID: 模型 %s 没有主键，无法按主键删除（请用 Delete(...).Where(...)）", m.Type)
		return dl
	}
	// 1. 不属于主键的列名：多半是主键名拼错了。不拦的话条件会少一项，删除范围随之变大。
	for name := range id {
		if !isPrimaryKey(m, name) {
			dl.err = fmt.Errorf("fusion: DeleteByID: %q 不是 %s 的主键列（主键：%s）", name, m.Type, strings.Join(pkCols, ", "))
			return dl
		}
	}
	// 2. 缺列 / 值为 nil
	var missing []string
	var where expr.Expr
	for _, pk := range pkCols {
		v, ok := id[pk]
		if !ok {
			missing = append(missing, pk)
			continue
		}
		if v == nil {
			dl.err = fmt.Errorf("fusion: DeleteByID: 主键列 %s 的值为 nil（pk = NULL 匹配不到任何行）", pk)
			return dl
		}
		where = where.And(expr.LeafParam(pk, "=", v))
	}
	if len(missing) > 0 {
		if len(pkCols) > 1 {
			dl.err = fmt.Errorf("fusion: DeleteByID: %s 是复合主键（%s），缺少主键列 %s；只按部分主键匹配会删掉多行。"+
				"请用 DeleteByIDs(t, db, map[string]any{...}) 提供全部主键列",
				m.Type, strings.Join(pkCols, ", "), strings.Join(missing, ", "))
		} else {
			dl.err = fmt.Errorf("fusion: DeleteByID: 缺少主键列 %s", pkCols[0])
		}
		return dl
	}
	dl.where = where
	return dl
}

// Where 追加删除条件。多次调用按 AND 叠加（与 Query.Where 语义一致）。
func (d *Deleter[T]) Where(e expr.Expr) *Deleter[T] {
	d.where = d.where.And(e)
	return d
}

// AllRows 显式声明“就是要删全表”。不带任何 Where 的 Delete 默认返回 ErrMissingWhereClause——
// 漏掉一个条件链就会清空整张表，这类事故靠“记得写 Where”防不住，必须显式声明。
func (d *Deleter[T]) AllRows() *Deleter[T] {
	d.allRows = true
	return d
}

// Unscoped 对软删除模型执行物理 DELETE（默认改写为 UPDATE deleted_at）。
// 普通模型无影响。
func (d *Deleter[T]) Unscoped() *Deleter[T] {
	d.unscoped = true
	return d
}

// ExpectAffected 要求本次 DELETE 恰好影响 n 行，否则返回 ErrExpectAffectedMismatch。
func (d *Deleter[T]) ExpectAffected(n int) *Deleter[T] {
	d.expectAffected = n
	return d
}

// Exec 执行 DELETE（触发 BeforeDelete/AfterDelete 钩子）。
//
// 若模型声明了 col.SoftDelete 字段，自动改写为 UPDATE SET deleted_at = now()
// （软删除），并自动追加 WHERE deleted_at IS NULL（只删未删的行）。触发的仍是
// BeforeDelete/AfterDelete 钩子（语义一致：用户调的是 Delete）。
//
// 不带 Where 时返回 ErrMissingWhereClause；确实要删全表请显式调用 AllRows()。
//
// 注意：Delete 没有具体 target 实体，钩子的 target 参数为 nil；可在钩子里用 ctx 自行查询受影响行。
func (d *Deleter[T]) Exec(ctx context.Context) error {
	_, err := d.ExecRows(ctx)
	return err
}

// ExecRows 同 Exec，并返回受影响行数（软删除时是被标记删除的行数）。
func (d *Deleter[T]) ExecRows(ctx context.Context) (int64, error) {
	return d.exec(ctx, nil)
}

// ExecReturning 执行删除并返回被删除的行（PostgreSQL / SQLite 的 DELETE … RETURNING）。
// 软删除模型返回的是被标记删除的行（带标记之后的状态）。典型用途：弹出待处理队列里的行、
// 清理过期数据时把原行留下来做审计。
// MySQL 没有 RETURNING，调用直接返回 error（不发出语句）。
func (d *Deleter[T]) ExecReturning(ctx context.Context) ([]T, error) {
	if d.err != nil {
		return nil, d.err
	}
	if !d.d.SupportsReturning() {
		return nil, errors.New("fusion: MySQL 不支持 DELETE … RETURNING；需要被删除的行请在删除前先查出来" +
			"（并发场景包在事务里用 ForUpdate 锁住再删）")
	}
	var out []T
	_, err := d.exec(ctx, &out)
	return out, err
}

// exec 是 ExecRows / ExecReturning 的共同实现：collect 非空时把被删除的每一行收集进去。
func (d *Deleter[T]) exec(ctx context.Context, collect *[]T) (int64, error) {
	if d.err != nil {
		return 0, d.err
	}
	where := d.where
	if where.IsZero() && !d.allRows {
		return 0, fmt.Errorf("%w: fusion.Delete(...).Where(...) 未设置任何条件（条件链里用了空表达式也算未设置）", ErrMissingWhereClause)
	}

	m := d.table.Meta
	// BeforeDelete 钩子（无实例，按模型类型触发，target=nil）
	if err := hook.TriggerByType(ctx, m.Type, hook.BeforeDelete, nil); err != nil {
		return 0, fmt.Errorf("fusion: BeforeDelete hook: %w", err)
	}

	var sqlStr string
	var args []any
	op := "DELETE"
	// collect 非空：带 RETURNING 执行，把被删除的行回读出来（能走到这里说明方言支持）
	retCols := allColumnNames(m)
	if sd := m.SoftDeleteColumn(); sd != "" && !d.unscoped {
		// 软删除：UPDATE SET deleted_at = now() WHERE ... AND deleted_at IS NULL
		where = where.And(builder.SoftDeleteFilter(m))
		uq := builder.UpdateQuery{SetCols: []string{sd}, Where: where}
		if collect != nil {
			uq.ReturningCols = retCols
		}
		sqlStr, args = builder.BuildUPDATE(m, uq, []any{time.Now()}, d.d)
		op = "DELETE(soft)" // 日志标识软删除
	} else {
		// 硬删除：DELETE FROM ... WHERE ...
		dq := builder.DeleteQuery{Where: where}
		if collect != nil {
			dq.ReturningCols = retCols
		}
		sqlStr, args = builder.BuildDELETE(m, dq, d.d)
	}

	l := beginLog(ctx, d.execer, op, sqlStr, args)
	var n int64
	if collect != nil {
		var err error
		n, err = eachReturningRow(l, d.execer, sqlStr, args, func(_ int64, scan func(dest ...any) error) error {
			row := new(T)
			if err := scan(scanDests(m, row, retCols)...); err != nil {
				return err
			}
			*collect = append(*collect, *row)
			return nil
		})
		if err != nil {
			return n, err
		}
	} else {
		res, err := d.execer.ExecContext(l.ctx, sqlStr, args...)
		if err == nil && res != nil {
			n, _ = res.RowsAffected()
		}
		l.done(n, err)
		if err != nil {
			return 0, fmt.Errorf("fusion: delete: %w (sql=%s)", err, sqlStr)
		}
	}
	if d.expectAffected > 0 && n != int64(d.expectAffected) {
		return n, fmt.Errorf("%w: affected %d, expected %d (sql=%s)", ErrExpectAffectedMismatch, n, d.expectAffected, sqlStr)
	}

	// AfterDelete 钩子
	if err := hook.TriggerByType(ctx, m.Type, hook.AfterDelete, nil); err != nil {
		return n, fmt.Errorf("fusion: AfterDelete hook: %w", err)
	}
	return n, nil
}
