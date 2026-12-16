package builder

import (
	"strings"

	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/meta"
)

// InsertQuery 描述 INSERT 语句的配置。
type InsertQuery struct {
	// Cols 是要插入的列名（已注册顺序）。
	Cols []string
	// ReturningCols 是 RETURNING 子句的列（如自增主键），方言不支持时为空。
	ReturningCols []string
	// ReturningAll 为 true 时 RETURNING 模型的全部物理列（覆盖 ReturningCols），
	// 让数据库生成/默认的列（created_at、触发器维护的字段等）在插入后回填进实体。
	ReturningAll bool
	// DoUpsert 为 true 时追加 ON CONFLICT/ON DUPLICATE KEY 子句。
	DoUpsert bool
	// ConflictCols 是 UPSERT 冲突目标列名（PG/SQLite）。
	ConflictCols []string
	// UpdateCols 是 UPSERT 冲突时更新的列名。
	UpdateCols []string
	// ConflictSets 是 UPSERT 冲突时的自定义表达式 SET 列表。
	// 与 UpdateCols 互斥：ConflictSets 非空时走自定义渲染（支持累加/算术），
	// 否则走 UpdateCols 的默认覆盖语义（col = excluded.col）。
	ConflictSets []UpsertSet
	// DoNothing 为 true 时渲染"冲突即忽略"（ON CONFLICT ... DO NOTHING）。
	// 与 ConflictSets/UpdateCols 互斥（DO NOTHING 无 SET 子句）。
	DoNothing bool
	// LastInsertIDPK 非空时，让 UPSERT 的更新子句带上 `pk = LAST_INSERT_ID(pk)`（方言支持时，
	// 见 dialect.LastInsertIDPker；其它方言忽略）。主键的值不变，但语句的 LastInsertId 在
	// “插入新行 / 更新了已有行 / 值未变化”三种结果下都等于这一行的主键，不再只有新插入时可靠。
	// 调用方负责保证 pk 是本次没有提供的整型主键，且 UpdateCols/ConflictSets 没有给它赋值
	// （见 query.Inserter.lastInsertIDPK）。
	LastInsertIDPK string
}

// UpsertSet 是 ON CONFLICT 自定义 SET 子句项。
//
//	Col   — 要更新的列名（已引用）
//	Value — 右值表达式（expr.UpsertValue）
type UpsertSet struct {
	Col   string
	Value expr.UpsertValue
}

// SetCol 构造"列 = 字面量参数"的 SET 项，列来自字段描述符（如 Stocks.Proto.Qty）。
func SetCol(c expr.ColumnNamer, v any) UpsertSet {
	return UpsertSet{Col: c.ColName(), Value: expr.Literal(v)}
}

// SetExprOf 构造"列 = 表达式"的 SET 项，列来自字段描述符。
func SetExprOf(c expr.ColumnNamer, v expr.UpsertValue) UpsertSet {
	return UpsertSet{Col: c.ColName(), Value: v}
}

// BuildINSERT 生成单行 INSERT 语句。
func BuildINSERT(m *meta.ModelMeta, q InsertQuery, values []any, d dialect.Dialect) (string, []any) {
	return BuildINSERTBatch(m, q, [][]any{values}, d)
}

// BuildINSERTBatch 生成多行 INSERT 语句。
// rows 是多行值，每行按 Cols 顺序对应。所有行列数必须一致。
func BuildINSERTBatch(m *meta.ModelMeta, q InsertQuery, rows [][]any, d dialect.Dialect) (string, []any) {
	r := &renderer{d: d, aliasMap: map[string]string{}}
	args := make([]any, 0, len(rows)*len(q.Cols))
	rowPh := make([]string, len(rows))
	for ri, row := range rows {
		ph := make([]string, len(q.Cols))
		for i := range q.Cols {
			ph[i] = r.NextPlaceholder()
			args = append(args, row[i])
		}
		rowPh[ri] = "(" + strings.Join(ph, ", ") + ")"
	}

	sql := "INSERT INTO " + d.QuoteTable(m.Table) +
		" (" + quoteList(q.Cols, d) + ") VALUES " + strings.Join(rowPh, ", ")

	// UPSERT 子句
	if q.DoUpsert {
		var clause string
		switch {
		case q.DoNothing:
			// 冲突即忽略（ON CONFLICT ... DO NOTHING）。方言不支持时返回空串，
			// 由调用方（query.DoNothing）预先校验，此处不重复报错。
			clause = d.UpsertDoNothing(quoteListRaw(q.ConflictCols, d))
		case len(q.ConflictSets) > 0:
			// 自定义表达式路径（累加/算术等）
			clause = renderUpsertSets(r, d, quoteListRaw(q.ConflictCols, d), q.ConflictSets)
		default:
			// 默认覆盖语义（col = excluded.col）
			clause = d.UpsertOnConflict(quoteListRaw(q.ConflictCols, d), quoteListRaw(q.UpdateCols, d))
		}
		if q.LastInsertIDPK != "" {
			if lp, ok := d.(dialect.LastInsertIDPker); ok {
				clause = lp.PrependLastInsertID(clause, q.LastInsertIDPK)
			}
		}
		sql += clause
	}

	// RETURNING（仅方言支持时）
	retCols := q.ReturningCols
	if q.ReturningAll {
		retCols = columnNames(m)
	}
	if d.SupportsReturning() && len(retCols) > 0 {
		sql += " RETURNING " + quoteList(retCols, d)
	}

	// 合并 renderer 收集的参数（ConflictSets 的 Literal/RawExpr 参数，按渲染顺序追加在 INSERT 值之后）
	args = append(args, r.Args()...)
	return sql, args
}

// renderUpsertSets 渲染自定义 SET 表达式的 UPSERT 子句。
//
//	PG/SQLite: `ON CONFLICT (col1, col2) DO UPDATE SET "table"."a" = "table"."a" + excluded."b", ...`
//	MySQL:     `ON DUPLICATE KEY UPDATE `a` = `a` + VALUES(`b`), ...`
//
// Col 是裸列名，由本函数引用。渲染过程中通过 r（renderer）收集参数。
//
// 特别地，SET 右值的列引用强制保留表前缀（临时启用 keepPrefix）：
// PG 在 ON CONFLICT DO UPDATE SET 上下文中，裸列名（如 "available"）会与
// EXCLUDED."available" 形成歧义（SQLSTATE 42702）。保留 "stocks"."available"
// 形式可消除歧义——左操作数明确指向目标表，EXCLUDED.col 明确指向候选行。
func renderUpsertSets(r *renderer, d dialect.Dialect, conflictCols []string, sets []UpsertSet) string {
	target := d.ConflictTarget(conflictCols)
	// 临时启用 keepPrefix，让 expr.Column("table", "col") 渲染为 "table"."col"
	// 而非单表去前缀的 "col"。MySQL 不存在歧义但保留前缀也无害。
	prevKeepPrefix := r.keepPrefix
	r.keepPrefix = true
	setsSQL := make([]string, 0, len(sets))
	for _, s := range sets {
		// 裸列名引用 + 右值由 UpsertValue 渲染
		setsSQL = append(setsSQL, d.QuoteIdent(s.Col)+" = "+s.Value.RenderUpsert(r))
	}
	r.keepPrefix = prevKeepPrefix
	switch d.Name() {
	case "mysql":
		return " ON DUPLICATE KEY UPDATE " + strings.Join(setsSQL, ", ")
	default: // postgres / sqlite
		return " ON CONFLICT " + target + " DO UPDATE SET " + strings.Join(setsSQL, ", ")
	}
}

// UpdateQuery 描述 UPDATE 语句的配置。
type UpdateQuery struct {
	// SetCols 是要更新的列名（仅 set==true 的字段，见 #3 局部更新）。
	SetCols []string
	// SetExprs 是"列 = 表达式"的赋值（如 qty = qty - ?），排在 SetCols 之后。
	// 用于原子增减等不能在应用层先读后写的场景；表达式复用 UPSERT 的 expr.UpsertValue。
	SetExprs []UpsertSet
	// Where 是更新条件。
	Where expr.Expr
	// ReturningCols 是 RETURNING 子句的列（被更新的每一行回读这些列）。
	// 方言不支持 RETURNING（MySQL）时不会出现在 SQL 里，由调用方决定怎么兜底。
	ReturningCols []string
}

// BuildUPDATE 生成 UPDATE 语句的 (SQL, args)。
// values 是按 SetCols 顺序对应的 SQL 值；SetExprs 的参数紧随其后，最后是 WHERE 的参数。
func BuildUPDATE(m *meta.ModelMeta, q UpdateQuery, values []any, d dialect.Dialect) (string, []any) {
	r := &renderer{d: d, aliasMap: map[string]string{}, aliases: map[string]bool{}}
	sets := make([]string, 0, len(q.SetCols)+len(q.SetExprs))
	args := make([]any, 0, len(values)+2)
	for i := range q.SetCols {
		sets = append(sets, r.QuoteCol(q.SetCols[i])+" = "+r.NextPlaceholder())
		args = append(args, values[i])
	}
	for _, se := range q.SetExprs {
		sets = append(sets, d.QuoteIdent(se.Col)+" = "+se.Value.RenderUpsert(r))
	}

	sql := "UPDATE " + d.QuoteTable(m.Table) + " SET " + strings.Join(sets, ", ")

	if !q.Where.IsZero() {
		where := q.Where.Render(r)
		if where != "" {
			sql += " WHERE " + where
		}
	}
	sql += returningClause(q.ReturningCols, d)
	return sql, append(args, r.args...)
}

// DeleteQuery 描述 DELETE 语句的配置。
type DeleteQuery struct {
	Where expr.Expr
	// ReturningCols 是 RETURNING 子句的列（被删除的每一行回读这些列）。
	ReturningCols []string
}

// BuildDELETE 生成 DELETE 语句。
func BuildDELETE(m *meta.ModelMeta, q DeleteQuery, d dialect.Dialect) (string, []any) {
	r := &renderer{d: d, aliasMap: map[string]string{}, aliases: map[string]bool{}}
	sql := "DELETE FROM " + d.QuoteTable(m.Table)
	if !q.Where.IsZero() {
		where := q.Where.Render(r)
		if where != "" {
			sql += " WHERE " + where
		}
	}
	sql += returningClause(q.ReturningCols, d)
	return sql, r.args
}

// returningClause 渲染 " RETURNING col1, col2"；方言不支持 RETURNING 或没有列时返回空串。
func returningClause(cols []string, d dialect.Dialect) string {
	if len(cols) == 0 || !d.SupportsReturning() {
		return ""
	}
	return " RETURNING " + quoteList(cols, d)
}

// quoteList 引用列名列表并用逗号连接。
func quoteList(cols []string, d dialect.Dialect) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = d.QuoteIdent(c)
	}
	return strings.Join(out, ", ")
}

// quoteListRaw 引用列名列表（用于 UPSERT 子句）。
func quoteListRaw(cols []string, d dialect.Dialect) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = d.QuoteIdent(c)
	}
	return out
}

// columnNames 返回模型全部物理列名（排除关联），按声明顺序。
func columnNames(m *meta.ModelMeta) []string {
	out := make([]string, 0, len(m.Columns))
	for _, f := range m.Columns {
		out = append(out, f.Column)
	}
	return out
}
