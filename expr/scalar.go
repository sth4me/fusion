package expr

import (
	"fmt"
	"strings"
)

// Scalar 是标量表达式：能出现在 SQL 里“值”的位置上的东西——列（OwnCol / Column）、参数（Literal）、
// EXCLUDED、算术（Add / Sub / Mul）、函数（Func / Coalesce / Cast）、CASE，以及原始 SQL 片段（RawExpr）。
//
// 它与布尔表达式 Expr 相对：Expr 用在 WHERE / HAVING / ON，Scalar 可以用在
//   - UPDATE / UPSERT 的 SET 右值（SetExpr、DoUpdateSet、OnConflictSet）
//   - SELECT 投影、GROUP BY、ORDER BY（col.Scalar(v).As("别名")）
//   - 聚合的参数（col.SumOf(v) 等），所以能写 coalesce(sum(case when …), 0)
//   - 任何比较的两端（expr.Gt(a, b) 等返回 Expr）
//
// 类型上它就是历史上叫 UpsertValue 的那个接口（最早只用在 UPSERT 的 SET 里），两个名字可以混用。
// 自定义标量实现 RenderUpsert 即可；方法名沿用旧称，含义是“渲染成 SQL 片段，参数经 Renderer 收集”。
type Scalar = UpsertValue

// =====================================================================
// 标量节点
// =====================================================================

// upFunc 是 SQL 函数调用：name(a, b, …)；distinct 时 name(DISTINCT a)。
type upFunc struct {
	name     string
	args     []Scalar
	distinct bool
}

func (f upFunc) RenderUpsert(r Renderer) string {
	// 实参全是裸参数时逐个补类型：PostgreSQL 推断不出类型，会把整个调用当成 text（见 ParamTyper）。
	typed := allBareParams(f.args)
	parts := make([]string, len(f.args))
	for i, a := range f.args {
		if typed {
			parts[i] = typedParam(a, r)
		} else {
			parts[i] = a.RenderUpsert(r)
		}
	}
	inner := strings.Join(parts, ", ")
	if f.distinct {
		inner = "DISTINCT " + inner
	}
	return f.name + "(" + inner + ")"
}

// caseWhen 是 CASE 的一个分支：搜索 CASE 里 cond 成立时取 then；简单 CASE 里 operand 等于 value 时取 then。
type caseWhen struct {
	cond  Expr   // 搜索 CASE 的条件
	value Scalar // 简单 CASE 的比较值
	then  Scalar
}

// upCase 是 CASE 表达式。operand 非空是简单 CASE（CASE x WHEN v THEN …），否则是搜索 CASE（CASE WHEN cond THEN …）。
type upCase struct {
	operand Scalar
	whens   []caseWhen
	els     Scalar // 可空：没有 ELSE 时不匹配的分支得到 NULL
}

func (c upCase) RenderUpsert(r Renderer) string {
	var b strings.Builder
	b.WriteString("CASE")
	if c.operand != nil {
		b.WriteString(" ")
		b.WriteString(c.operand.RenderUpsert(r))
	}
	// 结果分支全是裸参数时逐个补类型：否则 PostgreSQL 把整个 CASE 当成 text（见 ParamTyper）。
	results := make([]Scalar, 0, len(c.whens)+1)
	for _, w := range c.whens {
		results = append(results, w.then)
	}
	if c.els != nil {
		results = append(results, c.els)
	}
	typed := allBareParams(results)
	for _, w := range c.whens {
		b.WriteString(" WHEN ")
		if c.operand != nil {
			b.WriteString(w.value.RenderUpsert(r))
		} else {
			b.WriteString(w.cond.Render(r))
		}
		b.WriteString(" THEN ")
		if typed {
			b.WriteString(typedParam(w.then, r))
		} else {
			b.WriteString(w.then.RenderUpsert(r))
		}
	}
	if c.els != nil {
		b.WriteString(" ELSE ")
		if typed {
			b.WriteString(typedParam(c.els, r))
		} else {
			b.WriteString(c.els.RenderUpsert(r))
		}
	}
	b.WriteString(" END")
	return b.String()
}

// ParamTyper 是能按参数的 Go 值给出 SQL 类型名的渲染器（builder 的渲染器在 PostgreSQL 上实现了它）。
// PostgreSQL 推断不出“周围没有已知类型”的参数的类型，裸参数出现在函数实参或 CASE 结果的位置时，
// 整个表达式会被当成 text（SUM(CASE … THEN $1 ELSE $2 END) 报 function sum(text) does not exist）；
// expr 据此给这些参数补显式的 CAST(… AS 类型)。
type ParamTyper interface {
	// ParamTypeName 返回 v 对应的 SQL 类型名；空串表示不需要 / 给不出。
	ParamTypeName(v any) string
}

// bareParam 判断 v 是不是一个裸参数（Literal 产生的单个占位符）。
func bareParam(v Scalar) (upRaw, bool) {
	l, ok := v.(upRaw)
	if !ok || l.sql != "?" || len(l.args) != 1 {
		return upRaw{}, false
	}
	return l, true
}

// allBareParams 报告 values 是否全是不带任何类型信息的裸参数。
func allBareParams(values []Scalar) bool {
	for _, v := range values {
		if _, ok := bareParam(v); !ok {
			return false
		}
	}
	return len(values) > 0
}

// typedParam 把裸参数渲染成 CAST(占位符 AS 类型)：类型取自参数的 Go 值，由渲染器给出
// （目前只有 PostgreSQL 需要，见 ParamTyper）；给不出类型名时原样输出占位符。
func typedParam(v Scalar, r Renderer) string {
	out := v.RenderUpsert(r)
	l, ok := bareParam(v)
	if !ok {
		return out
	}
	tn, ok := r.(ParamTyper)
	if !ok {
		return out
	}
	typ := tn.ParamTypeName(l.args[0])
	if typ == "" {
		return out
	}
	return "CAST(" + out + " AS " + typ + ")"
}

// upCast 是 CAST(v AS type)。
type upCast struct {
	value Scalar
	typ   string
}

func (c upCast) RenderUpsert(r Renderer) string {
	return "CAST(" + c.value.RenderUpsert(r) + " AS " + c.typ + ")"
}

// =====================================================================
// 标量构造函数
// =====================================================================

// Func 调用 SQL 函数：Func("now") → now()，Func("date_trunc", Literal("day"), OwnCol(c)) → date_trunc($1, "c")。
// 参数按出现顺序绑定；name 只接受标识符字符（防止把 SQL 拼进函数名）。
// 带命名参数的调用（如 make_interval(mins => 5)）没有对应的通用写法，用 RawExpr。
func Func(name string, args ...Scalar) Scalar {
	if !validFuncName(name) {
		panic(fmt.Sprintf("fusion: expr.Func: %q is not a valid SQL function name (letters, digits and underscores only)", name))
	}
	return upFunc{name: name, args: args}
}

// FuncDistinct 调用带 DISTINCT 的聚合：FuncDistinct("COUNT", OwnCol(c)) → COUNT(DISTINCT "c")。
func FuncDistinct(name string, arg Scalar) Scalar {
	if !validFuncName(name) {
		panic(fmt.Sprintf("fusion: expr.FuncDistinct: %q is not a valid SQL function name (letters, digits and underscores only)", name))
	}
	return upFunc{name: name, args: []Scalar{arg}, distinct: true}
}

// Coalesce 返回参数里第一个非 NULL 的值：Coalesce(OwnCol(Nick), OwnCol(Name), Literal("")) →
// COALESCE("nick", "name", $1)。至少要有两个参数（只有一个参数的 COALESCE 没有意义）。
func Coalesce(args ...Scalar) Scalar {
	if len(args) < 2 {
		panic("fusion: expr.Coalesce: need at least two arguments (the fallback value is the point of COALESCE)")
	}
	return upFunc{name: "COALESCE", args: args}
}

// Cast 类型转换：Cast(OwnCol(c), "date") → CAST("c" AS date)。
// typ 是类型名（可带长度/精度，如 "varchar(32)"、"numeric(10,2)"、"timestamp with time zone"），
// 只接受字母、数字、空格、下划线和括号。PostgreSQL 的 :: 写法是它的简写，这里统一用标准的 CAST。
func Cast(v Scalar, typ string) Scalar {
	if !validCastType(typ) {
		panic(fmt.Sprintf("fusion: expr.Cast: %q is not a valid SQL type name", typ))
	}
	return upCast{value: v, typ: typ}
}

func validFuncName(name string) bool {
	if name == "" || len(name) > 63 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

func validCastType(typ string) bool {
	if typ == "" || len(typ) > 64 {
		return false
	}
	for i := 0; i < len(typ); i++ {
		c := typ[i]
		isLetter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit && c != ' ' && c != '_' && c != '(' && c != ')' && c != ',' {
			return false
		}
	}
	return true
}

// =====================================================================
// CASE
// =====================================================================

// CaseBuilder 是 CASE 表达式的构建器（值语义：每个方法返回新值，不会改动原值）。
//
// 搜索 CASE（条件之间任意）：
//
//	expr.Case().
//	    When(Orders.Proto.Status.Eq("paid"), expr.Literal(1)).
//	    When(Orders.Proto.Status.Eq("cancelled"), expr.Literal(2)).
//	    Else(expr.Literal(0))
//
// 简单 CASE（同一个值和多个候选比较）：
//
//	expr.CaseOf(expr.OwnCol(Orders.Proto.Status)).
//	    WhenValue(expr.Literal("paid"), expr.Literal(1)).
//	    WhenValue(expr.Literal("cancelled"), expr.Literal(2))
//
// 两种写法不能混用；一个 WHEN 都没有就结束属于写错了，End / Else 会 panic。
type CaseBuilder struct {
	operand UpsertValue
	whens   []caseWhen
}

// Case 开始一个搜索 CASE：CASE WHEN cond THEN value … END。
func Case() CaseBuilder { return CaseBuilder{} }

// CaseOf 开始一个简单 CASE：CASE operand WHEN value THEN result … END。
func CaseOf(operand Scalar) CaseBuilder { return CaseBuilder{operand: operand} }

// When 追加一个“条件成立则取 then”的分支（搜索 CASE）。
func (c CaseBuilder) When(cond Expr, then Scalar) CaseBuilder {
	if c.operand != nil {
		panic("fusion: expr.CaseOf: use WhenValue(value, then) for a simple CASE (CaseOf), not When(cond, then)")
	}
	c.whens = append(append([]caseWhen(nil), c.whens...), caseWhen{cond: cond, then: then})
	return c
}

// WhenValue 追加一个“operand 等于 value 则取 then”的分支（简单 CASE）。
func (c CaseBuilder) WhenValue(value, then Scalar) CaseBuilder {
	if c.operand == nil {
		panic("fusion: expr.Case: use When(cond, then) for a searched CASE (Case), not WhenValue(value, then)")
	}
	c.whens = append(append([]caseWhen(nil), c.whens...), caseWhen{value: value, then: then})
	return c
}

// Else 结束 CASE，指定所有分支都不匹配时的值。
func (c CaseBuilder) Else(v Scalar) Scalar {
	return upCase{operand: c.operand, whens: c.finish(), els: v}
}

// End 结束 CASE，不指定 ELSE（所有分支都不匹配时得到 NULL）。
func (c CaseBuilder) End() Scalar {
	return upCase{operand: c.operand, whens: c.finish()}
}

func (c CaseBuilder) finish() []caseWhen {
	if len(c.whens) == 0 {
		panic("fusion: expr.Case: a CASE needs at least one When/WhenValue before End/Else")
	}
	return c.whens
}

// =====================================================================
// 标量之间的比较（结果是用在 WHERE / HAVING / ON 里的布尔表达式）
// =====================================================================

// scalarCmpNode 比较两个标量：left op right。操作数里的算术自带括号，不需要依赖运算符优先级。
type scalarCmpNode struct {
	left, right Scalar
	op          string
}

func (scalarCmpNode) kind() nodeKind { return kindLeaf }

func (n scalarCmpNode) render(_ nodeKind, d Renderer) string {
	return n.left.RenderUpsert(d) + " " + n.op + " " + n.right.RenderUpsert(d)
}

// scalarNullNode 判断标量是否为 NULL。
type scalarNullNode struct {
	value  Scalar
	negate bool
}

func (scalarNullNode) kind() nodeKind { return kindLeaf }

func (n scalarNullNode) render(_ nodeKind, d Renderer) string {
	op := "IS NULL"
	if n.negate {
		op = "IS NOT NULL"
	}
	return n.value.RenderUpsert(d) + " " + op
}

func cmp(op string, a, b Scalar) Expr { return Expr{n: scalarCmpNode{left: a, op: op, right: b}} }

// Eq 标量相等：a = b。
func Eq(a, b Scalar) Expr { return cmp("=", a, b) }

// Ne 标量不等：a <> b。
func Ne(a, b Scalar) Expr { return cmp("<>", a, b) }

// Lt 标量小于：a < b。
func Lt(a, b Scalar) Expr { return cmp("<", a, b) }

// Lte 标量小于等于：a <= b。库存扣减的“发了 n 张之后不超额”就是
// Lte(Add(OwnCol(Issued), Literal(n)), OwnCol(Quota))。
func Lte(a, b Scalar) Expr { return cmp("<=", a, b) }

// Gt 标量大于：a > b。
func Gt(a, b Scalar) Expr { return cmp(">", a, b) }

// Gte 标量大于等于：a >= b。
func Gte(a, b Scalar) Expr { return cmp(">=", a, b) }

// IsNull 标量为 NULL。
func IsNull(v Scalar) Expr { return Expr{n: scalarNullNode{value: v}} }

// IsNotNull 标量不为 NULL。
func IsNotNull(v Scalar) Expr { return Expr{n: scalarNullNode{value: v, negate: true}} }

// =====================================================================
// 带参数的原始片段
// =====================================================================

// rawNode 是带参数的原始 SQL 片段，用作布尔表达式（谓词）。
type rawNode struct {
	sql  string
	args []any
}

func (rawNode) kind() nodeKind { return kindLeaf }

func (n rawNode) render(_ nodeKind, d Renderer) string {
	if len(n.args) == 0 {
		return n.sql
	}
	return RewritePlaceholders(n.sql, n.args, d)
}

// RawPredicate 是一段原始 SQL 布尔表达式（WHERE / HAVING / ON 用），? 对应 args。
// 用在表达式写不出来、又不想整条语句退回 raw SQL 的地方——表、JOIN、事务、日志仍然由 fusion 管：
//
//	fusion.From(Customers, db).Where(expr.RawPredicate(`to_char("birth_date", 'MM-DD') = ?`, "03-14"))
//
// 占位符与参数个数必须一致，否则构造时 panic。字符串字面量里的 ? 不是占位符；
// 片段里出现 $1 / $2 时按 PostgreSQL 的位置风格处理（同一个 $1 可以出现多次，? 不再当占位符）。
// 不传 args 时片段原样输出——PostgreSQL 的 jsonb 运算符（tags ? 'go'）因此可以写在这里。
//
// 实参是布尔表达式（Expr）或标量表达式（Scalar）时在占位符处原地渲染，片段里就能混入类型化的条件：
//
//	expr.RawPredicate("(? AT TIME ZONE ?)::date > ?", OwnCol(Apts.Proto.PaidAt), tz, OwnCol(Apts.Proto.StartAt))
func RawPredicate(sql string, args ...any) Expr {
	checkPlaceholders("RawPredicate", sql, args)
	return Expr{n: rawNode{sql: sql, args: args}}
}

// checkPlaceholders 核对原始片段里占位符与实参的个数，对不上就在构造时 panic——
// 等到执行时才由数据库报“占位符个数不对”，排查起来要绕一圈。
// 不带参数的片段不核对：没有实参可配，文本里的 ? 是 PostgreSQL 的 jsonb 运算符，
// 构造时不知道方言，只能原样交给数据库。
func checkPlaceholders(what, sqlStr string, args []any) {
	if len(args) == 0 {
		return
	}
	for i, a := range args {
		if e, ok := a.(Expr); ok && e.IsZero() {
			panic(fmt.Sprintf("fusion: expr.%s: argument %d is an empty expression (sql=%s)", what, i+1, sqlStr))
		}
	}
	posix, n := countPlaceholders(sqlStr)
	if posix {
		if n > len(args) {
			panic(fmt.Sprintf("fusion: expr.%s: placeholder $%d but only %d argument(s) given (sql=%s)", what, n, len(args), sqlStr))
		}
		return
	}
	if n != len(args) {
		panic(fmt.Sprintf("fusion: expr.%s: %d placeholder(s) but %d argument(s) given (sql=%s)", what, n, len(args), sqlStr))
	}
}

// countPlaceholders 统计代码部分（不含字面量、带引号的标识符、注释）的占位符：
// 返回是否为 $N 位置风格，以及 ? 的个数或 $N 的最大序号。
func countPlaceholders(sqlStr string) (posix bool, n int) {
	for i := 0; i < len(sqlStr); {
		next := skipNonCode(sqlStr, i)
		if next > i {
			i = next
			continue
		}
		c := sqlStr[i]
		if c == '?' {
			n++
			i++
			continue
		}
		if c == '$' && i+1 < len(sqlStr) && sqlStr[i+1] >= '1' && sqlStr[i+1] <= '9' {
			j := i + 1
			for j < len(sqlStr) && sqlStr[j] >= '0' && sqlStr[j] <= '9' {
				j++
			}
			k := 0
			for _, d := range sqlStr[i+1 : j] {
				k = k*10 + int(d-'0')
				if k > 1<<30 {
					k = 1 << 30
				}
			}
			if k > n {
				n = k
			}
			posix = true
			i = j
			continue
		}
		i++
	}
	return posix, n
}

// RewritePlaceholders 把一段 SQL 里的占位符重写为 r 的编号，并把对应参数经 AddParam 并入 r。
// 供 RawExpr / RawPredicate 与 CTE 体使用。
//
// 实参是 Scalar（或 RawPredicate 里的 Expr）时不绑定成查询参数，而是在占位符的位置原地渲染成 SQL
// 片段（列引用照常经过 r：别名映射、引号都由 fusion 负责）。于是没有通用写法的运算可以只把运算符
// 本身留成原文，操作数仍然是类型化的：
//
//	expr.RawExpr("(? AT TIME ZONE ?)::date", expr.OwnCol(Apts.Proto.StartAt), tz)
//	  → ("apts"."start_at" AT TIME ZONE $1)::date
//
// 两种占位符风格按 SQL 文本自动识别（跳过字符串字面量、带引号的标识符与注释）：
//   - 顺序风格（?）：每个 ? 依出现顺序消费一个实参。
//   - 位置风格（$N，PostgreSQL）：第 N 个占位符对应第 N 个实参，同一个 $1 可以出现多次。
//     按出现顺序去消费实参会把第二次出现的 $1 错配给第 2 个实参，所以这里按位置映射，
//     同一位置的多次出现共用同一个新编号。一旦识别为位置风格，文本里的 ? 不再当作占位符
//     （在 PostgreSQL 里它是 jsonb 的“键是否存在”运算符）。
func RewritePlaceholders(sqlStr string, args []any, r Renderer) string {
	var out strings.Builder
	out.Grow(len(sqlStr))
	posix, _ := countPlaceholders(sqlStr)
	seen := map[int]string{}     // 旧位置 N → 新占位符
	inlineArgs := map[int]bool{} // 旧位置 N → 实参原地渲染
	if posix {
		for k, a := range args {
			if isInline(a) {
				inlineArgs[k+1] = true
			}
		}
	}
	argIdx := 0
	i := 0
	for i < len(sqlStr) {
		// 跳过字符串字面量 / 带引号的标识符 / 注释
		if next := skipNonCode(sqlStr, i); next > i {
			out.WriteString(sqlStr[i:next])
			i = next
			continue
		}
		ch := sqlStr[i]
		if ch == '?' && !posix {
			if argIdx < len(args) {
				if isInline(args[argIdx]) {
					out.WriteString(renderInline(args[argIdx], r))
				} else {
					r.AddParam(args[argIdx])
					out.WriteString(r.NextPlaceholder())
				}
				argIdx++
			} else {
				out.WriteString(r.NextPlaceholder())
			}
			i++
			continue
		}
		if ch == '$' && i+1 < len(sqlStr) && sqlStr[i+1] >= '1' && sqlStr[i+1] <= '9' {
			j := i + 1
			for j < len(sqlStr) && sqlStr[j] >= '0' && sqlStr[j] <= '9' {
				j++
			}
			pos := 0
			for _, d := range sqlStr[i+1 : j] {
				pos = pos*10 + int(d-'0')
				if pos > 1<<30 {
					pos = 1 << 30
				}
			}
			if inlineArgs[pos] {
				out.WriteString(renderInline(args[pos-1], r))
				i = j
				continue
			}
			ph, ok := seen[pos]
			if !ok {
				if pos >= 1 && pos <= len(args) {
					r.AddParam(args[pos-1])
				}
				ph = r.NextPlaceholder()
				seen[pos] = ph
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

// isInline 报告实参是否应当原地渲染成 SQL 片段（Scalar，或 RawPredicate 里的非空 Expr），
// 而不是绑定成查询参数。只做判断、不渲染、不往 r 里收集参数。
func isInline(v any) bool {
	switch x := v.(type) {
	case Scalar:
		return x != nil
	case Expr:
		return !x.IsZero()
	}
	return false
}

// renderInline 把 isInline 为真的实参渲染成 SQL 片段（参数经 r 收集）。
// 同一个实参出现多次时每次都重新渲染，参数重复收集，语义不变。
func renderInline(v any, r Renderer) string {
	switch x := v.(type) {
	case Scalar:
		return x.RenderUpsert(r)
	case Expr:
		return x.Render(r)
	}
	return ""
}

// skipNonCode 报告从索引 i 开始是否是字符串字面量（'…'）、带引号的标识符（"…" / `…`）、
// 行注释或块注释；若是，返回该结构结束后的索引，否则返回 i。内部字符一律原样跳过。
// 方括号不算：PostgreSQL / SQLite / MySQL 里 [ 是数组下标（ARRAY[?, ?] 里的 ? 是占位符），不是标识符引号。
func skipNonCode(sqlStr string, i int) int {
	if i >= len(sqlStr) {
		return i
	}
	switch c := sqlStr[i]; c {
	case '\'', '"', '`':
		j := i + 1
		for j < len(sqlStr) {
			if sqlStr[j] == c {
				if j+1 < len(sqlStr) && sqlStr[j+1] == c { // 双写转义
					j += 2
					continue
				}
				return j + 1
			}
			j++
		}
		return j
	}
	return SkipNonCode(sqlStr, i)
}
