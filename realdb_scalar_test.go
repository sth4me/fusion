//go:build postgres || mysql

// 实库回归（标量表达式 / RETURNING / SKIP LOCKED）：两库共用的场景在 realScalarExpressions 里跑一遍，
// 只对某一库成立的路径各自成篇：PostgreSQL 的时区分桶与 SKIP LOCKED 认领，MySQL 的回读与拒绝路径。
package fusion_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sth4me/fusion"
	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/expr"
)

// RealCust / RealShopOrder 标量表达式场景的客户与订单。
type RealCust struct {
	ID   col.Col[int64]
	Nick col.Col[*string]
	Name col.Col[string]
}

type RealShopOrder struct {
	ID         col.Col[int64]
	CustomerID col.Col[int64]
	Shop       col.Col[string]
	Status     col.Col[string]
	Amount     col.Col[int]
	CreatedAt  col.Col[time.Time]
}

// RealTpl 配额扣减（total_quota 为 NULL 表示不限量）。
type RealTpl struct {
	ID          col.Col[int64]
	Code        col.Col[string]
	IssuedCount col.Col[int]
	TotalQuota  col.Col[*int]
}

// RealJob 队列认领（owner_id 为 NULL 表示未认领）。
type RealJob struct {
	ID      col.Col[int64]
	OwnerID col.Col[*int64]
	Status  col.Col[string]
}

// RealApt PostgreSQL：按门店时区切天的预约。
type RealApt struct {
	ID      col.Col[int64]
	StartAt col.Col[time.Time]
}

// castIntTy “转成整数”的类型名（两库写法不同）。
func (e *realEnv) castIntTy() string {
	if e.kind == realPG {
		return "integer"
	}
	return "signed"
}

// realScalarExpressions：条件聚合、JOIN 导出、ILIKE、CASE 赋值、带条件的原子扣减、RETURNING 的两种实现。
func realScalarExpressions(e *realEnv) {
	ctx := e.ctx()
	e.create("real_custs", "id "+e.idTy()+", nick VARCHAR(32), name VARCHAR(32) NOT NULL")
	e.create("real_shop_orders", "id "+e.idTy()+", customer_id BIGINT NOT NULL, shop VARCHAR(16) NOT NULL, status VARCHAR(16) NOT NULL, "+
		"amount INT NOT NULL, created_at "+e.timeTy()+" NOT NULL")
	C := fusion.Register[RealCust]("real_custs")
	O := fusion.Register[RealShopOrder]("real_shop_orders")
	c, o := C.Proto, O.Proto

	e.insert("real_custs", "id, nick, name", 1, nil, "Alice")
	e.insert("real_custs", "id, nick, name", 2, "Bobby", "Bob")
	e.insert("real_custs", "id, nick, name", 3, nil, "CAROL")
	seed := func(id, cust int, shop, status string, amount int, at string) {
		t := e.t
		t.Helper()
		when, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		row := &RealShopOrder{}
		row.ID.Set(int64(id))
		row.CustomerID.Set(int64(cust))
		row.Shop.Set(shop)
		row.Status.Set(status)
		row.Amount.Set(amount)
		row.CreatedAt.Set(when)
		if err := e.eng.Insert(O, row).Exec(ctx); err != nil {
			t.Fatalf("seed order %d: %v", id, err)
		}
	}
	seed(1, 1, "east", "paid", 1000, "2026-03-01T10:00:00Z")
	seed(2, 1, "east", "paid", 2500, "2026-03-01T12:00:00Z")
	seed(3, 2, "east", "refunded", 300, "2026-03-02T09:00:00Z")
	seed(4, 3, "east", "pending", 700, "2026-03-03T09:00:00Z")
	seed(5, 4, "west", "paid", 900, "2026-03-02T10:00:00Z")
	seed(6, 2, "west", "cancelled", 100, "2026-03-03T11:00:00Z")
	seed(7, 1, "north", "pending", 500, "2026-03-04T09:00:00Z")
	e.insert("real_custs", "id, nick, name", 4, nil, "Dave")

	// --- 仪表盘：条件聚合 + HAVING ---
	type shopStats struct {
		Shop       string `db:"shop"`
		OrderCount int64  `db:"order_count"`
		PaidAmount int64  `db:"paid_amount"`
		RefundCnt  int64  `db:"refund_cnt"`
		Buyers     int64  `db:"buyers"`
	}
	shop := o.Shop.As("shop")
	paidSum := func() expr.Scalar {
		return expr.Func("SUM", expr.Case().When(o.Status.Eq("paid"), expr.OwnCol(o.Amount)).Else(expr.Literal(0)))
	}
	paidAmount := fusion.Scalar(paidSum()).As("paid_amount")
	var stats []shopStats
	err := e.eng.From(O).
		Select(shop,
			fusion.Count[RealShopOrder]().As("order_count"),
			paidAmount,
			fusion.SumOf(expr.Case().When(o.Status.Eq("refunded"), expr.Literal(1)).Else(expr.Literal(0))).As("refund_cnt"),
			fusion.CountDistinct(o.CustomerID).As("buyers")).
		GroupBy(shop).
		OrderBy(paidAmount.Desc(), shop.Asc()).
		AllInto(ctx, &stats)
	if err != nil {
		e.t.Fatalf("dashboard: %v", err)
	}
	want := []shopStats{{"east", 4, 3500, 1, 3}, {"west", 2, 900, 0, 2}, {"north", 1, 0, 0, 1}}
	if len(stats) != len(want) {
		e.t.Fatalf("dashboard rows = %+v", stats)
	}
	for i := range want {
		if stats[i] != want[i] {
			e.t.Errorf("dashboard row %d = %+v, want %+v", i, stats[i], want[i])
		}
	}
	// HAVING 比较聚合值：只留实收超过 1000 的门店
	var busy []shopStats
	err = e.eng.From(O).Select(shop, fusion.Count[RealShopOrder]().As("order_count")).
		GroupBy(shop).
		Having(expr.Gt(paidSum(), expr.Literal(1000))).
		AllInto(ctx, &busy)
	if err != nil || len(busy) != 1 || busy[0].Shop != "east" {
		e.t.Errorf("having: %+v err=%v, want only east", busy, err)
	}

	// --- JOIN 导出：COALESCE / 简单 CASE / CAST，列引用在显式别名下照样对得上 ---
	type exportRow struct {
		ID       int64  `db:"id"`
		Shop     string `db:"shop"`
		Status   string `db:"status"`
		Customer string `db:"customer"`
		Kind     string `db:"kind"`
		Amount   int64  `db:"amount"`
	}
	var ex []exportRow
	err = e.eng.From(O).As("o").Join(fusion.LeftJoin, C, "c", o.CustomerID.EqCol(c.ID)).
		Select(o.ID.As("id"), o.Shop.As("shop"), o.Status.As("status"),
			fusion.Scalar(expr.Coalesce(expr.OwnCol(c.Nick), expr.OwnCol(c.Name), expr.Literal(""))).As("customer"),
			fusion.Scalar(expr.CaseOf(expr.OwnCol(o.Status)).
				WhenValue(expr.Literal("paid"), expr.Literal("done")).
				WhenValue(expr.Literal("pending"), expr.Literal("waiting")).
				Else(expr.Literal("other"))).As("kind"),
			fusion.Scalar(expr.Cast(expr.Add(expr.OwnCol(o.Amount), expr.Literal(0)), e.castIntTy())).As("amount")).
		Where(o.Shop.Eq("east")).OrderBy(o.ID.Asc()).AllInto(ctx, &ex)
	if err != nil {
		e.t.Fatalf("join export: %v", err)
	}
	wantEx := []exportRow{
		{1, "east", "paid", "Alice", "done", 1000},
		{2, "east", "paid", "Alice", "done", 2500},
		{3, "east", "refunded", "Bobby", "other", 300},
		{4, "east", "pending", "CAROL", "waiting", 700},
	}
	if len(ex) != len(wantEx) {
		e.t.Fatalf("export rows = %+v", ex)
	}
	for i := range wantEx {
		if ex[i] != wantEx[i] {
			e.t.Errorf("export row %d = %+v, want %+v", i, ex[i], wantEx[i])
		}
	}

	// --- ILIKE：PostgreSQL 用 ILIKE，MySQL 降级成 LIKE（默认排序规则不区分大小写） ---
	var matched []RealCust
	if matched, err = e.eng.From(C).Where(c.Name.ILike("carol")).All(ctx); err != nil || len(matched) != 1 || matched[0].ID.Get() != 3 {
		e.t.Errorf("ILike: rows=%d err=%v, want CAROL", len(matched), err)
	}
	if matched, err = e.eng.From(C).Where(c.Name.NotILike("%o%")).All(ctx); err != nil || len(matched) != 2 || matched[0].Name.Get() != "Alice" || matched[1].Name.Get() != "Dave" {
		e.t.Errorf("NotILike: rows=%d err=%v, want Alice and Dave", len(matched), err)
	}

	// --- CASE 条件赋值 + ReturnAll：PG 是 UPDATE … RETURNING，MySQL 是更新后按主键回读 ---
	tgt := &RealShopOrder{}
	tgt.ID.Set(1)
	q := realQueries(e.t)
	err = e.eng.Update(O, tgt).
		SetExpr(o.Status, expr.Case().When(o.Status.Eq("paid"), expr.Literal("settled")).Else(expr.OwnCol(o.Status))).
		ReturnAll().ExpectAffected(1).Exec(ctx)
	if err != nil {
		e.t.Fatalf("mark settled: %v", err)
	}
	if tgt.Status.Get() != "settled" || tgt.ID.Get() != 1 || tgt.Amount.Get() != 1000 || tgt.Shop.Get() != "east" {
		e.t.Errorf("row after update: status=%q id=%d amount=%d shop=%q", tgt.Status.Get(), tgt.ID.Get(), tgt.Amount.Get(), tgt.Shop.Get())
	}
	if tgt.Status.IsSet() || tgt.Amount.IsSet() {
		e.t.Error("ReturnAll must not change dirty flags")
	}
	wantQueries := 1
	if e.kind == realMySQL {
		wantQueries = 2 // UPDATE + 按主键回读
	}
	if *q != wantQueries {
		e.t.Errorf("statements = %d, want %d", *q, wantQueries)
	}
	if got := e.scalar("SELECT status FROM real_shop_orders WHERE id = 1"); got != "settled" {
		e.t.Errorf("status in db = %q", got)
	}
	// 条件不成立的行：CASE 回到原值
	kept := &RealShopOrder{}
	kept.ID.Set(3)
	if err = e.eng.Update(O, kept).SetExpr(o.Status, expr.Case().When(o.Status.Eq("paid"), expr.Literal("settled")).Else(expr.OwnCol(o.Status))).
		ReturnAll().Exec(ctx); err != nil || kept.Status.Get() != "refunded" {
		e.t.Errorf("unmatched CASE: status=%q err=%v", kept.Status.Get(), err)
	}

	// --- 配额扣减：条件写在 WHERE 里，“够才扣”一条语句完成 ---
	e.create("real_tpls", "id "+e.idTy()+", code VARCHAR(32) NOT NULL UNIQUE, issued_count INT NOT NULL DEFAULT 0, total_quota INT")
	Tp := fusion.Register[RealTpl]("real_tpls")
	tp := Tp.Proto
	e.insert("real_tpls", "id, code, issued_count, total_quota", 1, "tight", 8, 10)
	e.insert("real_tpls", "id, code, issued_count, total_quota", 2, "unlimited", 5, nil)
	e.insert("real_tpls", "id, code, issued_count, total_quota", 3, "exact", 7, 10)
	// PG 的 ReturnAll 走 RETURNING，target 不需要主键，顺便拿回扣减后的值；
	// MySQL 只能按主键回读（target 上得有主键），条件扣减用 ExecRows 看影响行数就够了
	reserve := func(id int64, n int) (int64, *RealTpl, error) {
		tpl := &RealTpl{}
		upd := e.eng.Update(Tp, tpl).Where(tp.ID.Eq(id)).
			Where(expr.IsNull(expr.OwnCol(tp.TotalQuota)).
				Or(expr.Lte(expr.Add(expr.OwnCol(tp.IssuedCount), expr.Literal(n)), expr.OwnCol(tp.TotalQuota)))).
			SetExpr(tp.IssuedCount, expr.Add(expr.OwnCol(tp.IssuedCount), expr.Literal(n)))
		if e.kind == realMySQL {
			k, err := upd.ExecRows(ctx)
			return k, nil, err
		}
		k, err := upd.ReturnAll().ExecRows(ctx)
		return k, tpl, err
	}
	if n, tpl, err := reserve(1, 3); err != nil || n != 0 {
		e.t.Errorf("over quota: rows=%d err=%v", n, err)
	} else if tpl != nil && tpl.IssuedCount.IsSet() {
		e.t.Error("0 rows matched: nothing should be backfilled")
	}
	if n, tpl, err := reserve(2, 3); err != nil || n != 1 || (tpl != nil && (tpl.IssuedCount.Get() != 8 || tpl.TotalQuota.Get() != nil)) {
		e.t.Errorf("unlimited: rows=%d tpl=%+v err=%v", n, tpl, err)
	}
	if n, tpl, err := reserve(3, 3); err != nil || n != 1 || (tpl != nil && tpl.IssuedCount.Get() != 10) {
		e.t.Errorf("exact: rows=%d tpl=%+v err=%v", n, tpl, err)
	}
	for id, want := range map[string]string{"1": "8", "2": "8", "3": "10"} {
		if got := e.scalar("SELECT issued_count FROM real_tpls WHERE id = " + id); got != want {
			e.t.Errorf("template %s issued_count = %s, want %s", id, got, want)
		}
	}

	// --- ExecReturning：PG 返回所有被更新的行；MySQL 直接报错、不发语句 ---
	q = realQueries(e.t)
	rows, err := e.eng.Update(O, &RealShopOrder{}).Where(o.Status.Eq("pending")).
		SetExpr(o.Status, expr.Literal("expired")).ExpectAffected(2).ExecReturning(ctx)
	if e.kind == realMySQL {
		if err == nil || !strings.Contains(err.Error(), "MySQL 不支持 UPDATE … RETURNING") || *q != 0 {
			e.t.Errorf("mysql ExecReturning: err=%v statements=%d", err, *q)
		}
	} else {
		if err != nil || len(rows) != 2 || rows[0].ID.Get() != 4 || rows[1].ID.Get() != 7 || rows[0].Status.Get() != "expired" {
			e.t.Errorf("ExecReturning: %+v err=%v", rows, err)
		}
		if *q != 1 {
			e.t.Errorf("ExecReturning statements = %d, want 1", *q)
		}
	}

	// --- MySQL 的 ReturnAll 需要目标上有主键：没有就在发出 UPDATE 之前报错 ---
	q = realQueries(e.t)
	noPK := &RealShopOrder{}
	err = e.eng.Update(O, noPK).Where(o.ID.Eq(5)).SetExpr(o.Amount, expr.Literal(1)).ReturnAll().Exec(ctx)
	if e.kind == realMySQL {
		if err == nil || !strings.Contains(err.Error(), "主键 id 是零值") || *q != 0 {
			e.t.Errorf("mysql ReturnAll without pk: err=%v statements=%d", err, *q)
		}
		if got := e.scalar("SELECT amount FROM real_shop_orders WHERE id = 5"); got != "900" {
			e.t.Errorf("the UPDATE must not be sent, amount = %s", got)
		}
	} else if err != nil || *q != 1 || noPK.Amount.Get() != 1 {
		e.t.Errorf("pg ReturnAll with Where: %+v err=%v statements=%d", noPK.Amount.Get(), err, *q)
	}

	// --- DELETE … RETURNING：PG 拿回被删的行；MySQL 报错、不发语句 ---
	q = realQueries(e.t)
	deleted, err := e.eng.Delete(O).Where(o.Status.Eq("cancelled")).ExecReturning(ctx)
	if e.kind == realMySQL {
		if err == nil || !strings.Contains(err.Error(), "MySQL 不支持 DELETE … RETURNING") || *q != 0 {
			e.t.Errorf("mysql delete ExecReturning: err=%v statements=%d", err, *q)
		}
	} else {
		if err != nil || len(deleted) != 1 || deleted[0].ID.Get() != 6 || deleted[0].Shop.Get() != "west" || *q != 1 {
			e.t.Errorf("delete ExecReturning: %+v err=%v statements=%d", deleted, err, *q)
		}
	}

	// --- SKIP LOCKED：另一个事务锁住的行直接跳过，两个 worker 各拿到不同的行 ---
	e.create("real_jobs", "id "+e.idTy()+", owner_id BIGINT, status VARCHAR(16) NOT NULL DEFAULT 'pending'")
	J := fusion.Register[RealJob]("real_jobs")
	j := J.Proto
	for i := 1; i <= 3; i++ {
		e.insert("real_jobs", "status", "pending") // 整行都是默认值的任务，只能用原生 SQL 插入
	}
	next := func(qctx context.Context) (int64, error) {
		rows, err := e.eng.From(J).Where(j.OwnerID.IsNull()).OrderBy(j.ID.Asc()).Limit(1).ForUpdateSkipLocked().All(qctx)
		if err != nil {
			return 0, err
		}
		if len(rows) == 0 {
			return 0, errors.New("no free job")
		}
		return rows[0].ID.Get(), nil
	}
	var first, other int64
	err = e.eng.Tx(ctx, func(tctx context.Context) error {
		var err error
		if first, err = next(tctx); err != nil { // 在事务里锁住第一行
			return err
		}
		// 另一个连接（ctx 不带事务）：SKIP LOCKED 跳过被锁的行，拿到下一行而不是等待
		other, err = next(context.Background())
		return err
	})
	if err != nil {
		e.t.Fatalf("skip locked: %v", err)
	}
	if first != 1 || other != 2 {
		e.t.Errorf("first=%d other=%d, want 1 and 2", first, other)
	}
	// 事务结束，锁释放：第一行又能拿到了
	if again, err := next(ctx); err != nil || again != 1 {
		e.t.Errorf("after commit: next=%d err=%v, want 1", again, err)
	}
}

// TestRealPG_ScalarTimezone：按门店时区分桶——AT TIME ZONE 没有通用写法，只把运算符留成原文，
// 列引用与时区参数仍然由 fusion 渲染；同一个表达式值同时用在投影、GROUP BY、ORDER BY 和 WHERE 里。
func TestRealPG_ScalarTimezone(t *testing.T) {
	e := realOpen(t, realPG)
	ctx := e.ctx()
	e.create("real_apts", "id "+e.idTy()+", start_at TIMESTAMPTZ NOT NULL")
	A := fusion.Register[RealApt]("real_apts")
	a := A.Proto
	for _, at := range []string{"2026-03-01T23:30:00Z", "2026-03-02T00:30:00Z", "2026-03-01T10:00:00Z"} {
		when, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		row := &RealApt{}
		row.StartAt.Set(when)
		if err := e.eng.Insert(A, row).Exec(ctx); err != nil {
			e.t.Fatalf("seed: %v", err)
		}
	}

	type dayRow struct {
		Day time.Time `db:"day"`
		N   int64     `db:"n"`
	}
	for tz, want := range map[string][]dayRow{
		"UTC":                 {{time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), 2}, {time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC), 1}},
		"Asia/Shanghai":       {{time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), 1}, {time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC), 2}},
		"America/Los_Angeles": {{time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), 3}},
	} {
		day := fusion.Scalar(expr.RawExpr("(? AT TIME ZONE ?)::date", expr.OwnCol(a.StartAt), tz)).As("day")
		var rows []dayRow
		err := e.eng.From(A).Select(day, fusion.Count[RealApt]().As("n")).
			GroupBy(day).OrderBy(day.Asc()).AllInto(ctx, &rows)
		if err != nil {
			t.Fatalf("%s: %v", tz, err)
		}
		if len(rows) != len(want) {
			t.Fatalf("%s: rows = %+v", tz, rows)
		}
		for i := range want {
			if !rows[i].Day.Equal(want[i].Day) || rows[i].N != want[i].N {
				t.Errorf("%s row %d = %s ×%d, want %s ×%d", tz, i, rows[i].Day.Format("2006-01-02"), rows[i].N, want[i].Day.Format("2006-01-02"), want[i].N)
			}
		}
	}

	// date_trunc 也只是函数调用：参数位置上放 AT TIME ZONE 片段
	trunc := fusion.Scalar(expr.Func("date_trunc", expr.Literal("day"),
		expr.RawExpr("? AT TIME ZONE ?", expr.OwnCol(a.StartAt), "Asia/Shanghai"))).As("day")
	var rows []dayRow
	if err := e.eng.From(A).Select(trunc, fusion.Count[RealApt]().As("n")).GroupBy(trunc).OrderBy(trunc.Asc()).AllInto(ctx, &rows); err != nil {
		t.Fatalf("date_trunc: %v", err)
	} else if len(rows) != 2 || rows[0].Day.Format("2006-01-02") != "2026-03-01" || rows[0].N != 1 || rows[1].N != 2 {
		t.Errorf("date_trunc buckets = %+v", rows)
	}

	// WHERE 里比较两个时区的“天”：$1 是列（原地渲染），$2 / $3 是时区参数
	late, err := e.eng.From(A).Where(expr.RawPredicate("($1 AT TIME ZONE $2)::date > ($1 AT TIME ZONE $3)::date",
		expr.OwnCol(a.StartAt), "Asia/Shanghai", "UTC")).OrderBy(a.ID.Asc()).All(ctx)
	if err != nil || len(late) != 1 || late[0].ID.Get() != 1 {
		t.Errorf("appointments whose Shanghai day is after their UTC day: %v err=%v", realAptIDs(late), err)
	}
	// 同一个 $N 重复出现只占一个参数
	q := realQueries(t)
	sqls := realCapture(t)
	if _, err = e.eng.From(A).Where(expr.RawPredicate("($1 AT TIME ZONE $2)::date = ($1 AT TIME ZONE $2)::date",
		expr.OwnCol(a.StartAt), "UTC")).All(ctx); err != nil || *q != 1 || len(sqls()) != 1 {
		t.Errorf("repeated $N: err=%v", err)
	} else {
		// "start_at" AT TIME ZONE $1 … AT TIME ZONE $1：$2 不出现
		if strings.Contains(sqls()[0], "$2") {
			t.Errorf("repeated position must share one parameter: %s", sqls()[0])
		}
	}
}

func realAptIDs(rows []RealApt) []int64 {
	out := make([]int64, len(rows))
	for i, r := range rows {
		out[i] = r.ID.Get()
	}
	return out
}

// realCapture 记录此后执行的 SQL 文本。
func realCapture(t *testing.T) func() []string {
	t.Helper()
	var sqls []string
	un := fusion.AddQueryHook(func(_ context.Context, info fusion.QueryInfo) error {
		sqls = append(sqls, info.SQL)
		return nil
	})
	t.Cleanup(un)
	return func() []string { return sqls }
}

// TestRealPG_ClaimJobSkipLocked：一条语句认领队列任务——
// UPDATE … WHERE id IN (SELECT … LIMIT 1 FOR UPDATE SKIP LOCKED)。并发的两个事务各拿到不同的行。
// MySQL 不允许在 UPDATE 的子查询里引用被更新的表（错误 1093），所以这是 PostgreSQL 专属的写法。
func TestRealPG_ClaimJobSkipLocked(t *testing.T) {
	e := realOpen(t, realPG)
	ctx := e.ctx()
	e.create("real_jobs", "id "+e.idTy()+", owner_id BIGINT, status VARCHAR(16) NOT NULL DEFAULT 'pending'")
	J := fusion.Register[RealJob]("real_jobs")
	j := J.Proto
	for i := 1; i <= 3; i++ {
		e.insert("real_jobs", "status", "pending") // 整行都是默认值的任务，只能用原生 SQL 插入
	}
	claim := func(qctx context.Context, owner int64) ([]RealJob, error) {
		free := e.eng.From(J).Select(j.ID.As("id")).Where(j.OwnerID.IsNull()).OrderBy(j.ID.Asc()).Limit(1).ForUpdateSkipLocked()
		return e.eng.Update(J, &RealJob{}).
			Where(expr.InSubquery("real_jobs.id", free)).
			SetExpr(j.OwnerID, expr.Literal(owner)).
			SetExpr(j.Status, expr.Literal("running")).
			ExpectAffected(1).
			ExecReturning(qctx)
	}
	var first, other []RealJob
	err := e.eng.Tx(ctx, func(tctx context.Context) error {
		var err error
		if first, err = claim(tctx, 1); err != nil {
			return fmt.Errorf("claim inside tx: %w", err)
		}
		// 另一个连接并发认领：子查询跳过被锁住的行，拿到下一行
		other, err = claim(context.Background(), 2)
		return err
	})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(first) != 1 || first[0].ID.Get() != 1 || first[0].OwnerID.Get() == nil || *first[0].OwnerID.Get() != 1 || first[0].Status.Get() != "running" {
		t.Errorf("first claim = %s", realJobString(first))
	}
	if len(other) != 1 || other[0].ID.Get() != 2 || other[0].OwnerID.Get() == nil || *other[0].OwnerID.Get() != 2 {
		t.Errorf("concurrent claim = %s, want job 2", realJobString(other))
	}
	third, err := claim(ctx, 3)
	if err != nil || len(third) != 1 || third[0].ID.Get() != 3 {
		t.Errorf("third claim = %s err=%v, want job 3", realJobString(third), err)
	}
	// 没有空闲任务了：影响 0 行，ExpectAffected 把它报出来
	if _, err = claim(ctx, 4); !errors.Is(err, fusion.ErrExpectAffectedMismatch) {
		t.Errorf("empty queue: err = %v, want ErrExpectAffectedMismatch", err)
	}
	if got := e.scalar("SELECT COUNT(*) FROM real_jobs WHERE owner_id IS NULL"); got != "0" {
		t.Errorf("free jobs = %s, want 0", got)
	}
}

func realJobString(rows []RealJob) string {
	out := make([]string, len(rows))
	for i, r := range rows {
		owner := int64(-1)
		if r.OwnerID.Get() != nil {
			owner = *r.OwnerID.Get()
		}
		out[i] = fmt.Sprintf("{id:%d owner:%d status:%s}", r.ID.Get(), owner, r.Status.Get())
	}
	return strings.Join(out, " ")
}
