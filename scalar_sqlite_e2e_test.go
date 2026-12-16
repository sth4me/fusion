package fusion_test

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sth4me/fusion"
	"github.com/sth4me/fusion/builder"
	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/meta"
)

// 本文件是标量表达式 / RETURNING / SKIP LOCKED 的端到端回归（SQLite 实库执行）。
// 每个用例对应一类以前只能写 raw SQL 的语句：仪表盘条件聚合、按天分桶、JOIN 导出、
// CASE 条件赋值、带条件的原子扣减、UPDATE / DELETE … RETURNING。
// 方言相关的差异（时区分桶、SKIP LOCKED、MySQL 的回读与拒绝路径）见 realdb_regression_test.go。

type sxCustomer struct {
	ID        col.Col[int64]
	Nick      col.Col[*string]
	Name      col.Col[string]
	BirthDate col.Col[string] // 'YYYY-MM-DD'
	Deleted   col.SoftDelete
}

type sxOrder struct {
	ID         col.Col[int64]
	CustomerID col.Col[int64]
	Shop       col.Col[string]
	Status     col.Col[string]
	Amount     col.Col[int] // 分
	CreatedAt  col.Col[time.Time]
	PaidAt     col.Col[*time.Time]
}

type sxJob struct {
	ID      col.Col[int64]
	OwnerID col.Col[*int64] // NULL = 未认领
	Status  col.Col[string]
}

type sxCouponTemplate struct {
	ID          col.Col[int64]
	Code        col.Col[string]
	IssuedCount col.Col[int]
	TotalQuota  col.Col[*int] // NULL = 不限量
}

type sxAccount struct {
	ID      col.Col[int64]
	Balance col.Col[int]
}

type sxWorker struct {
	ID        col.Col[int64]
	Name      col.Col[string]
	FailCount col.Col[int]
	Status    col.Col[string]
	LastError col.Col[string]
}

var (
	sxOnce      sync.Once
	sxCustomerT *meta.Table[sxCustomer]
	sxOrderT    *meta.Table[sxOrder]
	sxJobT      *meta.Table[sxJob]
	sxCouponT   *meta.Table[sxCouponTemplate]
	sxAccountT  *meta.Table[sxAccount]
	sxWorkerT   *meta.Table[sxWorker]
)

// sxOpen 建一个临时文件库，建表并注册模型；数据由各用例自己准备。
func sxOpen(t *testing.T) fusion.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "sx.db") + "?_pragma=busy_timeout(5000)"
	raw, h, err := fusion.Open("sqlite", dsn, dialect.SQLiteDialect)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	raw.SetMaxOpenConns(8)
	for _, ddl := range []string{
		`CREATE TABLE sx_customers (id INTEGER PRIMARY KEY, nick TEXT, name TEXT NOT NULL, birth_date TEXT NOT NULL DEFAULT '2000-01-01', deleted_at TIMESTAMP)`,
		`CREATE TABLE sx_orders (id INTEGER PRIMARY KEY, customer_id INTEGER NOT NULL, shop TEXT NOT NULL, status TEXT NOT NULL, amount INTEGER NOT NULL, created_at TIMESTAMP NOT NULL, paid_at TIMESTAMP)`,
		`CREATE TABLE sx_jobs (id INTEGER PRIMARY KEY, owner_id INTEGER, status TEXT NOT NULL DEFAULT 'pending')`,
		`CREATE TABLE sx_coupon_templates (id INTEGER PRIMARY KEY, code TEXT NOT NULL UNIQUE, issued_count INTEGER NOT NULL DEFAULT 0, total_quota INTEGER)`,
		`CREATE TABLE sx_accounts (id INTEGER PRIMARY KEY, balance INTEGER NOT NULL)`,
		`CREATE TABLE sx_workers (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, fail_count INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'pending', last_error TEXT)`,
	} {
		if _, err := raw.Exec(ddl); err != nil {
			t.Fatalf("ddl: %v", err)
		}
	}
	sxOnce.Do(func() {
		sxCustomerT = fusion.Register[sxCustomer]("sx_customers")
		sxOrderT = fusion.Register[sxOrder]("sx_orders")
		sxJobT = fusion.Register[sxJob]("sx_jobs")
		sxCouponT = fusion.Register[sxCouponTemplate]("sx_coupon_templates")
		sxAccountT = fusion.Register[sxAccount]("sx_accounts")
		sxWorkerT = fusion.Register[sxWorker]("sx_workers")
	})
	return h
}

func sxExec(t *testing.T, h fusion.DB, stmt string) {
	t.Helper()
	if _, err := h.ExecContext(context.Background(), stmt); err != nil {
		t.Fatalf("exec %q: %v", stmt, err)
	}
}

func sxTime(s string) time.Time {
	v, err := time.Parse(time.DateTime, s)
	if err != nil {
		panic(err)
	}
	return v
}

func sxTimep(v time.Time) *time.Time { return &v }

func sxStrp(s string) *string { return &s }

func sxIntp(n int) *int { return &n }

// sxSeedOrders 写入固定订单（时间列经驱动写入，保证 RETURNING / 投影回读时格式一致）：
//
//	id customer shop   status     amount created      paid
//	1  1        east   paid       1000   03-01 10:00  03-02 08:00（次日才付）
//	2  1        east   paid       2500   03-01 12:00  03-01 12:05
//	3  2        east   refunded    300   03-02 09:00  03-02 09:10
//	4  3        east   pending     700   03-03 09:00  NULL
//	5  4        west   paid        900   03-02 10:00  03-02 10:00
//	6  2        west   cancelled   100   03-03 11:00  NULL
//	7  1        north  pending     500   03-04 09:00  NULL
func sxSeedOrders(t *testing.T, h fusion.DB) {
	t.Helper()
	ctx := context.Background()
	rows := []struct {
		id, cust int
		shop     string
		status   string
		amount   int
		created  string
		paid     *time.Time
	}{
		{1, 1, "east", "paid", 1000, "2026-03-01 10:00:00", sxTimep(sxTime("2026-03-02 08:00:00"))},
		{2, 1, "east", "paid", 2500, "2026-03-01 12:00:00", sxTimep(sxTime("2026-03-01 12:05:00"))},
		{3, 2, "east", "refunded", 300, "2026-03-02 09:00:00", sxTimep(sxTime("2026-03-02 09:10:00"))},
		{4, 3, "east", "pending", 700, "2026-03-03 09:00:00", nil},
		{5, 4, "west", "paid", 900, "2026-03-02 10:00:00", sxTimep(sxTime("2026-03-02 10:00:00"))},
		{6, 2, "west", "cancelled", 100, "2026-03-03 11:00:00", nil},
		{7, 1, "north", "pending", 500, "2026-03-04 09:00:00", nil},
	}
	for _, r := range rows {
		o := &sxOrder{}
		o.ID.Set(int64(r.id))
		o.CustomerID.Set(int64(r.cust))
		o.Shop.Set(r.shop)
		o.Status.Set(r.status)
		o.Amount.Set(r.amount)
		o.CreatedAt.Set(sxTime(r.created))
		if r.paid != nil {
			o.PaidAt.Set(r.paid)
		}
		if err := fusion.Insert(sxOrderT, h, o).Exec(ctx); err != nil {
			t.Fatalf("seed order %d: %v", r.id, err)
		}
	}
}

func sxSeedCustomers(t *testing.T, h fusion.DB) {
	t.Helper()
	sxExec(t, h, `INSERT INTO sx_customers (id, nick, name, birth_date) VALUES
		(1, NULL, 'Alice', '1990-03-14'), (2, 'Bobby', 'Bob', '1992-07-01'), (3, NULL, 'Carol', '1995-03-14'),
		(4, NULL, 'Dave', '1993-11-20'), (5, NULL, 'ALICE', '2000-01-01'), (6, NULL, 'Eve', '1999-12-31')`)
	sxExec(t, h, `INSERT INTO sx_customers (id, nick, name, birth_date, deleted_at) VALUES (9, NULL, 'Zoe', '1991-01-01', '2026-01-01 00:00:00')`)
}

// 仪表盘：按门店条件聚合（以前只能 SELECT shop, SUM(CASE WHEN …) … 写 raw SQL）。
func TestSX_DashboardConditionalAggregation(t *testing.T) {
	h := sxOpen(t)
	sxSeedOrders(t, h)
	o := sxOrderT.Proto
	ctx := context.Background()

	type shopStats struct {
		Shop       string `db:"shop"`
		OrderCount int64  `db:"order_count"`
		PaidAmount int64  `db:"paid_amount"`
		RefundCnt  int64  `db:"refund_cnt"`
		PendingCnt int64  `db:"pending_cnt"`
		Buyers     int64  `db:"buyers"`
		MaxAmount  int64  `db:"max_amount"`
	}
	shop := o.Shop.As("shop")
	paidAmount := fusion.SumOf(expr.Case().When(o.Status.Eq("paid"), expr.OwnCol(o.Amount)).Else(expr.Literal(0))).As("paid_amount")
	var rows []shopStats
	err := fusion.From(sxOrderT, h).
		Select(shop,
			fusion.Count[sxOrder]().As("order_count"),
			paidAmount,
			fusion.SumOf(expr.Case().When(o.Status.Eq("refunded"), expr.Literal(1)).Else(expr.Literal(0))).As("refund_cnt"),
			fusion.SumOf(expr.Case().When(o.Status.Eq("pending"), expr.Literal(1)).Else(expr.Literal(0))).As("pending_cnt"),
			fusion.CountDistinct(o.CustomerID).As("buyers"),
			fusion.MaxOf(expr.Coalesce(expr.OwnCol(o.Amount), expr.Literal(0))).As("max_amount"),
		).
		GroupBy(shop).
		OrderBy(paidAmount.Desc(), shop.Asc()).
		AllInto(ctx, &rows)
	if err != nil {
		t.Fatalf("AllInto: %v", err)
	}
	want := []shopStats{
		{"east", 4, 3500, 1, 1, 3, 2500},
		{"west", 2, 900, 0, 0, 2, 900},
		{"north", 1, 0, 0, 1, 1, 500},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v", rows)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, rows[i], want[i])
		}
	}

	// HAVING 里比较聚合值：只留实收超过 1000 的门店
	var busy []shopStats
	err = fusion.From(sxOrderT, h).
		Select(shop, fusion.Count[sxOrder]().As("order_count")).
		GroupBy(shop).
		Having(expr.Gt(expr.Func("SUM", expr.Case().When(o.Status.Eq("paid"), expr.OwnCol(o.Amount)).Else(expr.Literal(0))), expr.Literal(1000))).
		AllInto(ctx, &busy)
	if err != nil {
		t.Fatalf("AllInto (having): %v", err)
	}
	if len(busy) != 1 || busy[0].Shop != "east" || busy[0].OrderCount != 4 {
		t.Errorf("having = %+v, want only east", busy)
	}

	// 窗口：门店内的累计实收
	type runningRow struct {
		ID      int64  `db:"id"`
		Shop    string `db:"shop"`
		Running int64  `db:"running"`
	}
	running := fusion.SumOf(expr.Case().When(o.Status.Eq("paid"), expr.OwnCol(o.Amount)).Else(expr.Literal(0))).
		Over([]string{"shop"}, []string{"id"}).As("running")
	var rr []runningRow
	err = fusion.From(sxOrderT, h).Select(o.ID.As("id"), o.Shop.As("shop"), running).
		Where(o.Shop.Eq("east")).OrderBy(o.ID.Asc()).AllInto(ctx, &rr)
	if err != nil {
		t.Fatalf("AllInto (window): %v", err)
	}
	if len(rr) != 4 || rr[0].Running != 1000 || rr[1].Running != 3500 || rr[2].Running != 3500 || rr[3].Running != 3500 {
		t.Errorf("window = %+v", rr)
	}
}

// 按天分桶 + 表达式之间的比较 + RawPredicate：日期函数、同一天/次日比较不再需要整条 raw SQL。
// （modernc 驱动把时间存成 "2006-01-02 15:04:05.999 -0700 MST" 这样的文本，SQLite 的 date() 认不出来，
// 所以这里取前 10 个字符当“天”；PostgreSQL 上按门店时区分桶的写法见 realdb 回归。）
func TestSX_DayBucketAndScalarCompare(t *testing.T) {
	h := sxOpen(t)
	sxSeedOrders(t, h)
	o := sxOrderT.Proto
	ctx := context.Background()

	type dayRow struct {
		Day string `db:"day"`
		Rev int64  `db:"rev"`
	}
	day := fusion.Scalar(expr.Func("substr", expr.OwnCol(o.CreatedAt), expr.Literal(1), expr.Literal(10))).As("day")
	rev := fusion.SumOf(expr.Coalesce(expr.OwnCol(o.Amount), expr.Literal(0))).As("rev")
	var byDay []dayRow
	err := fusion.From(sxOrderT, h).Select(day, rev).
		Where(o.Status.Ne("cancelled")).
		GroupBy(day).
		OrderBy(day.Asc()).
		AllInto(ctx, &byDay)
	if err != nil {
		t.Fatalf("AllInto: %v", err)
	}
	// 03-01: 1000 + 2500；03-02: 300 + 900；03-03: 700（cancelled 100 被排除）；03-04: 500
	want := []dayRow{{"2026-03-01", 3500}, {"2026-03-02", 1200}, {"2026-03-03", 700}, {"2026-03-04", 500}}
	if len(byDay) != len(want) {
		t.Fatalf("byDay = %+v", byDay)
	}
	for i := range want {
		if byDay[i] != want[i] {
			t.Errorf("byDay[%d] = %+v, want %+v", i, byDay[i], want[i])
		}
	}

	// 两个标量比较：已支付但支付时间为空（数据质量问题）→ 0 行；已支付且支付时间非空 → 3 行
	bad, err := fusion.From(sxOrderT, h).
		Where(o.Status.Eq("paid").And(expr.IsNull(expr.OwnCol(o.PaidAt)))).Count(ctx)
	if err != nil || bad != 0 {
		t.Errorf("paid without paid_at: n=%d err=%v", bad, err)
	}
	good, err := fusion.From(sxOrderT, h).
		Where(o.Status.Eq("paid").And(expr.IsNotNull(expr.OwnCol(o.PaidAt)))).Count(ctx)
	if err != nil || good != 3 {
		t.Errorf("paid with paid_at: n=%d err=%v", good, err)
	}

	// 算术写在 WHERE 里：amount * 2 >= 2000
	big, err := fusion.From(sxOrderT, h).Where(expr.Gte(expr.Mul(expr.OwnCol(o.Amount), expr.Literal(2)), expr.Literal(2000))).
		OrderBy(o.ID.Asc()).All(ctx)
	if err != nil || len(big) != 2 || big[0].ID.Get() != 1 || big[1].ID.Get() != 2 {
		t.Errorf("amount*2 >= 2000: rows=%v err=%v", sxIDs(big), err)
	}

	// RawPredicate：只留这一小段原文，列引用仍然类型化（经 OwnCol 渲染）
	// 创建当天没付、之后才付的订单：创建日 < 支付日
	later, err := fusion.From(sxOrderT, h).
		Where(o.Status.Eq("paid")).
		Where(expr.RawPredicate("substr(?, 1, 10) < substr(?, 1, 10)", expr.OwnCol(o.CreatedAt), expr.OwnCol(o.PaidAt))).
		All(ctx)
	if err != nil || len(later) != 1 || later[0].ID.Get() != 1 {
		t.Errorf("paid on a later day: rows=%v err=%v", sxIDs(later), err)
	}
}

func sxIDs(rows []sxOrder) []int64 {
	out := make([]int64, len(rows))
	for i, r := range rows {
		out[i] = r.ID.Get()
	}
	return out
}

// JOIN 导出：COALESCE / 简单 CASE / CAST 作为投影，按别名进视图结构体；显式起别名时列引用照样对得上。
func TestSX_JoinExportWithScalarProjection(t *testing.T) {
	h := sxOpen(t)
	sxSeedOrders(t, h)
	sxSeedCustomers(t, h)
	o, c := sxOrderT.Proto, sxCustomerT.Proto
	ctx := context.Background()

	type exportRow struct {
		ID       int64  `db:"id"`
		Shop     string `db:"shop"`
		Status   string `db:"status"`
		Customer string `db:"customer"`
		Kind     string `db:"kind"`
		Amount   int64  `db:"amount"`
	}
	items := []builder.SelectItem{
		o.ID.As("id"),
		o.Shop.As("shop"),
		o.Status.As("status"),
		fusion.Scalar(expr.Coalesce(expr.OwnCol(c.Nick), expr.OwnCol(c.Name), expr.Literal(""))).As("customer"),
		fusion.Scalar(expr.CaseOf(expr.OwnCol(o.Status)).
			WhenValue(expr.Literal("paid"), expr.Literal("done")).
			WhenValue(expr.Literal("pending"), expr.Literal("waiting")).
			Else(expr.Literal("other"))).As("kind"),
		fusion.Scalar(expr.Cast(expr.OwnCol(o.Amount), "integer")).As("amount"),
	}
	want := []exportRow{
		{1, "east", "paid", "Alice", "done", 1000},
		{2, "east", "paid", "Alice", "done", 2500},
		{3, "east", "refunded", "Bobby", "other", 300},
		{4, "east", "pending", "Carol", "waiting", 700},
	}

	// 没起别名：列引用用表名限定（FROM "sx_orders" LEFT JOIN "sx_customers" …）
	var got []exportRow
	err := fusion.From(sxOrderT, h).Join(fusion.LeftJoin, sxCustomerT, "", o.CustomerID.EqCol(c.ID)).
		Select(items...).Where(o.Shop.Eq("east")).OrderBy(o.ID.Asc()).AllInto(ctx, &got)
	if err != nil {
		t.Fatalf("AllInto: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// 显式别名：同一个表达式值在另一种别名映射下渲染（"c"."nick"）
	var aliased []exportRow
	err = fusion.From(sxOrderT, h).As("o").Join(fusion.LeftJoin, sxCustomerT, "c", o.CustomerID.EqCol(c.ID)).
		Select(items...).Where(o.Shop.Eq("east")).OrderBy(o.ID.Asc()).AllInto(ctx, &aliased)
	if err != nil {
		t.Fatalf("AllInto (alias): %v", err)
	}
	for i := range want {
		if aliased[i] != want[i] {
			t.Errorf("aliased row %d = %+v, want %+v", i, aliased[i], want[i])
		}
	}

	// 连接条件里也能放标量比较：下过单的客户里昵称与门店同名的那位（构造一条数据验证）
	sxExec(t, h, `UPDATE sx_customers SET nick = 'west' WHERE id = 4`)
	var same []sxOrder
	err = fusion.From(sxOrderT, h).Join(fusion.InnerJoin, sxCustomerT, "",
		o.CustomerID.EqCol(c.ID).And(expr.Eq(expr.OwnCol(c.Nick), expr.OwnCol(o.Shop)))).
		Select(items[0], items[3]).AllInto(ctx, &same)
	if err != nil || len(same) != 1 || same[0].ID.Get() != 5 {
		t.Errorf("join on scalar comparison: %+v err=%v", same, err)
	}
}

// MarkPaid：CASE 条件赋值 + COALESCE 保护已有值，ReturnAll 一条语句把更新后的整行拿回来。
func TestSX_UpdateCaseAssignReturnAll(t *testing.T) {
	h := sxOpen(t)
	sxSeedOrders(t, h)
	o := sxOrderT.Proto
	ctx := context.Background()
	now := sxTime("2026-03-05 09:00:00")
	sxExec(t, h, `UPDATE sx_orders SET status = 'confirmed', paid_at = NULL WHERE id IN (1, 2)`)
	if err := fusion.Update(sxOrderT, h, &sxOrder{}).Where(o.ID.Eq(2)).
		SetExpr(o.PaidAt, expr.Literal(sxTime("2026-03-01 00:00:00"))).Exec(ctx); err != nil {
		t.Fatalf("seed paid_at: %v", err)
	}

	// SET status = CASE WHEN status = ? THEN ? ELSE status END, paid_at = COALESCE(paid_at, ?) WHERE id = ?
	paid := &sxOrder{}
	err := fusion.Update(sxOrderT, h, paid).Where(o.ID.Eq(1)).
		SetExpr(o.Status, expr.Case().When(o.Status.Eq("confirmed"), expr.Literal("paid")).Else(expr.OwnCol(o.Status))).
		SetExpr(o.PaidAt, expr.Coalesce(expr.OwnCol(o.PaidAt), expr.Literal(now))).
		ReturnAll().ExpectAffected(1).Exec(ctx)
	if err != nil {
		t.Fatalf("mark paid: %v", err)
	}
	if paid.Status.Get() != "paid" || paid.PaidAt.Get() == nil || !paid.PaidAt.Get().Equal(now) || paid.ID.Get() != 1 || paid.Shop.Get() != "east" {
		t.Errorf("row after update = status %q paid_at %v id %v shop %q", paid.Status.Get(), paid.PaidAt.Get(), paid.ID.Get(), paid.Shop.Get())
	}
	// 回填只写值，不改 set 标志
	if paid.Status.IsSet() || paid.ID.IsSet() {
		t.Error("ReturnAll must not mark fields as set")
	}

	// 已经有支付时间的行：COALESCE 保留原值
	kept := &sxOrder{}
	err = fusion.Update(sxOrderT, h, kept).Where(o.ID.Eq(2)).
		SetExpr(o.PaidAt, expr.Coalesce(expr.OwnCol(o.PaidAt), expr.Literal(now))).
		ReturnAll().Exec(ctx)
	if err != nil {
		t.Fatalf("keep paid_at: %v", err)
	}
	if kept.PaidAt.Get() == nil || !kept.PaidAt.Get().Equal(sxTime("2026-03-01 00:00:00")) {
		t.Errorf("paid_at must keep its value, got %v", kept.PaidAt.Get())
	}

	// 条件不成立的行：CASE 回到原值
	untouched := &sxOrder{}
	n, err := fusion.Update(sxOrderT, h, untouched).Where(o.ID.Eq(3)).
		SetExpr(o.Status, expr.Case().When(o.Status.Eq("confirmed"), expr.Literal("paid")).Else(expr.OwnCol(o.Status))).
		ReturnAll().ExecRows(ctx)
	if err != nil || n != 1 || untouched.Status.Get() != "refunded" {
		t.Errorf("unmatched CASE: n=%d status=%q err=%v", n, untouched.Status.Get(), err)
	}

	// 没匹配到行：影响 0 行、target 不被改写；ExpectAffected 把并发冲突报出来
	vanished := &sxOrder{}
	err = fusion.Update(sxOrderT, h, vanished).Where(o.ID.Eq(999)).
		SetExpr(o.Status, expr.Literal("paid")).ReturnAll().ExpectAffected(1).Exec(ctx)
	if err == nil || !strings.Contains(err.Error(), "affected 0, expected 1") || vanished.Status.IsSet() || vanished.ID.IsSet() {
		t.Errorf("missing row: err=%v id_set=%v", err, vanished.ID.IsSet())
	}
}

// 一次性认领/批量改状态：ExecReturning 返回所有被更新的行。
func TestSX_UpdateExecReturning(t *testing.T) {
	h := sxOpen(t)
	sxSeedOrders(t, h)
	o := sxOrderT.Proto
	ctx := context.Background()

	rows, err := fusion.Update(sxOrderT, h, &sxOrder{}).Where(o.Status.Eq("pending")).
		SetExpr(o.Status, expr.Literal("expired")).
		ExpectAffected(2).ExecReturning(ctx)
	if err != nil {
		t.Fatalf("ExecReturning: %v", err)
	}
	if len(rows) != 2 || rows[0].ID.Get() != 4 || rows[1].ID.Get() != 7 || rows[0].Status.Get() != "expired" {
		t.Errorf("rows = %+v", rows)
	}

	// 普通字段 + 表达式一起写：SET 子句的参数在前、表达式的参数在后
	target := &sxOrder{}
	target.Shop.Set("west-coast")
	back, err := fusion.Update(sxOrderT, h, target).Where(o.Shop.Eq("west")).
		SetExpr(o.Amount, expr.Add(expr.OwnCol(o.Amount), expr.Literal(1))).
		ExecReturning(ctx)
	if err != nil {
		t.Fatalf("ExecReturning (mixed set): %v", err)
	}
	if len(back) != 2 || back[0].Shop.Get() != "west-coast" || back[0].Amount.Get() != 901 || back[1].Amount.Get() != 101 {
		t.Errorf("back = %+v", back)
	}
}

// 库存 / 配额扣减：条件写在 WHERE 里，一条 UPDATE 完成“够才扣”，不超额时影响 0 行。
func TestSX_ReserveQuotaAtomicUpdate(t *testing.T) {
	h := sxOpen(t)
	sxSeedOrders(t, h)
	ctp := sxCouponT.Proto
	ctx := context.Background()
	sxExec(t, h, `INSERT INTO sx_coupon_templates (id, code, issued_count, total_quota) VALUES
		(1, 'tight', 8, 10), (2, 'unlimited', 5, NULL), (3, 'exact', 7, 10)`)

	reserve := func(id int64, n int) (int64, *sxCouponTemplate, error) {
		tpl := &sxCouponTemplate{}
		k, err := fusion.Update(sxCouponT, h, tpl).Where(ctp.ID.Eq(id)).
			// AND (total_quota IS NULL OR issued_count + n <= total_quota)
			Where(expr.IsNull(expr.OwnCol(ctp.TotalQuota)).
				Or(expr.Lte(expr.Add(expr.OwnCol(ctp.IssuedCount), expr.Literal(n)), expr.OwnCol(ctp.TotalQuota)))).
			SetExpr(ctp.IssuedCount, expr.Add(expr.OwnCol(ctp.IssuedCount), expr.Literal(n))).
			ReturnAll().ExecRows(ctx)
		return k, tpl, err
	}

	n, tpl, err := reserve(1, 3) // 8 + 3 > 10
	if err != nil || n != 0 || tpl.IssuedCount.IsSet() {
		t.Errorf("over quota: n=%d err=%v", n, err)
	}
	n, tpl, err = reserve(2, 3) // 不限量
	if err != nil || n != 1 || tpl.IssuedCount.Get() != 8 {
		t.Errorf("unlimited: n=%d issued=%v err=%v", n, tpl.IssuedCount.Get(), err)
	}
	n, tpl, err = reserve(3, 3) // 刚好到上限
	if err != nil || n != 1 || tpl.IssuedCount.Get() != 10 {
		t.Errorf("exact: n=%d issued=%v err=%v", n, tpl.IssuedCount.Get(), err)
	}
	var after []sxCouponTemplate
	err = fusion.From(sxCouponT, h).OrderBy(ctp.ID.Asc()).AllInto(ctx, &after)
	if err != nil || len(after) != 3 || after[0].IssuedCount.Get() != 8 || after[1].IssuedCount.Get() != 8 || after[2].IssuedCount.Get() != 10 {
		t.Errorf("after = %+v err=%v", after, err)
	}

	// 积分入账：SetExpr 之后直接拿到新余额
	sxExec(t, h, `INSERT INTO sx_accounts (id, balance) VALUES (1, 100)`)
	acc := sxAccountT.Proto
	a := &sxAccount{}
	err = fusion.Update(sxAccountT, h, a).Where(acc.ID.Eq(1)).
		SetExpr(acc.Balance, expr.Add(expr.OwnCol(acc.Balance), expr.Literal(50))).
		ReturnAll().ExpectAffected(1).Exec(ctx)
	if err != nil || a.Balance.Get() != 150 || a.ID.Get() != 1 {
		t.Errorf("credit points: balance=%v err=%v", a.Balance.Get(), err)
	}
}

// 失败计数 upsert：冲突时 fail_count + 1，达到阈值把状态改成 failed（CASE 读取本行的列）。
func TestSX_UpsertCaseOnOwnColumns(t *testing.T) {
	h := sxOpen(t)
	w := sxWorkerT.Proto
	ctx := context.Background()

	record := func(lastErr string) error {
		// 第一次是插入：记一次失败；之后每次冲突 fail_count + 1
		row := &sxWorker{}
		row.Name.Set("w1")
		row.FailCount.Set(1)
		row.Status.Set("pending")
		row.LastError.Set(lastErr)
		return fusion.Upsert(sxWorkerT, h, row).
			OnConflictCols(w.Name).
			DoUpdateSet(
				builder.SetExprOf(w.FailCount, expr.Add(expr.OwnCol(w.FailCount), expr.Literal(1))),
				// fail_count + 1 >= 3 才算彻底失败，否则保持 pending
				builder.SetExprOf(w.Status, expr.Case().
					When(expr.Gte(expr.Add(expr.OwnCol(w.FailCount), expr.Literal(1)), expr.Literal(3)), expr.Literal("failed")).
					Else(expr.Literal("pending"))),
				builder.SetCol(w.LastError, lastErr),
			).
			ReturnAll().Exec(ctx)
	}
	want := []struct {
		fails int
		st    string
	}{{1, "pending"}, {2, "pending"}, {3, "failed"}}
	for i, wv := range want {
		if err := record("boom"); err != nil {
			t.Fatalf("round %d: %v", i+1, err)
		}
		var got []sxWorker
		if err := fusion.From(sxWorkerT, h).AllInto(ctx, &got); err != nil || len(got) != 1 {
			t.Fatalf("load: %v %v", got, err)
		}
		if got[0].FailCount.Get() != wv.fails || got[0].Status.Get() != wv.st || got[0].LastError.Get() != "boom" {
			t.Errorf("round %d: fails=%d status=%q last_error=%q", i+1, got[0].FailCount.Get(), got[0].Status.Get(), got[0].LastError.Get())
		}
	}
}

// DELETE … RETURNING：硬删除 / 软删除都把被删的行拿回来。
func TestSX_DeleteExecReturning(t *testing.T) {
	h := sxOpen(t)
	sxSeedCustomers(t, h)
	j, c := sxJobT.Proto, sxCustomerT.Proto
	ctx := context.Background()
	sxExec(t, h, `INSERT INTO sx_jobs (id, owner_id, status) VALUES (1, NULL, 'pending'), (2, 7, 'done'), (3, NULL, 'done'), (4, NULL, 'pending')`)

	// 硬删除：清理已完成的任务，同时知道删掉了哪些
	rows, err := fusion.Delete(sxJobT, h).Where(j.Status.Eq("done")).ExpectAffected(2).ExecReturning(ctx)
	if err != nil {
		t.Fatalf("ExecReturning: %v", err)
	}
	if len(rows) != 2 || rows[0].ID.Get() != 2 || rows[0].OwnerID.Get() == nil || *rows[0].OwnerID.Get() != 7 || rows[1].ID.Get() != 3 {
		t.Errorf("deleted = %+v", rows)
	}
	left, err := fusion.From(sxJobT, h).Count(ctx)
	if err != nil || left != 2 {
		t.Errorf("left = %d err=%v", left, err)
	}

	// 软删除：返回的是打上删除标记之后的行；之后默认查询看不到它
	soft, err := fusion.Delete(sxCustomerT, h).Where(c.Name.Eq("Eve")).ExecReturning(ctx)
	if err != nil {
		t.Fatalf("soft ExecReturning: %v", err)
	}
	if len(soft) != 1 || soft[0].Name.Get() != "Eve" || soft[0].Deleted.Get() == nil {
		t.Errorf("soft deleted = name %q deleted_at %v", soft[0].Name.Get(), soft[0].Deleted.Get())
	}
	visible, err := fusion.From(sxCustomerT, h).Where(c.Name.Eq("Eve")).Count(ctx)
	if err != nil || visible != 0 {
		t.Errorf("soft deleted row still visible: n=%d err=%v", visible, err)
	}
	all, err := fusion.From(sxCustomerT, h).Unscoped().Where(c.Name.Eq("Eve")).Count(ctx)
	if err != nil || all != 1 {
		t.Errorf("unscoped: n=%d err=%v", all, err)
	}

	// ExecRows 不受影响：没有 RETURNING，返回受影响行数
	n, err := fusion.Delete(sxCustomerT, h).Where(c.Name.Eq("Zoe")).Unscoped().ExecRows(ctx)
	if err != nil || n != 1 {
		t.Errorf("hard delete ExecRows: n=%d err=%v", n, err)
	}
}

// ILike 在 SQLite 上降级为 LIKE（本来就不区分大小写）；RawPredicate 处理表达式写不出来的函数。
func TestSX_ILikeAndRawPredicate(t *testing.T) {
	h := sxOpen(t)
	sxSeedCustomers(t, h)
	c := sxCustomerT.Proto
	ctx := context.Background()

	rows, err := fusion.From(sxCustomerT, h).Where(c.Name.ILike("al%")).OrderBy(c.ID.Asc()).All(ctx)
	if err != nil || len(rows) != 2 || rows[0].Name.Get() != "Alice" || rows[1].Name.Get() != "ALICE" {
		t.Errorf("ILike: %v err=%v", sxNames(rows), err)
	}
	rows, err = fusion.From(sxCustomerT, h).Where(c.Name.NotILike("%o%")).OrderBy(c.ID.Asc()).All(ctx)
	// Alice / ALICE / Dave / Eve（Zoe 已软删除）
	if err != nil || len(rows) != 4 {
		t.Errorf("NotILike: %v err=%v", sxNames(rows), err)
	}

	// 生日提醒：strftime('%m-%d', birth_date) = ?
	rows, err = fusion.From(sxCustomerT, h).
		Where(expr.RawPredicate("strftime('%m-%d', ?) = ?", expr.OwnCol(c.BirthDate), "03-14")).
		OrderBy(c.ID.Asc()).All(ctx)
	if err != nil || len(rows) != 2 || rows[0].Name.Get() != "Alice" || rows[1].Name.Get() != "Carol" {
		t.Errorf("birthday: %v err=%v", sxNames(rows), err)
	}

	// 显示名：COALESCE(nick, name) 作为投影，以及 CASE 按出生年代分组
	type labeled struct {
		Name  string `db:"name"`
		Shown string `db:"shown"`
		Era   string `db:"era"`
	}
	var ls []labeled
	err = fusion.From(sxCustomerT, h).
		Select(c.Name.As("name"),
			fusion.Scalar(expr.Coalesce(expr.OwnCol(c.Nick), expr.OwnCol(c.Name))).As("shown"),
			fusion.Scalar(expr.Case().
				When(c.BirthDate.Gte("1995-01-01"), expr.Literal("gen-z")).
				Else(expr.Literal("millennial"))).As("era")).
		Where(c.ID.Lte(4)).OrderBy(c.ID.Asc()).AllInto(ctx, &ls)
	if err != nil {
		t.Fatalf("AllInto: %v", err)
	}
	want := []labeled{{"Alice", "Alice", "millennial"}, {"Bob", "Bobby", "millennial"}, {"Carol", "Carol", "gen-z"}, {"Dave", "Dave", "millennial"}}
	for i := range want {
		if ls[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, ls[i], want[i])
		}
	}
}

func sxNames(rows []sxCustomer) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name.Get()
	}
	return out
}

// SQLite 没有行锁：SKIP LOCKED 在校验阶段给出明确的错误，不发语句。
func TestSX_SkipLockedRejectedOnSQLite(t *testing.T) {
	h := sxOpen(t)
	j := sxJobT.Proto
	_, err := fusion.From(sxJobT, h).Where(j.OwnerID.IsNull()).Limit(1).ForUpdateSkipLocked().One(context.Background())
	if err == nil || !strings.Contains(err.Error(), "SQLite 不支持 FOR UPDATE SKIP LOCKED") {
		t.Errorf("want a clear error, got %v", err)
	}
}
