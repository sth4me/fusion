package builder

import (
	"testing"
	"time"

	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/meta"
)

type sOrder struct {
	ID        col.Col[int64]
	Status    col.Col[string]
	Amount    col.Col[int64]
	Dept      col.Col[string]
	CreatedAt col.Col[time.Time]
}

func sOrderTab() *meta.Table[sOrder] { return meta.Register[sOrder]("sorders") }

// 标量投影 / HAVING 里的参数按 SQL 文本顺序编号（PostgreSQL 的 $N 必须连续）；
// CASE 的结果全是参数时 PostgreSQL 推断不出类型，逐个补 CAST；带别名的表达式在 GROUP BY / ORDER BY 里按别名引用。
func TestBuildSelectScalarParamOrder(t *testing.T) {
	Orders := sOrderTab()
	o := Orders.Proto

	day := col.Scalar(expr.Func("date", expr.RawExpr("? AT TIME ZONE ?", expr.OwnCol(o.CreatedAt), expr.Literal("UTC")))).As("day")
	paid := col.SumOf(expr.Case().
		When(o.Status.Eq("paid"), expr.Literal(1)).
		When(o.Status.Eq("refunded"), expr.Literal(-1)).
		Else(expr.Literal(0))).As("net")
	total := col.SumOf(expr.Coalesce(expr.OwnCol(o.Amount), expr.Literal(0)))

	sqlStr, args := BuildSELECT(Orders.Meta, SelectQuery{
		SelectCols: []SelectItem{day, paid, col.CountDistinct(o.Dept).As("depts")},
		Where:      o.Status.Ne("cancelled"),
		GroupBy:    []GroupItem{day},
		Having:     expr.Gt(expr.Func("SUM", expr.OwnCol(o.Amount)), expr.Literal(100)),
		Orders:     []OrderItem{day.Asc(), paid.Desc()},
		Limit:      10,
	}, dialect.PostgresDialect)

	want := `SELECT date("created_at" AT TIME ZONE $1) AS day, ` +
		`SUM(CASE WHEN "status" = $2 THEN CAST($3 AS integer) WHEN "status" = $4 THEN CAST($5 AS integer) ELSE CAST($6 AS integer) END) AS net, ` +
		`COUNT(DISTINCT "dept") AS depts ` +
		`FROM "sorders" WHERE "status" <> $7 ` +
		`GROUP BY day ` +
		`HAVING SUM("amount") > $8 ` +
		`ORDER BY day ASC, net DESC ` +
		`LIMIT $9`
	if sqlStr != want {
		t.Errorf("postgres:\n got %q\nwant %q", sqlStr, want)
	}
	wantArgs := []any{"UTC", "paid", 1, "refunded", -1, 0, "cancelled", 100, 10}
	if len(args) != len(wantArgs) {
		t.Fatalf("args = %v", args)
	}
	for i := range wantArgs {
		if args[i] != wantArgs[i] {
			t.Errorf("args[%d] = %v, want %v", i, args[i], wantArgs[i])
		}
	}
	_ = total // 同一个聚合值可以既用在 HAVING 又用在投影里
}

// MySQL：同一份查询换成问号占位符；驱动会带上参数类型，不需要 CAST。
func TestBuildSelectScalarMySQL(t *testing.T) {
	Orders := sOrderTab()
	o := Orders.Proto
	day := col.Scalar(expr.Func("DATE", expr.OwnCol(o.CreatedAt))).As("day")
	revenue := col.SumOf(expr.Coalesce(expr.OwnCol(o.Amount), expr.Literal(0))).As("revenue")

	sqlStr, args := BuildSELECT(Orders.Meta, SelectQuery{
		SelectCols: []SelectItem{day, revenue, col.CountDistinct(o.Dept).As("depts")},
		Where:      o.Dept.ILike("%a%"),
		GroupBy:    []GroupItem{day},
		Having:     expr.Lte(expr.Func("SUM", expr.OwnCol(o.Amount)), expr.Literal(500)),
		Orders:     []OrderItem{revenue.Desc()},
		Limit:      5,
	}, dialect.MySQLDialect)

	want := "SELECT DATE(`created_at`) AS day, SUM(COALESCE(`amount`, ?)) AS revenue, COUNT(DISTINCT `dept`) AS depts " +
		"FROM `sorders` WHERE `dept` LIKE ? GROUP BY day HAVING SUM(`amount`) <= ? " +
		"ORDER BY revenue DESC LIMIT ?"
	if sqlStr != want {
		t.Errorf("\n got %q\nwant %q", sqlStr, want)
	}
	if len(args) != 4 || args[0] != 0 || args[1] != "%a%" || args[2] != 500 || args[3] != 5 {
		t.Errorf("args = %v", args)
	}
}

// 没起别名的表达式在 GROUP BY / ORDER BY 里照旧渲染表达式本身。
func TestBuildSelectExpressionWithoutAlias(t *testing.T) {
	Orders := sOrderTab()
	o := Orders.Proto
	day := col.Scalar(expr.Func("date", expr.OwnCol(o.CreatedAt)))
	sqlStr, _ := BuildSELECT(Orders.Meta, SelectQuery{
		SelectCols: []SelectItem{day, col.SumOf(expr.OwnCol(o.Amount)).As("rev")},
		GroupBy:    []GroupItem{day},
		Orders:     []OrderItem{day.Asc()},
	}, dialect.PostgresDialect)
	want := `SELECT date("created_at"), SUM("amount") AS rev FROM "sorders" GROUP BY date("created_at") ORDER BY date("created_at") ASC`
	if sqlStr != want {
		t.Errorf("\n got %q\nwant %q", sqlStr, want)
	}
}

// 标量比较、RawPredicate、IS NULL 组合进 WHERE / JOIN ON。
func TestBuildSelectScalarPredicates(t *testing.T) {
	Orders := sOrderTab()
	o := Orders.Proto
	where := expr.IsNull(expr.Func("max", expr.OwnCol(o.Amount))).
		Or(expr.Lte(expr.Add(expr.OwnCol(o.Amount), expr.Literal(10)), expr.OwnCol(o.Amount))).
		And(expr.RawPredicate("to_char(\"created_at\", 'MM-DD') = ?", "03-14"))
	sqlStr, args := BuildSELECT(Orders.Meta, SelectQuery{Where: where}, dialect.PostgresDialect)
	want := `SELECT "id", "status", "amount", "dept", "created_at" FROM "sorders" ` +
		`WHERE (max("amount") IS NULL OR ("amount" + $1) <= "amount") AND to_char("created_at", 'MM-DD') = $2`
	if sqlStr != want {
		t.Errorf("\n got %q\nwant %q", sqlStr, want)
	}
	if len(args) != 2 || args[0] != 10 || args[1] != "03-14" {
		t.Errorf("args = %v", args)
	}
}

// UPDATE / DELETE 的 RETURNING：支持 的方言渲染，MySQL 省略。
func TestBuildUpdateDeleteReturning(t *testing.T) {
	Users := jUserTab()
	u := Users.Proto

	for _, tc := range []struct {
		name string
		d    dialect.Dialect
		want string
	}{
		{"postgres", dialect.PostgresDialect, `UPDATE "jusers" SET "name" = $1, "dept_id" = ("dept_id" + $2) WHERE "id" = $3 RETURNING "id", "dept_id"`},
		{"sqlite", dialect.SQLiteDialect, `UPDATE "jusers" SET "name" = ?, "dept_id" = ("dept_id" + ?) WHERE "id" = ? RETURNING "id", "dept_id"`},
		{"mysql", dialect.MySQLDialect, "UPDATE `jusers` SET `name` = ?, `dept_id` = (`dept_id` + ?) WHERE `id` = ?"},
	} {
		sqlStr, args := BuildUPDATE(Users.Meta, UpdateQuery{
			SetCols:       []string{"name"},
			SetExprs:      []UpsertSet{{Col: "dept_id", Value: expr.Add(expr.OwnCol(u.DeptID), expr.Literal(1))}},
			Where:         u.ID.Eq(7),
			ReturningCols: []string{"id", "dept_id"},
		}, []any{"bob"}, tc.d)
		if sqlStr != tc.want {
			t.Errorf("%s UPDATE:\n got %q\nwant %q", tc.name, sqlStr, tc.want)
		}
		if len(args) != 3 || args[0] != "bob" || args[1] != 1 || args[2] != int64(7) {
			t.Errorf("%s UPDATE args = %v", tc.name, args)
		}
	}

	for _, tc := range []struct {
		name string
		d    dialect.Dialect
		want string
	}{
		{"postgres", dialect.PostgresDialect, `DELETE FROM "jusers" WHERE "dept_id" = $1 RETURNING "id", "name"`},
		{"sqlite", dialect.SQLiteDialect, `DELETE FROM "jusers" WHERE "dept_id" = ? RETURNING "id", "name"`},
		{"mysql", dialect.MySQLDialect, "DELETE FROM `jusers` WHERE `dept_id` = ?"},
	} {
		sqlStr, args := BuildDELETE(Users.Meta, DeleteQuery{
			Where:         u.DeptID.Eq(3),
			ReturningCols: []string{"id", "name"},
		}, tc.d)
		if sqlStr != tc.want {
			t.Errorf("%s DELETE:\n got %q\nwant %q", tc.name, sqlStr, tc.want)
		}
		if len(args) != 1 || args[0] != int64(3) {
			t.Errorf("%s DELETE args = %v", tc.name, args)
		}
	}
}

// 没有 RETURNING 列时不多出子句（ExecRows 路径）。
func TestBuildUpdateDeleteNoReturning(t *testing.T) {
	Users := jUserTab()
	if sqlStr, _ := BuildUPDATE(Users.Meta, UpdateQuery{SetCols: []string{"name"}, Where: expr.LeafParam("id", "=", 1)}, []any{"x"}, dialect.PostgresDialect); sqlStr !=
		`UPDATE "jusers" SET "name" = $1 WHERE "id" = $2` {
		t.Errorf("UPDATE: %q", sqlStr)
	}
	if sqlStr, _ := BuildDELETE(Users.Meta, DeleteQuery{Where: expr.LeafParam("id", "=", 1)}, dialect.PostgresDialect); sqlStr !=
		`DELETE FROM "jusers" WHERE "id" = $1` {
		t.Errorf("DELETE: %q", sqlStr)
	}
}

// 锁子句原样放在 LIMIT 之后。
func TestBuildSelectSkipLocked(t *testing.T) {
	Users := jUserTab()
	sqlStr, args := BuildSELECT(Users.Meta, SelectQuery{
		Where:      Users.Proto.DeptID.Eq(1),
		Limit:      1,
		LockClause: "FOR UPDATE SKIP LOCKED",
	}, dialect.PostgresDialect)
	want := `SELECT "id", "name", "dept_id" FROM "jusers" WHERE "dept_id" = $1 LIMIT $2 FOR UPDATE SKIP LOCKED`
	if sqlStr != want || len(args) != 2 {
		t.Errorf("got %q %v", sqlStr, args)
	}
}
