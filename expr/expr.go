// Package expr 实现类型安全的 SQL 表达式树。
//
// 表达式用节点树（Leaf/And/Or/Not）表示，render 时采用「同类扁平 + 跨类括号」
// 策略：同类（Or/Or、And/And）扁平化不加括号（结合律保证等价）；跨类一律加括号，
// 因此完全不依赖 SQL 默认运算符优先级，用户构建时无需背诵 AND>OR。
//
// 详见 docs/DESIGN.md #1。
package expr

// nodeKind 标识节点类别，用于 render 判定同类/跨类。
type nodeKind int

const (
	kindLeaf nodeKind = iota // 叶节点（比较、IS NULL 等）
	kindAnd
	kindOr
	kindNot
)

// nodeImpl 是所有节点类型的公共接口。
type nodeImpl interface {
	kind() nodeKind
	// render 生成 SQL 片段。parentKind 为父节点类别（根节点为 kindLeaf）。
	render(parentKind nodeKind, d Renderer) string
}

// Renderer 抽象 SQL 占位符生成、列引用与参数收集。
// 由 builder 提供：render 过程中按树遍历顺序收集参数、生成占位符、引用列名。
type Renderer interface {
	// NextPlaceholder 返回下一个占位符（PostgreSQL $1/$2/…，MySQL 固定 ?），
	// 内部维护序号，每次调用递增。
	NextPlaceholder() string
	// AddParam 收集一个参数值。
	AddParam(v any)
	// QuoteCol 引用一个列引用表达式（可能含表别名前缀 "t0.name"），
	// 按各方言分别 quote（PG/SQLite: "t0"."name"；MySQL: `t0`.`name`）。
	QuoteCol(tableCol string) string
	// ExcludedRef 引用 UPSERT 场景下"插入候选值"（EXCLUDED.col 或 VALUES(col)）。
	// 由 UpsertValue 表达式（Excluded/Column 的累加等）使用。
	// 旧实现（自定义 Renderer）返回空串即可，不影响 SELECT/WHERE 路径。
	ExcludedRef(col string) string
}

// DialectNamer 是 Renderer 可选实现的接口，供需要方言感知的表达式（如 EqDistinct
// 的 NULL 安全比较）查询当前方言名。未实现时表达式退化为标准 SQL（PG/SQLite 兼容）。
// builder.renderer 实现；测试用 mini renderer 可不实现（走默认分支）。
type DialectNamer interface {
	DialectName() string
}

// paramCollector 由 builder 实现，render 时按遍历顺序收集参数。
// （已合并进 Renderer，保留接口名供旧代码引用兼容。）
type paramCollector = Renderer

// Expr 是不可变的布尔表达式。零值表示空条件，请用构造函数创建。
type Expr struct{ n nodeImpl }

// IsZero 报告 e 是否为空表达式（未设置条件）。
func (e Expr) IsZero() bool { return e.n == nil }

// And 将 e 与 others 用 AND 连接，返回新表达式。
func (e Expr) And(others ...Expr) Expr {
	if e.n == nil {
		return join(kindAnd, others)
	}
	all := make([]Expr, 0, 1+len(others))
	all = append(all, e)
	for _, o := range others {
		if o.n != nil {
			all = append(all, o)
		}
	}
	return join(kindAnd, all)
}

// Or 将 e 与 others 用 OR 连接，返回新表达式。
func (e Expr) Or(others ...Expr) Expr {
	if e.n == nil {
		return join(kindOr, others)
	}
	all := make([]Expr, 0, 1+len(others))
	all = append(all, e)
	for _, o := range others {
		if o.n != nil {
			all = append(all, o)
		}
	}
	return join(kindOr, all)
}

// Not 对 e 取反，返回 NOT (e)。
func (e Expr) Not() Expr {
	if e.n == nil {
		return e
	}
	return Expr{n: notNode{child: e}}
}

// Node 返回内部节点，供 builder 调用 render。
func (e Expr) Node() nodeImpl { return e.n }

// join 把同层同类的子表达式合并为一个复合节点。
func join(k nodeKind, children []Expr) Expr {
	nonNil := make([]Expr, 0, len(children))
	for _, c := range children {
		if c.n != nil {
			nonNil = append(nonNil, c)
		}
	}
	switch len(nonNil) {
	case 0:
		return Expr{}
	case 1:
		return nonNil[0]
	default:
		return Expr{n: composite{kindVal: k, children: nonNil}}
	}
}

// composite 是 And/Or 的统一载体。
type composite struct {
	kindVal  nodeKind
	children []Expr
}

func (c composite) kind() nodeKind { return c.kindVal }

func (c composite) render(parentKind nodeKind, d Renderer) string {
	op := " AND "
	if c.kindVal == kindOr {
		op = " OR "
	}
	parts := make([]string, 0, len(c.children))
	for _, child := range c.children {
		parts = append(parts, child.n.render(c.kindVal, d))
	}
	body := joinStrings(parts, op)
	// 与父节点同类 → 不加括号（同层扁平）；跨类 → 加括号；根节点不加括号。
	if c.kindVal != parentKind && parentKind != kindLeaf {
		return "(" + body + ")"
	}
	return body
}

// notNode 是 NOT 的载体。
type notNode struct{ child Expr }

func (n notNode) kind() nodeKind { return kindNot }

func (n notNode) render(_ nodeKind, d Renderer) string {
	ck := n.child.n.kind()
	// 传 kindLeaf 让子节点不再因"跨类"自行加括号——NOT 统一负责括号。
	inner := n.child.n.render(kindLeaf, d)
	// NOT 的操作数：叶节点不加括号（NOT x）；组合节点加括号（NOT (a AND b)）。
	if ck == kindLeaf {
		return "NOT " + inner
	}
	return "NOT (" + inner + ")"
}

// leafSpec 描述一个叶比较的各部分，render 时由 Renderer 生成占位符。
// 例如 col=name, op="=", param="alice" → "name = $1"，参数收集 "alice"。
type leafSpec struct {
	col   string // 列名（已含表别名前缀，如 t0.name）
	op    string // 运算符：=, >, IS NULL, IN, ...
	param any    // 参数值；op 为 IS NULL/IS NOT NULL 时为 nil 且不收集
	multi []any  // IN 等多值运算符的参数列表；非空时 param 忽略
}

// LeafParam 用列名、运算符、单个参数构造一个叶节点。
// 供 col 包使用：col 已算好列名，op 是运算符，param 是比较值。
func LeafParam(col, op string, param any) Expr {
	return Expr{n: leafNode{s: leafSpec{col: col, op: op, param: param}}}
}

// LeafRawSQL 用原始左操作数（不 quote，如聚合函数 COUNT(*)）、运算符、参数构造叶节点。
// 用于 HAVING 聚合比较（聚合函数不该被当列名引用）。
func LeafRawSQL(leftExpr, op string, param any) Expr {
	return Expr{n: rawLeafNode{left: leftExpr, op: op, param: param}}
}

// LeafDistinct 构造 NULL 安全比较（EqDistinct/NeDistinct 用）。
// negate=false → "IS NOT DISTINCT FROM"（PG/SQLite）；MySQL 退化为 "<=>"。
// negate=true  → "IS DISTINCT FROM"（PG/SQLite）；MySQL 退化为 "NOT <=>".
// 渲染时按 Renderer 的方言选操作符（实现 DialectNamer 时取方言名，否则标准 SQL）。
func LeafDistinct(col string, param any, negate bool) Expr {
	return Expr{n: distinctLeafNode{col: col, param: param, negate: negate}}
}

// LeafBetween 生成 BETWEEN/NOT BETWEEN 表达式。
func LeafBetween(col string, lo, hi any, negate bool) Expr {
	return Expr{n: betweenNode{col: col, lo: lo, hi: hi, negate: negate}}
}

// betweenNode 是 BETWEEN 的载体。
type betweenNode struct {
	col    string
	lo, hi any
	negate bool
}

func (betweenNode) kind() nodeKind { return kindLeaf }
func (b betweenNode) render(_ nodeKind, d Renderer) string {
	d.AddParam(b.lo)
	d.AddParam(b.hi)
	op := "BETWEEN"
	if b.negate {
		op = "NOT BETWEEN"
	}
	return d.QuoteCol(b.col) + " " + op + " " + d.NextPlaceholder() + " AND " + d.NextPlaceholder()
}

// rawLeafNode 是原始左操作数的叶节点（不 quote，用于聚合函数）。
type rawLeafNode struct {
	left  string // 原始 SQL 片段（如 "COUNT(*)"），不 quote
	op    string
	param any
}

func (rawLeafNode) kind() nodeKind { return kindLeaf }
func (r rawLeafNode) render(_ nodeKind, d Renderer) string {
	d.AddParam(r.param)
	return r.left + " " + r.op + " " + d.NextPlaceholder()
}

// distinctLeafNode 是 NULL 安全比较节点（EqDistinct/NeDistinct）。
// 渲染时按方言选操作符：MySQL 用 <=> / NOT <=>；其他（PG/SQLite）用 IS NOT DISTINCT FROM。
type distinctLeafNode struct {
	col    string
	param  any
	negate bool // true = 不等（IS DISTINCT FROM / NOT <=>）
}

func (distinctLeafNode) kind() nodeKind { return kindLeaf }
func (n distinctLeafNode) render(_ nodeKind, d Renderer) string {
	op := "IS NOT DISTINCT FROM"
	if n.negate {
		op = "IS DISTINCT FROM"
	}
	// 方言感知：MySQL 用 <=> 语法
	if dn, ok := d.(DialectNamer); ok && dn.DialectName() == "mysql" {
		if n.negate {
			op = "<=>" // 不等用 NOT(col <=> ?)，简化为下面处理
		} else {
			op = "<=>"
		}
	}
	d.AddParam(n.param)
	// MySQL 的 NOT <=> 需要写成 NOT (col <=> ?)；IS DISTINCT FROM 直接 col IS DISTINCT FROM ?
	if n.negate && op == "<=>" {
		return "NOT (" + d.QuoteCol(n.col) + " <=> " + d.NextPlaceholder() + ")"
	}
	return d.QuoteCol(n.col) + " " + op + " " + d.NextPlaceholder()
}

// LeafMulti 用列名、运算符、多值参数构造叶节点（用于 IN）。
func LeafMulti(col, op string, params []any) Expr {
	return Expr{n: leafNode{s: leafSpec{col: col, op: op, multi: params}}}
}

// LeafRaw 用列名、运算符构造无参叶节点（用于 IS NULL / IS NOT NULL）。
func LeafRaw(col, op string) Expr {
	return Expr{n: leafNode{s: leafSpec{col: col, op: op}}}
}

// LeafColCol 用于列与列比较（JOIN ON），如 "t0.dept_id = t1.id"，无参数。
func LeafColCol(leftCol, op, rightCol string) Expr {
	return Expr{n: leafNode{s: leafSpec{col: leftCol, op: op, param: rightCol, multi: []any{nil}}, colCol: true, rightCol: rightCol}}
}

type leafNode struct {
	s        leafSpec
	colCol   bool // 列对列比较（无占位符）
	rightCol string
}

func (l leafNode) kind() nodeKind { return kindLeaf }

func (l leafNode) render(_ nodeKind, d Renderer) string {
	col := d.QuoteCol(l.s.col)
	if l.colCol {
		return col + " " + l.s.op + " " + d.QuoteCol(l.rightCol)
	}
	if l.s.op == "IS NULL" || l.s.op == "IS NOT NULL" {
		return col + " " + l.s.op
	}
	if l.s.op == "IN" || l.s.op == "NOT IN" {
		// 空列表：IN 恒假、NOT IN 恒真（标准语义）。
		// 不能落到下面的单值分支——那里会渲染成 "col IN ?" 的非法 SQL。
		if len(l.s.multi) == 0 {
			if l.s.op == "IN" {
				return "1 = 0"
			}
			return "1 = 1"
		}
		// IN (?, ?)
		ph := make([]string, len(l.s.multi))
		for i, v := range l.s.multi {
			d.AddParam(v)
			ph[i] = d.NextPlaceholder()
		}
		return col + " " + l.s.op + " (" + joinStrings(ph, ", ") + ")"
	}
	// 单值比较
	d.AddParam(l.s.param)
	op := l.s.op
	if op == "ILIKE" || op == "NOT ILIKE" {
		// ILIKE 是 PostgreSQL 的关键字；MySQL / SQLite 的 LIKE 本身就不区分大小写，直接用 LIKE。
		if dn, ok := d.(DialectNamer); ok && (dn.DialectName() == "mysql" || dn.DialectName() == "sqlite") {
			if op == "ILIKE" {
				op = "LIKE"
			} else {
				op = "NOT LIKE"
			}
		}
	}
	return col + " " + op + " " + d.NextPlaceholder()
}

// Render 生成最终的 WHERE 子句 SQL（不含 "WHERE" 关键字）。
// d 提供占位符并收集参数。空表达式返回空串。
func (e Expr) Render(d Renderer) string {
	if e.n == nil {
		return ""
	}
	return e.n.render(kindLeaf, d)
}

func joinStrings(parts []string, sep string) string {
	out := parts[0]
	for _, p := range parts[1:] {
		out += sep + p
	}
	return out
}

// SubqueryProvider 由能生成子查询 SQL 的对象实现（如 query.Query）。
// BuildSubquery 返回子查询 SQL（不含外层括号）和参数；
// 参数由调用方（subqueryNode.render）并入外层 Renderer，占位符自动重写。
type SubqueryProvider interface {
	// SubquerySQL 返回子查询 SQL 和参数（参数顺序与 SQL 中占位符顺序一致）。
	SubquerySQL() (sql string, args []any)
}

// Exists 生成 EXISTS 子查询表达式。
// sub 为实现了 SubqueryProvider 的对象（如 query.Query）。
func Exists(sub SubqueryProvider) Expr {
	return Expr{n: subqueryNode{provider: sub, opKind: "EXISTS", negate: false}}
}

// NotExists 生成 NOT EXISTS 子查询表达式。
func NotExists(sub SubqueryProvider) Expr {
	return Expr{n: subqueryNode{provider: sub, opKind: "EXISTS", negate: true}}
}

// InSubquery 生成 col IN (子查询) 表达式。
func InSubquery(col string, sub SubqueryProvider) Expr {
	return Expr{n: subqueryNode{provider: sub, opKind: "IN", col: col, negate: false}}
}

// NotInSubquery 生成 col NOT IN (子查询) 表达式。
func NotInSubquery(col string, sub SubqueryProvider) Expr {
	return Expr{n: subqueryNode{provider: sub, opKind: "IN", col: col, negate: true}}
}

// subqueryNode 是子查询节点（EXISTS / IN 子查询）。
type subqueryNode struct {
	provider SubqueryProvider
	opKind   string // "EXISTS" 或 "IN"
	col      string // IN 子查询的列引用
	negate   bool
}

func (subqueryNode) kind() nodeKind { return kindLeaf }

func (s subqueryNode) render(_ nodeKind, d Renderer) string {
	subSQL, args := s.provider.SubquerySQL()
	rewritten := rewritePlaceholders(subSQL, args, d)
	if s.opKind == "EXISTS" {
		if s.negate {
			return "NOT EXISTS (" + rewritten + ")"
		}
		return "EXISTS (" + rewritten + ")"
	}
	// IN 子查询
	op := "IN"
	if s.negate {
		op = "NOT IN"
	}
	return d.QuoteCol(s.col) + " " + op + " (" + rewritten + ")"
}

// rewritePlaceholders 把子查询 SQL 中的占位符（? 或 $N）逐个替换为外层
// Renderer 的 NextPlaceholder()，同时通过 AddParam 把对应参数并入外层。
// 子查询 SQL 和 args 的占位符顺序必须一致（由 builder 保证）。
func rewritePlaceholders(subSQL string, args []any, d Renderer) string {
	out := make([]byte, 0, len(subSQL)+len(args)*4)
	argIdx := 0
	for i := 0; i < len(subSQL); {
		// 跳过字符串字面量/注释（其内的 ?/$N 不是占位符）
		if next := SkipNonCode(subSQL, i); next > i {
			out = append(out, subSQL[i:next]...)
			i = next
			continue
		}
		c := subSQL[i]
		if c == '?' {
			// MySQL/SQLite 风格占位符
			if argIdx < len(args) {
				d.AddParam(args[argIdx])
				argIdx++
			}
			out = append(out, []byte(d.NextPlaceholder())...)
			i++
			continue
		}
		if c == '$' && i+1 < len(subSQL) && subSQL[i+1] >= '0' && subSQL[i+1] <= '9' {
			// PostgreSQL 风格 $N 占位符
			j := i + 1
			for j < len(subSQL) && subSQL[j] >= '0' && subSQL[j] <= '9' {
				j++
			}
			if argIdx < len(args) {
				d.AddParam(args[argIdx])
				argIdx++
			}
			out = append(out, []byte(d.NextPlaceholder())...)
			i = j
			continue
		}
		out = append(out, c)
		i++
	}
	return string(out)
}

// SkipNonCode 报告从索引 i 开始是否是字符串字面量（'...'）、行注释（-- ...）或
// 块注释（/* ... */）。若是，返回该结构结束后的索引；否则返回 i（原样）。
//
// 用于占位符扫描器（rewritePlaceholders / rewritePlaceholdersInto /
// mapPlaceholdersToColumns）跳过字面量/注释内部的 ? 或 $N，避免误判。
//
// SQL 标准字符串字面量用单引号，转义为 ”（双单引号）；不支持反斜杠转义
// （MySQL 默认开启 NO_BACKSLASH_ESCAPES 之外的行为，但标准 SQL 用 ”）。
func SkipNonCode(sql string, i int) int {
	if i >= len(sql) {
		return i
	}
	switch sql[i] {
	case '\'':
		// 跳到匹配的结束 '（'' 是转义，继续）
		j := i + 1
		for j < len(sql) {
			if sql[j] == '\'' {
				if j+1 < len(sql) && sql[j+1] == '\'' {
					j += 2 // 转义的单引号
					continue
				}
				return j + 1
			}
			j++
		}
		return j // 未闭合，跳到末尾
	case '-':
		if i+1 < len(sql) && sql[i+1] == '-' {
			// 行注释：跳到 \n
			j := i + 2
			for j < len(sql) && sql[j] != '\n' {
				j++
			}
			return j
		}
		return i
	case '/':
		if i+1 < len(sql) && sql[i+1] == '*' {
			// 块注释：跳到 */
			j := i + 2
			for j+1 < len(sql) {
				if sql[j] == '*' && sql[j+1] == '/' {
					return j + 2
				}
				j++
			}
			return len(sql)
		}
		return i
	}
	return i
}

// =====================================================================
// UpsertValue: ON CONFLICT 自定义表达式（累加/算术等）
// =====================================================================

// UpsertValue 是“值的表达式”：SET col = <expr> 的右值、SELECT 投影、聚合参数、比较的操作数。
// 与 expr.Expr（布尔表达式，WHERE 用）不同：UpsertValue 是标量，
// 支持 EXCLUDED.col / 表.col / 字面量 / 算术 / 函数 / CASE / 原始片段。
//
// 现在的正式名字是 Scalar（类型别名，见 scalar.go）；UpsertValue 这个名字保留给既有代码。
//
// 例：库存累加 stocks.available + excluded.available
//
//	expr.Add(expr.Column("stocks", "available"), expr.Excluded("available"))
type UpsertValue interface {
	// RenderUpsert 渲染为 SQL 片段（不含"列名="前缀），参数经 Renderer 收集。
	RenderUpsert(r Renderer) string
}

// --- 节点实现 ---

// upExcluded 引用插入候选行的列值（EXCLUDED.col / VALUES(col)）。
type upExcluded struct{ col string }

func (e upExcluded) RenderUpsert(r Renderer) string { return r.ExcludedRef(e.col) }

// upTableCol 引用当前表已有行的列值（用于累加：stocks.col + excluded.col）。
type upTableCol struct{ table, col string }

func (c upTableCol) RenderUpsert(r Renderer) string {
	if c.table != "" {
		return r.QuoteCol(c.table + "." + c.col)
	}
	return r.QuoteCol(c.col)
}

// upRaw 字面量或带参数的原始 SQL 片段（复杂场景兜底）。
// 用 ? 作占位符，render 时由 Renderer 替换为方言占位符。
type upRaw struct {
	sql  string
	args []any
}

func (v upRaw) RenderUpsert(r Renderer) string {
	if len(v.args) == 0 {
		return v.sql
	}
	return RewritePlaceholders(v.sql, v.args, r)
}

// upBinary 算术组合（+/-/*//）。
type upBinary struct {
	op          string
	left, right UpsertValue
}

func (b upBinary) RenderUpsert(r Renderer) string {
	return "(" + b.left.RenderUpsert(r) + " " + b.op + " " + b.right.RenderUpsert(r) + ")"
}

// upParen 显式括号包裹（组合优先级控制）。
type upParen struct{ inner UpsertValue }

func (p upParen) RenderUpsert(r Renderer) string { return "(" + p.inner.RenderUpsert(r) + ")" }

// --- 构造函数 ---

// Excluded 引用插入候选行的列值（冲突时的新值）。
//   - PG/SQLite: EXCLUDED."col"
//   - MySQL: VALUES(`col`)
func Excluded(col string) UpsertValue { return upExcluded{col: col} }

// Column 引用当前表已有行的列值（用于累加场景，如 stocks.col）。
// table 可空（仅传 col 表示单表当前行）。
func Column(table, col string) UpsertValue { return upTableCol{table: table, col: col} }

// ColumnNamer 是列描述符的最小接口（*col.Col[T] 实现）。
// 传 Table.Proto 上的字段即可，例如 Stocks.Proto.Qty。
type ColumnNamer interface{ ColName() string }

// ColumnRef 是带表名的列描述符（*col.Col[T] 实现）。
type ColumnRef interface {
	ColName() string
	TableName() string
}

// ExcludedCol 同 Excluded，但直接传列描述符：expr.ExcludedCol(Stocks.Proto.Qty)。
func ExcludedCol(c ColumnNamer) UpsertValue { return Excluded(c.ColName()) }

// OwnCol 引用"当前行已有的列值"（累加/累减的左操作数）：
//
//	Update(Stocks, db, &s).SetExpr(Stocks.Proto.Qty, expr.Sub(expr.OwnCol(Stocks.Proto.Qty), expr.Literal(1)))
//
// 表名取自描述符元数据；在单表 UPDATE / UPSERT 里由 builder 按别名规则渲染。
func OwnCol(c ColumnRef) UpsertValue { return upTableCol{table: c.TableName(), col: c.ColName()} }

// Literal 字面量值（参数化，防 SQL 注入）。
func Literal(v any) UpsertValue { return upRaw{sql: "?", args: []any{v}} }

// RawExpr 原始 SQL 标量表达式（兜底），args 对应 SQL 中的 ? 占位符。
// 能用在任何 Scalar 能用的地方：SET 右值、SELECT 投影（col.Scalar(v).As("别名")）、聚合参数、比较的两端。
// 慎用：优先用 Excluded / OwnCol / Literal / Func / Case / Coalesce 组合。
//
// 占位符与参数个数必须一致，否则构造时 panic。字符串字面量里的 ? 不是占位符；
// 片段里写 $1 / $2 时按 PostgreSQL 的位置风格处理（同一个 $1 可以出现多次，? 不再当占位符，
// 所以 jsonb 的 ? 运算符在这种写法下是安全的）。不传 args 时片段原样输出（同样因此可以写
// jsonb 的 ? 运算符，如 RawExpr("data->>'k'")、RawPredicate("tags ? 'go'")）。
//
// 实参本身是 Scalar 时在占位符处原地渲染成 SQL（不绑定成参数），列引用照常由 fusion 渲染——
// 没有通用写法的运算只留运算符是原文，操作数仍然是类型化的：
//
//	expr.RawExpr("(? AT TIME ZONE ?)::date", expr.OwnCol(Apts.Proto.StartAt), tz)
//	  → ("apts"."start_at" AT TIME ZONE $1)::date
func RawExpr(sql string, args ...any) Scalar {
	checkPlaceholders("RawExpr", sql, args)
	return upRaw{sql: sql, args: args}
}

// Add 加法：a + b（自动加括号）。
func Add(a, b UpsertValue) UpsertValue { return upBinary{op: "+", left: a, right: b} }

// Sub 减法：a - b。
func Sub(a, b UpsertValue) UpsertValue { return upBinary{op: "-", left: a, right: b} }

// Mul 乘法：a * b。
func Mul(a, b UpsertValue) UpsertValue { return upBinary{op: "*", left: a, right: b} }

// Paren 显式括号包裹（控制组合优先级）。
func Paren(inner UpsertValue) UpsertValue { return upParen{inner: inner} }
