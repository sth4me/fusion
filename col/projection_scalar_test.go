package col

import (
	"strings"
	"testing"

	"github.com/sth4me/fusion/expr"
)

// r2sqlite 是带方言名（sqlite）的测试 renderer。
type r2sqlite struct{ r2 }

func (r2sqlite) DialectName() string { return "sqlite" }

func scalarCol[T any](colName, table string) Col[T] {
	var c Col[T]
	c.col, c.table = colName, table
	return c
}

// 标量投影：函数、条件聚合、窗口；带别名的表达式在 GROUP BY / ORDER BY（RenderClause）里按别名引用。
func TestScalarSelectItem(t *testing.T) {
	nick := scalarCol[string]("nick", "customers")
	name := scalarCol[string]("name", "customers")
	amount := scalarCol[int64]("amount", "orders")
	status := scalarCol[string]("status", "orders")
	id := scalarCol[int64]("id", "orders")

	r := &r2{}
	item := Scalar(expr.Coalesce(expr.OwnCol(nick), expr.OwnCol(name), expr.Literal(""))).As("display_name")
	if got := item.RenderSelect(r); got != "COALESCE(`customers`.`nick`, `customers`.`name`, ?) AS display_name" {
		t.Errorf("coalesce: got %q", got)
	}
	if r.n != 1 {
		t.Errorf("placeholder count got %d, want 1", r.n)
	}
	if got := item.RenderClause(&r2{}); got != "display_name" {
		t.Errorf("RenderClause should reference the alias: got %q", got)
	}
	if got := Scalar(expr.Coalesce(expr.OwnCol(nick), expr.OwnCol(name), expr.Literal(""))).RenderClause(&r2{}); got !=
		"COALESCE(`customers`.`nick`, `customers`.`name`, ?)" {
		t.Errorf("RenderClause without alias should render the expression: got %q", got)
	}
	if item.Alias() != "display_name" {
		t.Errorf("alias got %q", item.Alias())
	}

	if got := CountDistinct(status).As("kinds").RenderSelect(&r2{}); got != "COUNT(DISTINCT `orders`.`status`) AS kinds" {
		t.Errorf("CountDistinct: got %q", got)
	}
	if got := CountDistinct(status).RenderClause(&r2{}); got != "COUNT(DISTINCT `orders`.`status`)" {
		t.Errorf("CountDistinct clause: got %q", got)
	}

	// 仪表盘里的条件计数：SUM(CASE WHEN status = ? THEN 1 ELSE 0 END)
	paid := SumOf(expr.Case().When(status.Eq("paid"), expr.Literal(1)).Else(expr.Literal(0))).As("paid_amount")
	r = &r2{}
	if got := paid.RenderSelect(r); got != "SUM(CASE WHEN `orders`.`status` = ? THEN ? ELSE ? END) AS paid_amount" {
		t.Errorf("conditional sum: got %q", got)
	}
	if r.n != 3 {
		t.Errorf("placeholder count got %d, want 3", r.n)
	}
	if got := paid.Desc().RenderClause(&r2{}); got != "paid_amount DESC" {
		t.Errorf("order by aggregate expression: got %q", got)
	}

	// 窗口：表达式聚合同样可以带 OVER
	running := SumOf(expr.OwnCol(amount)).Over([]string{"`orders`.`customer_id`"}, []string{"`orders`.`id`"}).As("running_total")
	if got := running.RenderSelect(&r2{}); got != "SUM(`orders`.`amount`) OVER (PARTITION BY `orders`.`customer_id` ORDER BY `orders`.`id`) AS running_total" {
		t.Errorf("window: got %q", got)
	}

	// 按天分桶：date(? AT TIME ZONE ?) 既是投影也是 GROUP BY / ORDER BY 的键（按别名引用）
	day := Scalar(expr.Func("date", expr.RawExpr("? AT TIME ZONE ?", expr.OwnCol(id), expr.Literal("UTC")))).As("day")
	if got := day.RenderSelect(&r2{}); got != "date(`orders`.`id` AT TIME ZONE ?) AS day" {
		t.Errorf("day bucket select: got %q", got)
	}
	if got := day.RenderClause(&r2{}); got != "day" {
		t.Errorf("day bucket clause: got %q", got)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Error("Scalar(nil) should panic")
			}
		}()
		Scalar(nil)
	}()
}

func TestExpressionAggregates(t *testing.T) {
	amount := scalarCol[int64]("amount", "orders")
	for name, tc := range map[string]struct {
		item SelectItem
		fn   string
	}{
		"CountOf": {CountOf(expr.OwnCol(amount)), "COUNT"},
		"SumOf":   {SumOf(expr.OwnCol(amount)), "SUM"},
		"AvgOf":   {AvgOf(expr.OwnCol(amount)), "AVG"},
		"MinOf":   {MinOf(expr.OwnCol(amount)), "MIN"},
		"MaxOf":   {MaxOf(expr.OwnCol(amount)), "MAX"},
	} {
		if got := tc.item.RenderSelect(&r2{}); got != tc.fn+"(`orders`.`amount`)" {
			t.Errorf("%s: got %q", name, got)
		}
		// 参数位置是任意标量：COALESCE 之后再聚合，AVG 不被 NULL 拖低
		co := expr.Coalesce(expr.OwnCol(amount), expr.Literal(0))
		var item SelectItem
		switch name {
		case "CountOf":
			item = CountOf(co)
		case "SumOf":
			item = SumOf(co)
		case "AvgOf":
			item = AvgOf(co)
		case "MinOf":
			item = MinOf(co)
		default:
			item = MaxOf(co)
		}
		if got := item.RenderSelect(&r2{}); !strings.HasPrefix(got, tc.fn+"(COALESCE(`orders`.`amount`, ?))") {
			t.Errorf("%s(coalesce): got %q", name, got)
		}
	}
}

// ILike：PostgreSQL 用 ILIKE；MySQL / SQLite 的 LIKE 本身不区分大小写，直接降级成 LIKE。
func TestILikeDialect(t *testing.T) {
	name := scalarCol[string]("name", "customers")
	cases := []struct {
		r    expr.Renderer
		want string
	}{
		{&r2{}, "`customers`.`name` ILIKE ?"},
		{&r2mysql{}, "`customers`.`name` LIKE ?"},
		{&r2sqlite{}, "`customers`.`name` LIKE ?"},
	}
	for _, c := range cases {
		if got := name.ILike("%a%").Render(c.r); got != c.want {
			t.Errorf("ILike on %T: got %q, want %q", c.r, got, c.want)
		}
	}
	if got := name.NotILike("%a%").Render(&r2{}); got != "`customers`.`name` NOT ILIKE ?" {
		t.Errorf("NotILike: got %q", got)
	}
	if got := name.NotILike("%a%").Render(&r2mysql{}); got != "`customers`.`name` NOT LIKE ?" {
		t.Errorf("NotILike on mysql: got %q", got)
	}
	if got := name.NotILike("%a%").Render(&r2sqlite{}); got != "`customers`.`name` NOT LIKE ?" {
		t.Errorf("NotILike on sqlite: got %q", got)
	}
	// LIKE 不受影响
	if got := name.Like("%a%").Render(&r2{}); got != "`customers`.`name` LIKE ?" {
		t.Errorf("Like: got %q", got)
	}
}
