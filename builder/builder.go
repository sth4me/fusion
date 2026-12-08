// Package builder 把 Query 配置 + Expr 渲染成最终的 (SQL, args)。
//
// builder 实现 expr.Renderer（占位符/列引用/参数收集），并组装 SELECT 语句。
//
// 详见 docs/DESIGN.md 决策 1、3、4。
package builder

import (
	"strings"

	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/meta"
)

// renderer 是 expr.Renderer 的实现，绑定方言与表名→别名映射。
// 列引用形如 "表名.列名"（稳定，注册时确定），render 时表名按 aliasMap 替换为别名。
// 若表名不在 aliasMap 中（如单表 DML），则去掉表前缀只输出列名。
// 这样 Expr 完全不可变，别名仅在 render 时解析，并发安全。
type renderer struct {
	d          dialect.Dialect
	phIdx      int               // 占位符计数器
	args       []any             // 收集的参数
	aliasMap   map[string]string // 表名→别名（如 users→u）
	aliases    map[string]bool   // 本查询里声明的全部别名（主表 + 各连接表）
	keepPrefix bool              // true=保留未知表前缀（子查询引用外层表用）
}

// newRenderer 为一条 SELECT 建立渲染器：解析主表别名与各连接表别名。
//
// 别名规则：
//   - 显式别名照用（Query.As / Join 的 alias 参数）。
//   - 有 JOIN 时，主表即使没起别名也用表名限定（FROM "users" ... 引用 "users"."id"）：
//     否则列引用会去掉表前缀，与连接表的同名列形成歧义。
//   - 连接表没起别名时同样用表名限定。
//   - 所有别名进入 aliases：Table.As(alias) 产出的"别名视图"列以 alias 为限定名，
//     渲染时据此保留（自连接场景）。
func newRenderer(m *meta.ModelMeta, q SelectQuery, d dialect.Dialect, keepPrefix bool) *renderer {
	r := &renderer{d: d, aliasMap: map[string]string{}, aliases: map[string]bool{}, keepPrefix: keepPrefix}
	r.setAliases(m, q)
	return r
}

// setAliases 按一条 SELECT 的主表/连接表声明重建别名映射（复合查询每条 arm 重设一次）。
func (r *renderer) setAliases(m *meta.ModelMeta, q SelectQuery) {
	mainAlias := q.Alias
	if mainAlias == "" && len(q.Joins) > 0 {
		mainAlias = m.Table
	}
	if mainAlias != "" {
		r.aliasMap[m.Table] = mainAlias
		r.aliases[mainAlias] = true
	}
	for _, j := range q.Joins {
		a := j.Alias
		if a == "" {
			a = j.Table
		}
		// 自连接（连接的就是主表本身）：按表名引用的字段一律指主表，连接侧必须用
		// Table.As(alias) 的别名视图引用。否则连接表的别名会反过来抢走主表的名字。
		if j.Table != m.Table || mainAlias == "" {
			r.aliasMap[j.Table] = a
		}
		r.aliases[a] = true
	}
}

func (r *renderer) NextPlaceholder() string {
	r.phIdx++
	return r.d.Placeholder(r.phIdx)
}

// DialectName 实现 expr.DialectNamer，供 EqDistinct 等方言感知表达式查询。
func (r *renderer) DialectName() string { return r.d.Name() }

func (r *renderer) AddParam(v any) { r.args = append(r.args, v) }

// QuoteCol 引用列引用。输入形如 "表名.列名" 或 "列名"。
//   - 表名在 aliasMap 中：替换为别名（如 users.name → u.name）
//   - 限定名是本查询声明的别名（Table.As 视图的列）：按别名输出（如 m.id → "m"."id"）
//   - keepPrefix（子查询）：保留表前缀（引用外层表）
//   - 其它（单表场景）：去掉表前缀，只输出列名（避免 users.id 在单表 UPDATE 报错）
func (r *renderer) QuoteCol(tableCol string) string {
	if i := strings.IndexByte(tableCol, '.'); i >= 0 {
		left := tableCol[:i]
		col := tableCol[i+1:]
		if alias, ok := r.aliasMap[left]; ok {
			return r.d.QuoteIdent(alias) + "." + r.d.QuoteIdent(col)
		}
		if r.keepPrefix || r.aliases[left] {
			return r.d.QuoteIdent(left) + "." + r.d.QuoteIdent(col)
		}
		// 单表场景：去前缀只输出列名
		return r.d.QuoteIdent(col)
	}
	return r.d.QuoteIdent(tableCol)
}

// SoftDeleteFilter 返回软删除模型的自动过滤条件（deleted_at IS NULL）。
// 非软删除模型返回零值 Expr（IsZero 为 true）。查询、更新、预加载统一用它，
// 保证"软删除的行对任何读取/写入路径都不可见"。
func SoftDeleteFilter(m *meta.ModelMeta) expr.Expr {
	sd := m.SoftDeleteColumn()
	if sd == "" {
		return expr.Expr{}
	}
	return expr.LeafRaw(m.Table+"."+sd, "IS NULL")
}

// ExcludedRef 实现 expr.Renderer，委托给方言渲染 UPSERT 候选值引用。
func (r *renderer) ExcludedRef(col string) string { return r.d.ExcludedRef(r.d.QuoteIdent(col)) }

// Args 返回已收集的参数。
func (r *renderer) Args() []any { return r.args }

// OrderItem 是排序子句项的最小接口。col.Order 实现它。
type OrderItem interface {
	RenderClause(r expr.Renderer) string
}

// SelectItem 是投影项接口。col.SelectItem 实现它。
type SelectItem interface {
	RenderSelect(r expr.Renderer) string
}

// JoinSpec 描述一个 JOIN 子句。
type JoinSpec struct {
	Kind  string    // "INNER"/"LEFT"/"RIGHT"/"FULL"
	Table string    // 被连接表名
	Alias string    // 表别名
	On    expr.Expr // ON 条件（EqCol 组合）
}

// GroupItem 是 GROUP BY 项接口（col.Col 实现 RenderClause）。
type GroupItem interface {
	RenderClause(r expr.Renderer) string
}

// SelectQuery 描述一个 SELECT 查询的配置。
type SelectQuery struct {
	Table      string       // 主表名
	Alias      string       // 主表别名
	SelectCols []SelectItem // 投影列（空则整表所有列，向后兼容）
	Joins      []JoinSpec   // JOIN 子句
	Where      expr.Expr
	GroupBy    []GroupItem // GROUP BY 项
	Having     expr.Expr
	Orders     []OrderItem // 排序子句
	Distinct   bool
	Limit      int
	Offset     int
	LockClause string    // 锁子句（"FOR UPDATE"/"FOR SHARE"/"FOR UPDATE NOWAIT"等，空=无锁）
	CTEs       []CTESpec // WITH 子句（CTE，含递归）；渲染在 SELECT 之前
}

// CTESpec 描述一个 CTE（公用表表达式）。
//
// 实现策略：CTE 体用原始 SQL + 参数（SQL 原样拼入，参数并入外层 renderer）。
// 原因：CTE 内部可能 FROM 一个 CTE 名（无对应注册模型），无法走模型驱动的 builder；
// 原始 SQL 是最灵活且与 Raw 兜底哲学一致的方式。
type CTESpec struct {
	Name      string   // CTE 名（被主查询/递归引用）
	Recursive bool     // 是否递归（WITH RECURSIVE）
	Columns   []string // 可选：CTE 列名列表（CTE 名后的 (col1, col2)）
	SQL       string   // CTE 体的 SQL（不含外层括号；占位符用 ?，渲染时重写为外层序号）
	Args      []any    // CTE 体的参数（与 SQL 中 ? 一一对应）
}

// BuildSubquerySQL 生成子查询 SQL（keepPrefix=true，保留外层表引用）。
// 供 EXISTS/IN 子查询用。
func BuildSubquerySQL(m *meta.ModelMeta, q SelectQuery, d dialect.Dialect) (string, []any) {
	r := newRenderer(m, q, d, true)
	return buildSelectBody(r, m, q, d), r.args
}

// BuildSELECT 生成 SELECT 语句的 (SQL, args)。
// m 提供列名列表（仅当 SelectCols 为空时用于整表投影）；d 提供方言。
// 别名解析见 newRenderer：有 JOIN 时未起别名的主表/连接表一律用表名限定列引用。
func BuildSELECT(m *meta.ModelMeta, q SelectQuery, d dialect.Dialect) (string, []any) {
	r := newRenderer(m, q, d, false)
	return buildSelectBody(r, m, q, d), r.args
}

// buildSelectBody 用给定 renderer 生成 SELECT 语句主体（不含参数返回，参数在 r.args）。
func buildSelectBody(r *renderer, m *meta.ModelMeta, q SelectQuery, d dialect.Dialect) string {
	// renderer 已绑定方言（r.d），统一用它（兼容 d 参数为 nil 的子查询场景）
	di := r.d

	// WITH（CTE）：渲染在 SELECT 之前；CTE 参数先并入 renderer，保证占位符序号连续。
	var sql string
	if len(q.CTEs) > 0 {
		sql = renderCTEs(r, q.CTEs) + " "
	}

	// SELECT 列：有 SelectCols 用投影项，否则整表所有列（向后兼容）
	var colParts []string
	if len(q.SelectCols) > 0 {
		colParts = make([]string, 0, len(q.SelectCols))
		for _, item := range q.SelectCols {
			colParts = append(colParts, item.RenderSelect(r))
		}
	} else {
		colParts = make([]string, 0, len(m.Fields))
		for _, f := range m.Fields {
			if f.IsRelation {
				continue
			}
			// 用稳定的 表名.列名，renderer 的 QuoteCol 会按 aliasMap 替换表名为别名
			colParts = append(colParts, r.QuoteCol(f.Table+"."+f.Column))
		}
	}

	prefix := "SELECT "
	if q.Distinct {
		prefix = "SELECT DISTINCT "
	}
	sql += prefix + strings.Join(colParts, ", ") + " FROM " + di.QuoteTable(m.Table)
	if q.Alias != "" {
		sql += " AS " + di.QuoteIdent(q.Alias)
	}

	// JOIN
	for _, j := range q.Joins {
		sql += " " + j.Kind + " JOIN " + di.QuoteTable(j.Table)
		if j.Alias != "" {
			sql += " AS " + di.QuoteIdent(j.Alias)
		}
		if !j.On.IsZero() {
			sql += " ON " + j.On.Render(r)
		}
	}

	// WHERE
	if !q.Where.IsZero() {
		where := q.Where.Render(r)
		if where != "" {
			sql += " WHERE " + where
		}
	}

	// GROUP BY
	if len(q.GroupBy) > 0 {
		parts := make([]string, 0, len(q.GroupBy))
		for _, g := range q.GroupBy {
			parts = append(parts, g.RenderClause(r))
		}
		sql += " GROUP BY " + strings.Join(parts, ", ")
	}

	// HAVING
	if !q.Having.IsZero() {
		having := q.Having.Render(r)
		if having != "" {
			sql += " HAVING " + having
		}
	}

	// ORDER BY
	if len(q.Orders) > 0 {
		parts := make([]string, 0, len(q.Orders))
		for _, o := range q.Orders {
			parts = append(parts, o.RenderClause(r))
		}
		sql += " ORDER BY " + strings.Join(parts, ", ")
	}

	// LIMIT / OFFSET
	if q.Limit > 0 {
		sql += " LIMIT " + di.Placeholder(r.phIdx+1)
		r.phIdx++
		r.args = append(r.args, q.Limit)
	}
	if q.Offset > 0 {
		sql += " OFFSET " + di.Placeholder(r.phIdx+1)
		r.phIdx++
		r.args = append(r.args, q.Offset)
	}

	// 锁子句（FOR UPDATE/FOR SHARE，在 LIMIT 之后）
	if q.LockClause != "" {
		sql += " " + q.LockClause
	}

	return sql
}

// renderCTEs 渲染 WITH 子句（含递归）：`WITH [RECURSIVE] name[(cols)] AS (body), ...`。
// 每个 CTE body 中的 ? 占位符按出现顺序重写为 renderer 的编号（参数并入 r.args）。
// 不含末尾空格；调用方负责拼接。
func renderCTEs(r *renderer, ctes []CTESpec) string {
	recursive := false
	for _, c := range ctes {
		if c.Recursive {
			recursive = true
			break
		}
	}
	prefix := "WITH "
	if recursive {
		prefix = "WITH RECURSIVE "
	}
	parts := make([]string, 0, len(ctes))
	for _, c := range ctes {
		body := rewritePlaceholdersInto(r, c.SQL, c.Args)
		var s string
		if len(c.Columns) > 0 {
			cols := make([]string, len(c.Columns))
			for i, col := range c.Columns {
				cols[i] = r.d.QuoteIdent(col)
			}
			s = r.d.QuoteIdent(c.Name) + " (" + strings.Join(cols, ", ") + ") AS (" + body + ")"
		} else {
			s = r.d.QuoteIdent(c.Name) + " AS (" + body + ")"
		}
		parts = append(parts, s)
	}
	return prefix + strings.Join(parts, ", ")
}

// rewritePlaceholdersInto 把 CTE 体的占位符重写为 renderer 的编号，并把对应参数依次 AddParam。
// 返回重写后的 SQL。
//
// 两种占位符风格按 SQL 文本自动识别（跳过字符串字面量与注释）：
//   - 顺序风格（?）：每个 ? 依出现顺序消费一个实参。
//   - 位置风格（$N，PostgreSQL）：第 N 个占位符对应第 N 个实参，同一个 $1 可以出现多次。
//     按出现顺序去消费实参会把第二次出现的 $1 错配给第 2 个实参，所以这里按位置映射，
//     同一位置的多次出现共用同一个新编号。一旦识别为位置风格，文本里的 ? 不再当作占位符
//     （在 PostgreSQL 里它是 jsonb 的"键是否存在"运算符）。
func rewritePlaceholdersInto(r *renderer, sqlStr string, args []any) string {
	var out strings.Builder
	out.Grow(len(sqlStr))
	posix := hasPositionalPlaceholder(sqlStr)
	seen := map[int]string{} // 旧位置 N → 新占位符
	argIdx := 0
	i := 0
	for i < len(sqlStr) {
		// 跳过字符串字面量/注释（其内的 ?/$N 不是占位符）
		if next := expr.SkipNonCode(sqlStr, i); next > i {
			out.WriteString(sqlStr[i:next])
			i = next
			continue
		}
		ch := sqlStr[i]
		if ch == '?' && !posix {
			if argIdx < len(args) {
				r.AddParam(args[argIdx])
				argIdx++
			}
			out.WriteString(r.NextPlaceholder())
			i++
			continue
		}
		if ch == '$' && i+1 < len(sqlStr) && sqlStr[i+1] >= '1' && sqlStr[i+1] <= '9' {
			j := i + 1
			for j < len(sqlStr) && sqlStr[j] >= '0' && sqlStr[j] <= '9' {
				j++
			}
			ph, ok := seen[idxOf(sqlStr[i+1:j])]
			if !ok {
				n := idxOf(sqlStr[i+1 : j])
				if n >= 1 && n <= len(args) {
					r.AddParam(args[n-1])
				}
				ph = r.NextPlaceholder()
				seen[n] = ph
			}
			out.WriteString(ph)
			i = j
			continue
		}
		out.WriteByte(ch)
		i++
	}
	return out.String()
}

// hasPositionalPlaceholder 报告 SQL 代码部分（不含字面量/注释）是否出现 $N 风格占位符。
func hasPositionalPlaceholder(sqlStr string) bool {
	for i := 0; i < len(sqlStr); {
		if next := expr.SkipNonCode(sqlStr, i); next > i {
			i = next
			continue
		}
		if sqlStr[i] == '$' && i+1 < len(sqlStr) && sqlStr[i+1] >= '1' && sqlStr[i+1] <= '9' {
			return true
		}
		i++
	}
	return false
}

func idxOf(digits string) int {
	n := 0
	for i := 0; i < len(digits); i++ {
		n = n*10 + int(digits[i]-'0')
		if n > 1<<30 {
			return 1 << 30
		}
	}
	return n
}
