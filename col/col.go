// Package col 实现字段描述符 Col[T]。
//
// Col[T] 是模型字段类型，同时承担数据容器与查询描述符职责：
//   - 携带列名/表别名等元数据（Register 反射填充）
//   - 提供类型安全的比较方法（Eq/Gt/... → expr.Expr）
//   - 提供读写访问（Get/Set）与透明序列化（JSON/SQL）
//
// 详见 docs/DESIGN.md 决策 1、3。
package col

import (
	"database/sql/driver"
	"fmt"
	"reflect"

	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/meta"
)

// Col 是泛型字段描述符。
//
// 零值的 Col 可用于模型定义；Register 后字段携带列名等元数据。
// Col[T] 的 T 若为指针类型（如 *string），则 nil 表示数据库 NULL（见 #3）。
type Col[T any] struct {
	val   T
	set   bool   // 是否被显式 Set 过（用于 UPDATE 局部更新，见 #3）
	col   string // 数据库列名（Register 填充）
	table string // 表别名（builder 渲染时设置）
}

// --- meta.FieldDescriptor 实现 ---

// SetMeta 由 meta.Register 反射调用，填充列名与表名。
// table 存储稳定的表名（注册时确定，不可变），别名在 render 时由 builder 映射替换。
func (c *Col[T]) SetMeta(m meta.FieldMeta) {
	c.col = m.Column
	c.table = m.Table
}

// TableName 返回字段所属表名（注册时填充，稳定不变）。
// 值接收者：这样 Table.Proto 上的字段（如 Users.Proto.Name）可以不加 & 直接
// 赋给 expr.ColumnNamer / expr.ColumnRef 这类接口。
func (c Col[T]) TableName() string { return c.table }

// --- 读写访问（见 #3） ---

// Get 返回字段值。若 T 是指针类型且为 nil，表示数据库 NULL。
func (c *Col[T]) Get() T { return c.val }

// Set 设置字段值并标记为"已设置"，用于 UPDATE 局部更新。
func (c *Col[T]) Set(v T) {
	c.val = v
	c.set = true
}

// IsSet 报告字段是否被显式 Set 过。
func (c *Col[T]) IsSet() bool { return c.set }

// Reset 清除字段的 set 标志（保留当前值），让 IsSet() 回到 false。
// 用于复用对象时重置脏状态（例如把同一个 Col 切换到"全量保存"前的基线）。
// 注意：Scan 不置 set 标志（见文档"陷阱1"），加载后的对象默认全部未 dirty；
// Reset 主要服务于"显式 Set 后又想撤销 dirty"的场景，配合 Update().AllFields() 使用。
func (c *Col[T]) Reset() { c.set = false }

// MarkSet 把字段显式标记为"已设置"（脏），不改变值。与 Reset 相对。
// 用于值不是经 Set 写入、却需要参与 UPDATE 局部更新的场景，
// 典型的是请求体/缓存经 json.Unmarshal 解码后的模型：解码只写值不置脏标志
// （保持"加载/解码 ≠ 已修改"），需要保存哪些字段由调用方显式标记。
func (c *Col[T]) MarkSet() { c.set = true }

// IsZero 报告字段是否处于"零状态"——即从未被 Set 过。
// 注意：Set(0) 之后 IsZero 返回 false（用户已明确赋值，即使值是零值）。
// 这与 #3 的 set 标志语义一致：是否赋过值，而非值是否为零。
func (c *Col[T]) IsZero() bool {
	return !c.set
}

// FieldValuer 是所有 Col[T]/Rel[T] 字段类型实现的统一接口，
// 供 meta 反射收集字段信息（列名、是否赋值、SQL 值），用于 DML 生成。
type FieldValuer interface {
	ColName() string
	IsSet() bool
	SQLValue() (any, error)
}

// SQLValue 返回字段的 SQL 值（解指针、NULL 转换），供 DML 生成参数使用。
func (c *Col[T]) SQLValue() (any, error) {
	v, err := c.Value()
	return v, err
}

// --- 比较方法（返回 expr.Expr，见 #1、#2） ---

// ColName 返回列名（不含表别名），供 builder 内部与类型化的 UPSERT/UPDATE API 使用。
// 值接收者的原因见 TableName。
func (c Col[T]) ColName() string { return c.col }

// ref 返回表别名.列名的原始形式（未 quote，render 时由 Renderer quote）。
//
// 列名来自 Register 时填充的元数据。实例上自己 new 出来的 Col 不带元数据
// （Register 只填充 Table.Proto），用它构造表达式会得到空列名——过去这里
// 静默生成 `WHERE "" = $1` 这样的非法 SQL，现在直接 panic 指向正确用法（fail-fast）。
func (c Col[T]) ref() string {
	if c.col == "" {
		var zero T
		panic(fmt.Sprintf(
			"fusion: Col[%s] has no column metadata: build expressions from the registered table's Proto "+
				"(e.g. Users.Proto.Name.Eq(\"x\")), not from a hand-made model instance",
			reflect.TypeOf(zero),
		))
	}
	if c.table != "" {
		return c.table + "." + c.col
	}
	return c.col
}

// eqExpr 生成比较表达式。
func (c Col[T]) compareExpr(op string, v T) expr.Expr {
	return expr.LeafParam(c.ref(), op, v)
}

// Eq 生成等于表达式（=）。
func (c Col[T]) Eq(v T) expr.Expr { return c.compareExpr("=", v) }

// Ne 生成不等于表达式（<>）。
func (c Col[T]) Ne(v T) expr.Expr { return c.compareExpr("<>", v) }

// Gt 生成大于表达式（>）。
func (c Col[T]) Gt(v T) expr.Expr { return c.compareExpr(">", v) }

// Gte 生成大于等于表达式（>=）。
func (c Col[T]) Gte(v T) expr.Expr { return c.compareExpr(">=", v) }

// Lt 生成小于表达式（<）。
func (c Col[T]) Lt(v T) expr.Expr { return c.compareExpr("<", v) }

// Lte 生成小于等于表达式（<=）。
func (c Col[T]) Lte(v T) expr.Expr { return c.compareExpr("<=", v) }

// Like 生成模糊匹配表达式（LIKE）。
func (c Col[T]) Like(v T) expr.Expr { return c.compareExpr("LIKE", v) }

// NotLike 生成不匹配表达式（NOT LIKE）。
func (c Col[T]) NotLike(v T) expr.Expr { return c.compareExpr("NOT LIKE", v) }

// ILike 生成不区分大小写的模糊匹配：PostgreSQL 用 ILIKE；MySQL / SQLite 的 LIKE 本身就不区分大小写，
// 渲染成 LIKE。后台列表的关键字搜索（邮箱 / 姓名）用它是跨方言的。
func (c Col[T]) ILike(v T) expr.Expr { return c.compareExpr("ILIKE", v) }

// NotILike 生成不区分大小写的“不匹配”（NOT ILIKE / NOT LIKE）。
func (c Col[T]) NotILike(v T) expr.Expr { return c.compareExpr("NOT ILIKE", v) }

// EqDistinct 生成 NULL 安全等于。
// 与 Eq 不同：当值为 NULL 时，Eq 生成 "col = NULL"（永假），EqDistinct 正确匹配 NULL。
// 方言感知：PG/SQLite 用 "IS NOT DISTINCT FROM"；MySQL 用 "<=>"。
func (c Col[T]) EqDistinct(v T) expr.Expr { return expr.LeafDistinct(c.ref(), v, false) }

// NeDistinct 生成 NULL 安全不等（IS DISTINCT FROM / NOT <=>）。
func (c Col[T]) NeDistinct(v T) expr.Expr { return expr.LeafDistinct(c.ref(), v, true) }

// In 生成 IN 表达式。
func (c Col[T]) In(vs []T) expr.Expr {
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return expr.LeafMulti(c.ref(), "IN", args)
}

// NotIn 生成 NOT IN 表达式。
func (c Col[T]) NotIn(vs []T) expr.Expr {
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return expr.LeafMulti(c.ref(), "NOT IN", args)
}

// Between 生成区间表达式（col BETWEEN lo AND hi）。
func (c Col[T]) Between(lo, hi T) expr.Expr {
	return expr.LeafBetween(c.ref(), lo, hi, false)
}

// NotBetween 生成 NOT BETWEEN 表达式。
func (c Col[T]) NotBetween(lo, hi T) expr.Expr {
	return expr.LeafBetween(c.ref(), lo, hi, true)
}

// IsNull 生成 IS NULL 表达式。
func (c Col[T]) IsNull() expr.Expr {
	return expr.LeafRaw(c.ref(), "IS NULL")
}

// IsNotNull 生成 IS NOT NULL 表达式。
func (c Col[T]) IsNotNull() expr.Expr {
	return expr.LeafRaw(c.ref(), "IS NOT NULL")
}

// EqCol 生成列对列比较（用于 JOIN ON），无参数。
func (c Col[T]) EqCol(other Col[T]) expr.Expr {
	return expr.LeafColCol(c.ref(), "=", other.ref())
}

// --- Order（排序方向） ---

// Order 表示排序子句。
type Order struct {
	col string
	dir string
}

// Asc 升序。
func (c Col[T]) Asc() Order { return Order{col: c.ref(), dir: "ASC"} }

// Desc 降序。
func (c Col[T]) Desc() Order { return Order{col: c.ref(), dir: "DESC"} }

// RenderClause 渲染排序子句，d 提供列引用。
func (o Order) RenderClause(d expr.Renderer) string { return d.QuoteCol(o.col) + " " + o.dir }

// GroupCol 是 GROUP BY 项（纯列引用，无方向）。
type GroupCol struct{ ref string }

// GroupBy 生成 GROUP BY 列引用。
func (c Col[T]) GroupBy() GroupCol { return GroupCol{ref: c.ref()} }

// RenderClause 渲染 GROUP BY 列引用（实现 builder.GroupItem）。
func (g GroupCol) RenderClause(d expr.Renderer) string { return d.QuoteCol(g.ref) }

// --- 透明序列化（见决策1：JSON/SQL 全自动透明） ---

// derefAny 把 Col[T] 内的值（可能是指针）转换为 SQL 可接受的值。
//
// 三个分支（顺序关键）：
//  1. nil 接口 / typed-nil 指针 → nil（NULL）。
//     typed-nil 必须在 driver.Valuer 分支之前判定：*uuid.UUID 等类型实现了 Valuer
//     （值接收者方法），当接口持有 (*uuid.UUID)(nil) 时直接调 Value() 会在
//     nil 接收者上调值方法 → panic。Set(nil) 清空可空指针列会走此分支。
//  2. driver.Valuer（非 nil）→ 调 Value()，其 error 原样返回：
//     自定义类型校验失败不能被静默写成 NULL（那会在库里留下一条看似成功的空值）。
//  3. 其他指针 → 反射解引用
func derefAny(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return nil, nil
		}
		rv = rv.Elem()
	}
	// 解引用后的非指针值再走 Valuer / 原值
	if x, ok := rv.Interface().(driver.Valuer); ok {
		return x.Value()
	}
	return rv.Interface(), nil
}
