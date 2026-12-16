package expr

import (
	"strconv"
	"strings"
	"testing"
)

// pgR / myR 是两种占位符风格的迷你渲染器（PostgreSQL 位置参数 / MySQL 问号）。
type pgR struct {
	n    int
	args []any
}

func (r *pgR) NextPlaceholder() string { r.n++; return "$" + strconv.Itoa(r.n) }
func (r *pgR) AddParam(v any)          { r.args = append(r.args, v) }
func (r *pgR) QuoteCol(tc string) string {
	return `"` + strings.ReplaceAll(tc, ".", `"."`) + `"`
}
func (r *pgR) ExcludedRef(col string) string { return "excluded." + col }
func (r *pgR) DialectName() string           { return "postgres" }

type myR struct {
	n    int
	args []any
	name string
}

func (r *myR) NextPlaceholder() string { r.n++; return "?" }
func (r *myR) AddParam(v any)          { r.args = append(r.args, v) }
func (r *myR) QuoteCol(tc string) string {
	return "`" + strings.ReplaceAll(tc, ".", "`.`") + "`"
}
func (r *myR) ExcludedRef(col string) string { return "VALUES(`" + col + "`)" }
func (r *myR) DialectName() string           { return r.name }

// fakeCol 是实现了 ColumnRef 的列描述符桩。
type fakeCol struct{ table, name string }

func (c fakeCol) ColName() string   { return c.name }
func (c fakeCol) TableName() string { return c.table }

func scalarSQL(t *testing.T, r Renderer, v Scalar) (string, []any) {
	t.Helper()
	sql := v.RenderUpsert(r)
	switch x := r.(type) {
	case *pgR:
		return sql, x.args
	case *myR:
		return sql, x.args
	case *fakeRenderer: // 不实现 DialectNamer 的渲染器
		return sql, x.args
	}
	t.Fatalf("unknown renderer %T", r)
	return "", nil
}

func predSQL(t *testing.T, r Renderer, e Expr) (string, []any) {
	t.Helper()
	return scalarSQL(t, r, predScalar{e})
}

// predScalar 借用标量渲染路径取到谓词的 SQL（只是测试用的适配器）。
type predScalar struct{ e Expr }

func (p predScalar) RenderUpsert(r Renderer) string { return p.e.Render(r) }

func TestScalarFuncCoalesceCast(t *testing.T) {
	r := &pgR{}
	status := fakeCol{table: "orders", name: "status"}
	amount := fakeCol{table: "orders", name: "amount"}

	got, args := scalarSQL(t, r, Func("date_trunc", Literal("day"), OwnCol(status)))
	if got != `date_trunc($1, "orders"."status")` || len(args) != 1 || args[0] != "day" {
		t.Errorf("Func: got %q %v", got, args)
	}
	if got, args = scalarSQL(t, &pgR{}, Func("now")); got != "now()" || len(args) != 0 {
		t.Errorf("Func without args: got %q %v", got, args)
	}
	if got, _ = scalarSQL(t, &pgR{}, FuncDistinct("COUNT", OwnCol(status))); got != `COUNT(DISTINCT "orders"."status")` {
		t.Errorf("FuncDistinct: got %q", got)
	}
	if got, args = scalarSQL(t, &pgR{}, Coalesce(OwnCol(status), OwnCol(amount), Literal(""))); got != `COALESCE("orders"."status", "orders"."amount", $1)` ||
		len(args) != 1 || args[0] != "" {
		t.Errorf("Coalesce: got %q %v", got, args)
	}
	if got, _ = scalarSQL(t, &pgR{}, Cast(OwnCol(amount), "varchar(32)")); got != `CAST("orders"."amount" AS varchar(32))` {
		t.Errorf("Cast: got %q", got)
	}
	// 嵌套：coalesce(sum(case …), 0)
	sum := Func("SUM", Case().When(LeafParam("orders.status", "=", "paid"), Literal(1)).Else(Literal(0)))
	if got, _ = scalarSQL(t, &pgR{}, Coalesce(sum, Literal(0))); got != `COALESCE(SUM(CASE WHEN "orders"."status" = $1 THEN $2 ELSE $3 END), $4)` {
		t.Errorf("nested aggregate: got %q", got)
	}

	for name, fn := range map[string]func(){
		"func name with sql":     func() { Func("now; drop table x") },
		"func name starts digit": func() { Func("1x") },
		"func name empty":        func() { Func("") },
		"func name qualified":    func() { Func("pg_catalog.now") },
		"coalesce one arg":       func() { Coalesce(Literal(1)) },
		"cast type with quote":   func() { Cast(Literal(1), `x"; drop table x`) },
		"cast type empty":        func() { Cast(Literal(1), "") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: should panic", name)
				}
			}()
			fn()
		}()
	}
}

func TestCaseExpression(t *testing.T) {
	paid := LeafParam("orders.status", "=", "paid")
	big := LeafParam("orders.amount", ">", 100)
	status := OwnCol(fakeCol{table: "orders", name: "status"})

	got, args := scalarSQL(t, &pgR{}, Case().When(paid, Literal(1)).When(big, Literal(2)).Else(Literal(0)))
	if got != `CASE WHEN "orders"."status" = $1 THEN $2 WHEN "orders"."amount" > $3 THEN $4 ELSE $5 END` {
		t.Errorf("searched CASE: got %q", got)
	}
	if len(args) != 5 || args[0] != "paid" || args[1] != 1 || args[2] != 100 || args[3] != 2 || args[4] != 0 {
		t.Errorf("searched CASE args: %v", args)
	}
	// 没有 ELSE：不匹配时得到 NULL
	if got, _ = scalarSQL(t, &pgR{}, Case().When(paid, Literal(1)).End()); got != `CASE WHEN "orders"."status" = $1 THEN $2 END` {
		t.Errorf("CASE without ELSE: got %q", got)
	}
	// 简单 CASE
	if got, _ = scalarSQL(t, &pgR{}, CaseOf(status).WhenValue(Literal("paid"), Literal(1)).WhenValue(Literal("x"), Literal(2)).Else(Literal(0))); got !=
		`CASE "orders"."status" WHEN $1 THEN $2 WHEN $3 THEN $4 ELSE $5 END` {
		t.Errorf("simple CASE: got %q", got)
	}
	// 值语义：构建器可以复用，追加分支不影响之前的值
	base := Case().When(paid, Literal(1))
	_ = base.When(big, Literal(2)).Else(Literal(9))
	if got, _ = scalarSQL(t, &pgR{}, base.Else(Literal(0))); got != `CASE WHEN "orders"."status" = $1 THEN $2 ELSE $3 END` {
		t.Errorf("builder must not be mutated: got %q", got)
	}

	for name, fn := range map[string]func(){
		"no WHEN":                   func() { Case().Else(Literal(0)) },
		"no WHEN, End":              func() { Case().End() },
		"CaseOf without WHEN":       func() { CaseOf(status).End() },
		"searched CASE + WhenValue": func() { Case().WhenValue(Literal(1), Literal(2)).End() },
		"simple CASE + When":        func() { CaseOf(status).When(paid, Literal(2)).End() },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: should panic", name)
				}
			}()
			fn()
		}()
	}
}

func TestScalarComparison(t *testing.T) {
	issued := OwnCol(fakeCol{table: "coupon_templates", name: "issued_count"})
	quota := OwnCol(fakeCol{table: "coupon_templates", name: "total_quota"})

	// 库存扣减的条件：total_quota IS NULL OR issued_count + n <= total_quota
	cond := IsNull(quota).Or(Lte(Add(issued, Literal(2)), quota))
	got, args := predSQL(t, &pgR{}, cond)
	if got != `"coupon_templates"."total_quota" IS NULL OR ("coupon_templates"."issued_count" + $1) <= "coupon_templates"."total_quota"` {
		t.Errorf("quota condition: got %q", got)
	}
	if len(args) != 1 || args[0] != 2 {
		t.Errorf("quota condition args: %v", args)
	}

	for op, fn := range map[string]func(Scalar, Scalar) Expr{
		"=": Eq, "<>": Ne, "<": Lt, "<=": Lte, ">": Gt, ">=": Gte,
	} {
		if got, _ = predSQL(t, &pgR{}, fn(issued, quota)); got != `"coupon_templates"."issued_count" `+op+` "coupon_templates"."total_quota"` {
			t.Errorf("%s: got %q", op, got)
		}
	}
	if got, _ = predSQL(t, &pgR{}, IsNotNull(quota)); got != `"coupon_templates"."total_quota" IS NOT NULL` {
		t.Errorf("IsNotNull: got %q", got)
	}
	// 与列比较、AND / NOT 组合：标量比较是叶节点，不额外加括号；NOT 统一负责括号
	mixed := Eq(issued, Literal(5)).And(Eq(quota, issued).Not()).And(Gt(Func("abs", issued), Literal(1)))
	if got, _ = predSQL(t, &pgR{}, mixed); got != `"coupon_templates"."issued_count" = $1 AND NOT "coupon_templates"."total_quota" = "coupon_templates"."issued_count" AND abs("coupon_templates"."issued_count") > $2` {
		t.Errorf("mixed: got %q", got)
	}
	// 两端都是原始片段 / 函数：按门店时区切天后比较
	dayA := RawExpr(`(a.start_at AT TIME ZONE $1)::date`, "Europe/London")
	dayB := RawExpr(`(a.paid_at AT TIME ZONE $1)::date`, "Europe/London")
	if got, args = predSQL(t, &pgR{}, Gt(dayA, dayB)); got != `(a.start_at AT TIME ZONE $1)::date > (a.paid_at AT TIME ZONE $2)::date` ||
		len(args) != 2 {
		t.Errorf("raw scalars compared: got %q %v", got, args)
	}
}

func TestRawExprPlaceholders(t *testing.T) {
	cases := []struct {
		name  string
		sql   string
		args  []any
		want  string
		wArgs []any
	}{
		{"question marks", "a + ? - ?", []any{1, 2}, "a + $1 - $2", []any{1, 2}},
		{"no args left alone", "now()", nil, "now()", nil},
		{"jsonb operator without args", "data ? 'x'", nil, "data ? 'x'", nil},
		{"? inside string literal", "'a?b' || ?", []any{"x"}, "'a?b' || $1", []any{"x"}},
		{"? inside quoted identifier", `"a?b" = ?`, []any{1}, `"a?b" = $1`, []any{1}},
		{"? inside line comment", "a -- ? = ?\n = ?", []any{1}, "a -- ? = ?\n = $1", []any{1}},
		{"? inside block comment", "a /* ? */ = ?", []any{1}, "a /* ? */ = $1", []any{1}},
		{"? inside array literal", "ARRAY[?, ?]::int[]", []any{1, 2}, "ARRAY[$1, $2]::int[]", []any{1, 2}},
		{"doubled quote in literal", "'it''s ?' || ?", []any{"x"}, "'it''s ?' || $1", []any{"x"}},
		{"positional, repeated", "(a AT TIME ZONE $1) > (b AT TIME ZONE $1) AND c = $2", []any{"tz", 3}, "(a AT TIME ZONE $1) > (b AT TIME ZONE $1) AND c = $2", []any{"tz", 3}},
		{"positional, jsonb ? kept", "tags ? $1", []any{"go"}, "tags ? $1", []any{"go"}},
		{"positional, out of order", "$2 <> $1", []any{"a", "b"}, "$1 <> $2", []any{"a", "b"}},
	}
	for _, c := range cases {
		if got, args := scalarSQL(t, &pgR{}, RawExpr(c.sql, c.args...)); got != c.want || len(args) != len(c.wArgs) {
			t.Errorf("%s: got %q %v, want %q %v", c.name, got, args, c.want, c.wArgs)
		}
	}
	// MySQL 渲染器：两种写法都换成 ?
	got, args := scalarSQL(t, &myR{name: "mysql"}, RawExpr("(a AT TIME ZONE $1) > $2", "tz", 1))
	if got != "(a AT TIME ZONE ?) > ?" || len(args) != 2 || args[0] != "tz" || args[1] != 1 {
		t.Errorf("mysql placeholders (positional): got %q %v", got, args)
	}
	if got, args = scalarSQL(t, &myR{name: "mysql"}, RawExpr("(a AT TIME ZONE ?) > ?", "tz", 1)); got != "(a AT TIME ZONE ?) > ?" ||
		len(args) != 2 || args[0] != "tz" || args[1] != 1 {
		t.Errorf("mysql placeholders (sequential): got %q %v", got, args)
	}

	for name, fn := range map[string]func(){
		"too few args":       func() { RawExpr("? = ?", 1) },
		"too many args":      func() { RawExpr("?", 1, 2) },
		"positional too few": func() { RawExpr("$3", 1, 2) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: should panic", name)
				}
			}()
			fn()
		}()
	}
}

func TestRawPredicate(t *testing.T) {
	// 表达式写不出来的一小段条件：只留这一小段原文，其余仍然是类型化的
	e := RawPredicate(`to_char("c"."birth_date", 'MM-DD') = ?`, "03-14").
		And(RawPredicate(`(a.start_at AT TIME ZONE $1)::date > (a.paid_at AT TIME ZONE $1)::date`, "Europe/London")).
		And(LeafParam("a.status", "=", "paid"))
	got, args := predSQL(t, &pgR{}, e)
	if got != `to_char("c"."birth_date", 'MM-DD') = $1 AND (a.start_at AT TIME ZONE $2)::date > (a.paid_at AT TIME ZONE $2)::date AND "a"."status" = $3` {
		t.Errorf("got %q", got)
	}
	if len(args) != 3 || args[0] != "03-14" || args[1] != "Europe/London" || args[2] != "paid" {
		t.Errorf("args: %v", args)
	}
	// 无参数的片段原样输出；单独一个 RawPredicate 不是组合节点，NOT 直接加在前面
	if got, _ = predSQL(t, &pgR{}, RawPredicate("a.x IS DISTINCT FROM b.x").Not()); got != "NOT a.x IS DISTINCT FROM b.x" {
		t.Errorf("no-arg predicate under NOT: got %q", got)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("count mismatch should panic")
			}
		}()
		RawPredicate("a = ? AND b = ?", 1)
	}()
}

// ILIKE 是 PostgreSQL 的关键字；MySQL / SQLite 的 LIKE 本身不区分大小写。
func TestILikeDialectAware(t *testing.T) {
	like := LeafParam("customers.name", "ILIKE", "%a%")
	notLike := LeafParam("customers.name", "NOT ILIKE", "%a%")
	if got, _ := predSQL(t, &pgR{}, like); got != `"customers"."name" ILIKE $1` {
		t.Errorf("postgres ILIKE: got %q", got)
	}
	if got, _ := predSQL(t, &pgR{}, notLike); got != `"customers"."name" NOT ILIKE $1` {
		t.Errorf("postgres NOT ILIKE: got %q", got)
	}
	for _, name := range []string{"mysql", "sqlite"} {
		r := &myR{name: name}
		if got, _ := predSQL(t, r, like); got != "`customers`.`name` LIKE ?" {
			t.Errorf("%s ILIKE: got %q", name, got)
		}
		if got, _ := predSQL(t, r, notLike); got != "`customers`.`name` NOT LIKE ?" {
			t.Errorf("%s NOT ILIKE: got %q", name, got)
		}
	}
	// 不实现 DialectNamer 的渲染器（测试桩）保持 ILIKE
	if got, _ := predSQL(t, &fakeRenderer{}, like); !strings.HasSuffix(got, " ILIKE ?") {
		t.Errorf("unknown dialect: got %q", got)
	}
}

func TestRewritePlaceholders(t *testing.T) {
	r := &pgR{}
	got := RewritePlaceholders("SELECT ? WHERE x = $2 AND y = $2 /* ? */ -- $9\n AND z = '?'", []any{"a", "b", "unused"}, r)
	// 一旦识别为位置风格，? 不再当占位符
	if got != "SELECT ? WHERE x = $1 AND y = $1 /* ? */ -- $9\n AND z = '?'" {
		t.Errorf("positional: got %q", got)
	}
	if len(r.args) != 1 || r.args[0] != "b" {
		t.Errorf("positional args: %v", r.args)
	}
	r2 := &pgR{}
	if got = RewritePlaceholders("a = ? AND b IN (?, ?)", []any{1, 2, 3}, r2); got != "a = $1 AND b IN ($2, $3)" {
		t.Errorf("sequential: got %q", got)
	}
}

// 实参是标量表达式 / 布尔表达式时在占位符处原地渲染：没有通用写法的运算（AT TIME ZONE）只留运算符是原文，
// 列引用仍然由 fusion 渲染（别名、引号），时区这类普通值仍然绑定成参数。
func TestRawInlineExpressions(t *testing.T) {
	startAt := OwnCol(fakeCol{table: "apts", name: "start_at"})
	paidAt := OwnCol(fakeCol{table: "apts", name: "paid_at"})
	const want = `("apts"."start_at" AT TIME ZONE $1)::date`

	got, args := scalarSQL(t, &pgR{}, RawExpr("(? AT TIME ZONE ?)::date", startAt, "Europe/London"))
	if got != want || len(args) != 1 || args[0] != "Europe/London" {
		t.Errorf("sequential: got %q %v", got, args)
	}
	// $N 风格：$1 是列（原地渲染，不占编号），$2 是参数
	if got, args = scalarSQL(t, &pgR{}, RawExpr("($1 AT TIME ZONE $2)::date", startAt, "Europe/London")); got != want ||
		len(args) != 1 || args[0] != "Europe/London" {
		t.Errorf("positional: got %q %v", got, args)
	}
	// 同一个列引用出现多次；嵌套在函数 / 比较里
	day := Func("date_trunc", Literal("day"), RawExpr("? AT TIME ZONE ?", startAt, Literal("Europe/London")))
	if got, _ = scalarSQL(t, &pgR{}, Coalesce(day, RawExpr("? AT TIME ZONE ?", paidAt, Literal("UTC")))); got !=
		`COALESCE(date_trunc($1, "apts"."start_at" AT TIME ZONE $2), "apts"."paid_at" AT TIME ZONE $3)` {
		t.Errorf("nested: got %q", got)
	}
	// 谓词：布尔表达式实参同样原地渲染
	condA := LeafParam("apts.status", "=", "paid")
	condB := Eq(Func("abs", startAt), Literal(0))
	// 一个片段只能用一种占位符风格：要么全是 ?，要么全是 $N
	if got, args = predSQL(t, &pgR{}, RawPredicate("? AND (? AT TIME ZONE ?)::date > ?", condA, startAt, "UTC", paidAt)); got !=
		`"apts"."status" = $1 AND ("apts"."start_at" AT TIME ZONE $2)::date > "apts"."paid_at"` || len(args) != 2 || args[1] != "UTC" {
		t.Errorf("predicate: got %q %v", got, args)
	}
	if got, _ = predSQL(t, &pgR{}, RawPredicate("($1 OR $2) AND x = $3", condA, condB, 1)); got !=
		`("apts"."status" = $1 OR abs("apts"."start_at") = $2) AND x = $3` {
		t.Errorf("predicate (positional): got %q", got)
	}
	// 普通值不会被误当成表达式；Literal 仍然是参数
	if got, args = scalarSQL(t, &pgR{}, RawExpr("? + ?", 1, Literal(2))); got != "$1 + $2" || len(args) != 2 {
		t.Errorf("plain args: got %q %v", got, args)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Error("empty expression argument should panic")
			}
		}()
		RawPredicate("? OR ?", Expr{})
	}()
}

// typedR 是实现了 ParamTyper 的渲染器（模拟 builder 在 PostgreSQL 上的行为）。
type typedR struct{ pgR }

func (r *typedR) ParamTypeName(v any) string {
	switch v.(type) {
	case int, int32:
		return "integer"
	case int64:
		return "bigint"
	}
	return ""
}

// 函数实参 / CASE 的结果全是裸参数时，PostgreSQL 推断不出类型：逐个补 CAST(… AS 类型)；
// 周围有已知类型（列、字符串参数）或渲染器不提供类型名（MySQL / SQLite）时保持原样。
func TestTypedBareParams(t *testing.T) {
	amount := OwnCol(fakeCol{table: "orders", name: "amount"})
	paid := LeafParam("orders.status", "=", "paid")

	r := &typedR{}
	got := Case().When(paid, Literal(1)).Else(Literal(0)).RenderUpsert(r)
	if got != `CASE WHEN "orders"."status" = $1 THEN CAST($2 AS integer) ELSE CAST($3 AS integer) END` || len(r.args) != 3 {
		t.Errorf("CASE with all-param results: got %q %v", got, r.args)
	}
	// 其中一个结果是列：类型由列决定，不加 CAST
	r = &typedR{}
	if got := Case().When(paid, amount).Else(Literal(0)).RenderUpsert(r); got != `CASE WHEN "orders"."status" = $1 THEN "orders"."amount" ELSE $2 END` {
		t.Errorf("CASE with a column result: got %q", got)
	}
	r = &typedR{}
	if got := Func("SUM", Literal(1)).RenderUpsert(r); got != "SUM(CAST($1 AS integer))" {
		t.Errorf("SUM(Literal): got %q", got)
	}
	// 字符串参数推断得对，不补；嵌套在聚合里的 CASE 逐层判断
	r = &typedR{}
	if got := Func("date_trunc", Literal("day"), Literal(2)).RenderUpsert(r); got != "date_trunc($1, CAST($2 AS integer))" {
		t.Errorf("date_trunc: got %q", got)
	}
	r = &typedR{}
	if got := Func("SUM", Case().When(paid, Literal(1)).Else(Literal(0))).RenderUpsert(r); got !=
		`SUM(CASE WHEN "orders"."status" = $1 THEN CAST($2 AS integer) ELSE CAST($3 AS integer) END)` {
		t.Errorf("SUM(CASE): got %q", got)
	}
	// 实参里有列：整个调用都有类型，不补
	r = &typedR{}
	if got := Func("coalesce", amount, Literal(0)).RenderUpsert(r); got != `coalesce("orders"."amount", $1)` {
		t.Errorf("coalesce: got %q", got)
	}
	// 不实现 ParamTyper 的渲染器（MySQL / SQLite / 测试桩）：原样输出
	r2 := &pgR{}
	if got := Func("SUM", Case().When(paid, Literal(1)).Else(Literal(0))).RenderUpsert(r2); got !=
		`SUM(CASE WHEN "orders"."status" = $1 THEN $2 ELSE $3 END)` {
		t.Errorf("without ParamTyper: got %q", got)
	}
}
