package fusion_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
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
	"github.com/sth4me/fusion/rel"
	"github.com/sth4me/fusion/relation"

	_ "modernc.org/sqlite"
)

// 本文件是本轮修复/增强的端到端回归（SQLite 实库执行）。实库相关的差异（RETURNING 行序、
// MySQL 的 LastInsertId / ReturnAll）另见 realdb_regression_test.go。

// rgBase / rgTenant / rgUserRels 是未导出类型的嵌入结构体（mixin）：主键、普通列、
// 关联字段都声明在 mixin 里，验证各处都按“字段路径”而不是单级索引定位。
type rgBase struct {
	ID        col.Col[int64]
	CreatedAt col.Col[time.Time]
}

type rgTenant struct {
	Code col.Col[string]
}

type rgUserRels struct {
	Posts rel.RelMany[rgPost]
	Dept  rel.Rel[rgDept]
}

type rgUser struct {
	rgBase
	rgTenant
	rgUserRels
	Name    col.Col[string]
	Age     col.Col[int]
	DeptID  col.Col[*int64]
	Deleted col.SoftDelete
}

type rgDeptRels struct {
	Posts rel.RelMany[rgPost]
}

type rgDept struct {
	ID   col.Col[int64]
	Name col.Col[string]
	rgDeptRels
}

type rgPost struct {
	ID       col.Col[int64]
	UserID   col.Col[int64]
	DeptID   col.Col[int64]
	Title    col.Col[string]
	Deleted  col.SoftDelete
	Comments rel.RelMany[rgComment]
	Author   rel.Rel[rgUser]
}

type rgComment struct {
	ID     col.Col[int64]
	PostID col.Col[int64]
	Body   col.Col[string]
}

type rgTag struct {
	ID   col.Col[int64]
	Code col.Col[string]
	Name col.Col[string]
}

type rgCounter struct {
	ID   col.Col[int64]
	Code col.Col[string]
	N    col.Col[int]
}

type rgStock struct {
	ID  col.Col[int64]
	Sku col.Col[string]
	Qty col.Col[int]
}

// rgMember 复合主键模型。
type rgMember struct {
	UserID col.Col[int64] `db:"pk"`
	RoleID col.Col[int64] `db:"pk"`
	Note   col.Col[string]
}

var (
	rgOnce     sync.Once
	rgUserT    *meta.Table[rgUser]
	rgDeptT    *meta.Table[rgDept]
	rgPostT    *meta.Table[rgPost]
	rgTagT     *meta.Table[rgTag]
	rgCounterT *meta.Table[rgCounter]
	rgStockT   *meta.Table[rgStock]
	rgMemberT  *meta.Table[rgMember]
)

// rgOpen 建一个临时文件库（连接池 > 1，事务内再发查询不会自己卡住）并建表、注册模型与关联。
func rgOpen(t *testing.T) (*sql.DB, fusion.DB) {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "reg.db") + "?_pragma=busy_timeout(5000)"
	raw, h, err := fusion.Open("sqlite", dsn, dialect.SQLiteDialect)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	raw.SetMaxOpenConns(8)
	for _, ddl := range []string{
		`CREATE TABLE rg_users (id INTEGER PRIMARY KEY, created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			code TEXT NOT NULL DEFAULT 'x', name TEXT NOT NULL, age INTEGER NOT NULL DEFAULT 0, dept_id INTEGER, deleted_at TIMESTAMP)`,
		`CREATE TABLE rg_depts (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE rg_posts (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL, dept_id INTEGER NOT NULL,
			title TEXT NOT NULL, deleted_at TIMESTAMP)`,
		`CREATE TABLE rg_comments (id INTEGER PRIMARY KEY, post_id INTEGER NOT NULL, body TEXT NOT NULL)`,
		`CREATE TABLE rg_tags (id INTEGER PRIMARY KEY, code TEXT NOT NULL UNIQUE, name TEXT)`,
		`CREATE TABLE rg_counters (id INTEGER PRIMARY KEY, code TEXT NOT NULL UNIQUE, n INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE rg_stocks (id INTEGER PRIMARY KEY, sku TEXT NOT NULL UNIQUE, qty INTEGER NOT NULL)`,
		`CREATE TABLE rg_members (user_id INTEGER NOT NULL, role_id INTEGER NOT NULL, note TEXT, PRIMARY KEY (user_id, role_id))`,
		`CREATE TABLE rg_notes (id INTEGER PRIMARY KEY, note TEXT)`,
	} {
		if _, err := raw.Exec(ddl); err != nil {
			t.Fatalf("ddl: %v", err)
		}
	}
	rgOnce.Do(func() {
		rgUserT = fusion.Register[rgUser]("rg_users")
		rgDeptT = fusion.Register[rgDept]("rg_depts")
		rgPostT = fusion.Register[rgPost]("rg_posts")
		fusion.Register[rgComment]("rg_comments")
		rgTagT = fusion.Register[rgTag]("rg_tags")
		rgCounterT = fusion.Register[rgCounter]("rg_counters")
		rgStockT = fusion.Register[rgStock]("rg_stocks")
		rgMemberT = fusion.Register[rgMember]("rg_members")

		relation.HasMany(func(u *rgUser) any { return &u.Posts }, func(p *rgPost) any { return &p.UserID }, func(u *rgUser) any { return &u.ID })
		relation.BelongsTo(func(u *rgUser) any { return &u.Dept }, func(u *rgUser) any { return &u.DeptID }, func(d *rgDept) any { return &d.ID })
		relation.HasMany(func(p *rgPost) any { return &p.Comments }, func(c *rgComment) any { return &c.PostID }, func(p *rgPost) any { return &p.ID })
		relation.HasMany(func(d *rgDept) any { return &d.Posts }, func(p *rgPost) any { return &p.DeptID }, func(d *rgDept) any { return &d.ID })
	})
	return raw, h
}

// rgSeed 写入固定数据：
//
//	depts: 1 eng, 2 ops
//	users: 1 alice(d1) 2 bob(d2) 3 carol(无部门) 4 dave(d1)
//	posts: 1 alice/d1  2 alice/d1  3 bob/d2  4 carol/d1(已软删除)  5 user 99/d2
//	comments: 1,2 → post 1；3 → post 2；4 → post 3
func rgSeed(t *testing.T, h fusion.DB) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`INSERT INTO rg_depts (id, name) VALUES (1, 'eng'), (2, 'ops')`,
		`INSERT INTO rg_users (id, name, age, dept_id) VALUES (1, 'alice', 30, 1), (2, 'bob', 20, 2), (3, 'carol', 25, NULL), (4, 'dave', 35, 1)`,
		`INSERT INTO rg_posts (id, user_id, dept_id, title, deleted_at) VALUES
			(1, 1, 1, 'p1', NULL), (2, 1, 1, 'p2', NULL), (3, 2, 2, 'p3', NULL),
			(4, 3, 1, 'p4', '2026-01-01 00:00:00'), (5, 99, 2, 'p5', NULL)`,
		`INSERT INTO rg_comments (id, post_id, body) VALUES (1, 1, 'c1'), (2, 1, 'c2'), (3, 2, 'c3'), (4, 3, 'c4')`,
	} {
		if _, err := h.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
}

func rgExec(t *testing.T, h fusion.DB, stmt string) {
	t.Helper()
	if _, err := h.ExecContext(context.Background(), stmt); err != nil {
		t.Fatalf("exec %q: %v", stmt, err)
	}
}

// rgSQLCapture 记录此后执行的 SQL（钩子在查询的调用方 goroutine 里同步触发）。
func rgSQLCapture(t *testing.T) *[]string {
	t.Helper()
	var sqls []string
	un := fusion.AddQueryHook(func(_ context.Context, info fusion.QueryInfo) error {
		sqls = append(sqls, info.SQL)
		return nil
	})
	t.Cleanup(un)
	return &sqls
}

// --- 嵌入结构体（mixin）里的列、主键、关联 ---

func TestReg_EmbeddedMixinCRUD(t *testing.T) {
	_, h := rgOpen(t)
	Users := rgUserT
	ctx := context.Background()

	u := &rgUser{}
	u.Name.Set("mixin")
	u.Age.Set(1)
	dept := int64(2)
	u.DeptID.Set(&dept)
	if err := fusion.Insert(Users, h, u).ReturnAll().Exec(ctx); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// 主键声明在 rgBase 里：RETURNING 回填到提升字段 ID
	if u.ID.Get() != 1 {
		t.Errorf("ID (in mixin) not backfilled: %d", u.ID.Get())
	}
	// ReturnAll：数据库默认值回填（code 的 DEFAULT 'x'、created_at 的 CURRENT_TIMESTAMP）
	if u.Code.Get() != "x" {
		t.Errorf("Code default not backfilled: %q", u.Code.Get())
	}
	if u.CreatedAt.Get().IsZero() {
		t.Error("CreatedAt default not backfilled")
	}
	// 回填只写值，不置 set 标志：Name 仍是“已修改”，Code 不是
	if !u.Name.IsSet() || u.Code.IsSet() {
		t.Errorf("ReturnAll must not change dirty flags: Name.IsSet=%v Code.IsSet=%v", u.Name.IsSet(), u.Code.IsSet())
	}

	got, err := fusion.From(Users, h).Where(Users.Proto.Name.Eq("mixin")).One(ctx)
	if err != nil {
		t.Fatalf("one: %v", err)
	}
	if got.ID.Get() != 1 || got.Code.Get() != "x" || got.Age.Get() != 1 || got.DeptID.Get() == nil || *got.DeptID.Get() != 2 {
		t.Errorf("mixin columns not scanned: %+v", []any{got.ID.Get(), got.Code.Get(), got.Age.Get(), got.DeptID.Get()})
	}

	// 按主键更新：主键值取自 mixin 字段
	got.Age.Set(2)
	if n, err := fusion.Update(Users, h, &got).ExpectAffected(1).ExecRows(ctx); err != nil || n != 1 {
		t.Fatalf("update by mixin PK: rows=%d err=%v", n, err)
	}
	again, _ := fusion.From(Users, h).Where(Users.Proto.ID.Eq(1)).One(ctx)
	if again.Age.Get() != 2 {
		t.Errorf("age after update = %d, want 2", again.Age.Get())
	}

	// 主键没赋值的对象（零值、也没 Set）不能“按主键更新”：以前生成 WHERE id = 0，静默影响 0 行
	var blank rgUser
	blank.Name.Set("nope")
	_, err = fusion.Update(Users, h, &blank).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "primary key") {
		t.Errorf("update with zero pk should fail clearly, got %v", err)
	}
	// 显式 Set(0) 视为有意为之：照常执行（匹配不到行就是 0 行）
	blank.ID.Set(0)
	if n, err := fusion.Update(Users, h, &blank).ExecRows(ctx); err != nil || n != 0 {
		t.Errorf("explicit Set(0) pk should execute: rows=%d err=%v", n, err)
	}
}

// --- DELETE 护栏 / 软删除 / 按主键删除 ---

func TestReg_DeleteGuard(t *testing.T) {
	_, h := rgOpen(t)
	rgSeed(t, h)
	Users := rgUserT
	ctx := context.Background()

	// 不带条件：拦截，一张表都不会少一行
	_, err := fusion.Delete(Users, h).ExecRows(ctx)
	if !errors.Is(err, fusion.ErrMissingWhereClause) {
		t.Fatalf("delete without Where: got %v, want ErrMissingWhereClause", err)
	}
	// 条件链里是空表达式（例如可选条件没拼上）同样算未设置
	_, err = fusion.Delete(Users, h).Where(expr.Expr{}).ExecRows(ctx)
	if !errors.Is(err, fusion.ErrMissingWhereClause) {
		t.Fatalf("delete with zero Expr: got %v, want ErrMissingWhereClause", err)
	}
	if n, _ := fusion.From(Users, h).Unscoped().Count(ctx); n != 4 {
		t.Fatalf("rows after blocked delete = %d, want 4", n)
	}

	// 软删除模型：默认改写为 UPDATE
	n, err := fusion.Delete(Users, h).Where(Users.Proto.Name.Eq("alice")).ExpectAffected(1).ExecRows(ctx)
	if err != nil || n != 1 {
		t.Fatalf("soft delete: rows=%d err=%v", n, err)
	}
	if n, _ := fusion.From(Users, h).Count(ctx); n != 3 {
		t.Errorf("visible rows after soft delete = %d, want 3", n)
	}
	if n, _ := fusion.From(Users, h).Unscoped().Count(ctx); n != 4 {
		t.Errorf("physical rows after soft delete = %d, want 4", n)
	}
	// 已软删除的行对 Update 不可见；Unscoped 才能改
	var u rgUser
	u.Age.Set(99)
	if n, _ := fusion.Update(Users, h, &u).Where(Users.Proto.Name.Eq("alice")).ExecRows(ctx); n != 0 {
		t.Errorf("update touched %d soft-deleted rows, want 0", n)
	}
	if n, _ := fusion.Update(Users, h, &u).Where(Users.Proto.Name.Eq("alice")).Unscoped().ExecRows(ctx); n != 1 {
		t.Errorf("Unscoped update touched %d rows, want 1", n)
	}

	// Unscoped：物理删除
	n, err = fusion.Delete(Users, h).Where(Users.Proto.Name.Eq("alice")).Unscoped().ExecRows(ctx)
	if err != nil || n != 1 {
		t.Fatalf("hard delete: rows=%d err=%v", n, err)
	}
	if n, _ := fusion.From(Users, h).Unscoped().Count(ctx); n != 3 {
		t.Errorf("physical rows after hard delete = %d, want 3", n)
	}

	// ExpectAffected 不符：语句已经执行（bob 被软删除），错误只是事后校验
	_, err = fusion.Delete(Users, h).Where(Users.Proto.Name.Eq("bob")).ExpectAffected(5).ExecRows(ctx)
	if !errors.Is(err, fusion.ErrExpectAffectedMismatch) {
		t.Errorf("ExpectAffected mismatch: got %v", err)
	}
	if n, _ := fusion.From(Users, h).Count(ctx); n != 2 {
		t.Errorf("visible rows = %d, want 2", n)
	}

	// 显式全表删除（含已软删除的 bob）：bob、carol、dave
	n, err = fusion.Delete(Users, h).AllRows().Unscoped().ExecRows(ctx)
	if err != nil || n != 3 {
		t.Fatalf("delete all rows: rows=%d err=%v", n, err)
	}
	if n, _ := fusion.From(Users, h).Unscoped().Count(ctx); n != 0 {
		t.Errorf("table should be empty, found %d rows", n)
	}
}

func TestReg_DeleteByIDCompositePK(t *testing.T) {
	_, h := rgOpen(t)
	Members := rgMemberT
	ctx := context.Background()
	rgExec(t, h, `INSERT INTO rg_members (user_id, role_id) VALUES (1, 10), (1, 11), (2, 10)`)
	assertRows := func(want int64) {
		t.Helper()
		if n, _ := fusion.From(Members, h).Count(ctx); n != want {
			t.Fatalf("members = %d, want %d", n, want)
		}
	}

	// 只按首列删除会连带删掉该用户的所有角色：必须报错
	_, err := fusion.DeleteByID(Members, h, int64(1)).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "复合主键") {
		t.Errorf("DeleteByID on composite PK: got %v", err)
	}
	assertRows(3)
	// 缺一列 / 多出未知列 / 值为 nil
	_, err = fusion.DeleteByIDs(Members, h, map[string]any{"user_id": int64(1)}).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "role_id") {
		t.Errorf("DeleteByIDs missing pk column: got %v", err)
	}
	_, err = fusion.DeleteByIDs(Members, h, map[string]any{"user_id": int64(1), "role_id": int64(10), "note": "x"}).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "note") {
		t.Errorf("DeleteByIDs with non-pk column: got %v", err)
	}
	_, err = fusion.DeleteByIDs(Members, h, map[string]any{"user_id": nil, "role_id": int64(10)}).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "nil") {
		t.Errorf("DeleteByIDs with nil value: got %v", err)
	}
	assertRows(3)

	// 完整主键：只删一行
	n, err := fusion.DeleteByIDs(Members, h, map[string]any{"user_id": int64(1), "role_id": int64(10)}).ExpectAffected(1).ExecRows(ctx)
	if err != nil || n != 1 {
		t.Fatalf("delete by full pk: rows=%d err=%v", n, err)
	}
	assertRows(2)
}

// --- UPDATE 表达式赋值（原子增减）---

func TestReg_UpdateSetExpr(t *testing.T) {
	_, h := rgOpen(t)
	Stocks := rgStockT
	ctx := context.Background()

	s := &rgStock{}
	s.Sku.Set("a")
	s.Qty.Set(10)
	if err := fusion.Insert(Stocks, h, s).Exec(ctx); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// 没有任何 Set 字段、只有 SetExpr + Where：合法（原子扣减的典型写法）
	n, err := fusion.Update(Stocks, h, &rgStock{}).
		Where(Stocks.Proto.Sku.Eq("a")).
		SetExpr(Stocks.Proto.Qty, expr.Sub(expr.OwnCol(Stocks.Proto.Qty), expr.Literal(3))).
		ExpectAffected(1).ExecRows(ctx)
	if err != nil || n != 1 {
		t.Fatalf("decrement: rows=%d err=%v", n, err)
	}
	got, _ := fusion.From(Stocks, h).Where(Stocks.Proto.Sku.Eq("a")).One(ctx)
	if got.Qty.Get() != 7 {
		t.Fatalf("qty = %d, want 7", got.Qty.Get())
	}

	// 只在库存 ≥ 10 时扣 5：qty=7 不满足 → 影响 0 行 → 乐观校验报冲突，不会扣成负数
	dec5 := func() (int64, error) {
		return fusion.Update(Stocks, h, &rgStock{}).
			Where(Stocks.Proto.Sku.Eq("a")).Where(Stocks.Proto.Qty.Gte(10)).
			SetExpr(Stocks.Proto.Qty, expr.Sub(expr.OwnCol(Stocks.Proto.Qty), expr.Literal(5))).
			ExpectAffected(1).ExecRows(ctx)
	}
	if n, err := dec5(); !errors.Is(err, fusion.ErrExpectAffectedMismatch) || n != 0 {
		t.Fatalf("insufficient stock should report conflict: rows=%d err=%v", n, err)
	}
	if got, _ := fusion.From(Stocks, h).Where(Stocks.Proto.Sku.Eq("a")).One(ctx); got.Qty.Get() != 7 {
		t.Errorf("qty must be untouched after the conflict, got %d", got.Qty.Get())
	}

	// 同一列既 Set 又 SetExpr → 构造期报错
	both := &rgStock{}
	both.Qty.Set(1)
	_, err = fusion.Update(Stocks, h, both).
		Where(Stocks.Proto.Sku.Eq("a")).
		SetExpr(Stocks.Proto.Qty, expr.Literal(2)).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "both Set and SetExpr") {
		t.Errorf("Set + SetExpr on same column should fail, got %v", err)
	}
	// 传了别的表的列
	_, err = fusion.Update(Stocks, h, &rgStock{}).
		Where(Stocks.Proto.Sku.Eq("a")).
		SetExpr(rgTagT.Proto.Code, expr.Literal("x")).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "belongs to table") {
		t.Errorf("SetExpr with foreign column should fail, got %v", err)
	}
	// nil target
	_, err = fusion.Update(Stocks, h, (*rgStock)(nil)).Where(Stocks.Proto.Sku.Eq("a")).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "target is nil") {
		t.Errorf("nil target should fail clearly, got %v", err)
	}
}

// --- Count / Having ---

func TestReg_CountGroupByDistinctHaving(t *testing.T) {
	_, h := rgOpen(t)
	rgSeed(t, h)
	Posts := rgPostT
	ctx := context.Background()

	// 可见的 post：user 1 ×2、user 2 ×1、user 99 ×1（user 3 的已软删除）→ 按 user_id 分组共 3 组。
	// 以前直接把投影换成 COUNT(*)，返回的是“第一组的行数”，与组数无关。
	n, err := fusion.From(Posts, h).GroupBy(Posts.Proto.UserID.GroupBy()).Count(ctx)
	if err != nil {
		t.Fatalf("grouped count: %v", err)
	}
	if n != 3 {
		t.Errorf("Count with GroupBy = %d, want 3 (number of groups)", n)
	}
	n, err = fusion.From(Posts, h).Distinct().Select(Posts.Proto.UserID.As("user_id")).Count(ctx)
	if err != nil {
		t.Fatalf("distinct count: %v", err)
	}
	if n != 3 {
		t.Errorf("Count with Distinct = %d, want 3", n)
	}
	if n, _ := fusion.From(Posts, h).Where(Posts.Proto.UserID.Eq(1)).Distinct().Select(Posts.Proto.DeptID.As("d")).Count(ctx); n != 1 {
		t.Errorf("Distinct count with Where = %d, want 1", n)
	}
	// LIMIT 作用于分组后的行
	n, _ = fusion.From(Posts, h).GroupBy(Posts.Proto.UserID.GroupBy()).Limit(1).Count(ctx)
	if n != 1 {
		t.Errorf("grouped count with LIMIT 1 = %d, want 1", n)
	}

	// Having 多次调用按 AND 叠加（以前是覆盖）：COUNT(*) > 1 AND COUNT(*) < 3 → 只剩 user 1
	type aggRow struct {
		UserID col.Col[int64] `db:"user_id"`
		N      col.Col[int64] `db:"n"`
	}
	var rows []aggRow
	err = fusion.From(Posts, h).
		GroupBy(Posts.Proto.UserID.GroupBy()).
		Select(Posts.Proto.UserID.As("user_id"), col.Count[rgPost]().As("n")).
		Having(col.CountGt(1)).
		Having(col.CountLt(3)).
		AllInto(ctx, &rows)
	if err != nil {
		t.Fatalf("grouped query: %v", err)
	}
	if len(rows) != 1 || rows[0].UserID.Get() != 1 || rows[0].N.Get() != 2 {
		t.Errorf("Having should AND both conditions; got %+v", rows)
	}
	// 带分组的 Count 与实际返回行数一致
	cnt, _ := fusion.From(Posts, h).GroupBy(Posts.Proto.UserID.GroupBy()).
		Having(col.CountGt(1)).Count(ctx)
	if cnt != int64(len(rows)) {
		t.Errorf("Count(%d) != len(rows)(%d)", cnt, len(rows))
	}
}

// --- INSERT 校验 / 批量按列集合分组 / 原子性 ---

func TestReg_InsertValidation(t *testing.T) {
	_, h := rgOpen(t)
	Tags := rgTagT
	ctx := context.Background()

	if _, err := fusion.Insert(Tags, h, nil).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "target is nil") {
		t.Errorf("nil target: got %v", err)
	}
	if _, err := fusion.Insert(Tags, h, &rgTag{}).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "no fields set") {
		t.Errorf("no fields set: got %v", err)
	}
	if _, err := fusion.InsertBatch(Tags, h, nil).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "no targets") {
		t.Errorf("empty batch: got %v", err)
	}
	if _, err := fusion.InsertBatch(Tags, h, []*rgTag{{}}).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "no fields set") {
		t.Errorf("batch row without fields: got %v", err)
	}
	a := &rgTag{}
	a.Code.Set("a")
	if _, err := fusion.InsertBatch(Tags, h, []*rgTag{a, nil}).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "is nil") {
		t.Errorf("nil element in batch: got %v", err)
	}

	// Upsert 配置校验：拼错的列名、缺动作、传了别的表的列，都在发 SQL 之前报出来
	b := &rgTag{}
	b.Code.Set("b")
	if _, err := fusion.Insert(Tags, h, b).OnConflict([]string{"code"}, []string{"nope_col"}).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "unknown column") {
		t.Errorf("unknown update column: got %v", err)
	}
	if _, err := fusion.Insert(Tags, h, b).OnConflictCols(Tags.Proto.Code).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "DoUpdate") {
		t.Errorf("OnConflictCols without action: got %v", err)
	}
	if _, err := fusion.Insert(Tags, h, b).DoUpdate(rgStockT.Proto.Sku).ExecRows(ctx); err == nil {
		t.Errorf("DoUpdate with a column of another table should fail (unknown column on rg_tags)")
	}
	// 手工 new 出来的实例上的字段没有列元数据：不能静默生成空列名
	if _, err := fusion.Insert(Tags, h, b).OnConflictCols((&rgTag{}).Code).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "column name is empty") {
		t.Errorf("column without metadata: got %v", err)
	}
	if n, _ := fusion.From(Tags, h).Count(ctx); n != 0 {
		t.Errorf("failed inserts must not write anything, found %d rows", n)
	}
}

func TestReg_BatchInsertGroupsByColumnSet(t *testing.T) {
	_, h := rgOpen(t)
	Users := rgUserT
	ctx := context.Background()

	// 两行的“已 Set 列集合”不同。以前取并集、缺的列填 NULL；现在按列集合分组，
	// 没设的列（code）由数据库默认值 'x' 填充。
	withCode := &rgUser{}
	withCode.Code.Set("custom")
	withCode.Name.Set("u1")
	plain := &rgUser{}
	plain.Name.Set("u2")
	// 顺序故意交错，验证分组后仍按输入顺序各自对应
	another := &rgUser{}
	another.Code.Set("custom2")
	another.Name.Set("u3")
	n, err := fusion.InsertBatch(Users, h, []*rgUser{withCode, plain, another}).ExecRows(ctx)
	if err != nil {
		t.Fatalf("batch insert: %v", err)
	}
	if n != 3 {
		t.Errorf("rows = %d, want 3", n)
	}
	// 主键回填正确：自增 id 按分组顺序分配（第一组 withCode=1、another=2，第二组 plain=3），
	// 每个对象拿到的都是自己那一行的 id（下面按 id 回读核对）。
	if withCode.ID.Get() == 0 || plain.ID.Get() == 0 || another.ID.Get() == 0 {
		t.Fatalf("ids not backfilled: %d, %d, %d", withCode.ID.Get(), plain.ID.Get(), another.ID.Get())
	}
	for _, u := range []*rgUser{withCode, plain, another} {
		got, err := fusion.From(Users, h).Where(Users.Proto.ID.Eq(u.ID.Get())).One(ctx)
		if err != nil {
			t.Fatalf("reload %d: %v", u.ID.Get(), err)
		}
		wantCode := "x"
		if u.Code.IsSet() {
			wantCode = u.Code.Get()
		}
		if got.Code.Get() != wantCode {
			t.Errorf("row %d: code = %q, want %q", u.ID.Get(), got.Code.Get(), wantCode)
		}
	}

	// 原子性：第二组违反唯一约束时，第一组也要回滚（以前是并成一条语句；现在拆成多条，不能只成功一半）
	Tags := rgTagT
	first := &rgTag{}
	first.Code.Set("dup")
	second := &rgTag{}
	second.Code.Set("dup")
	second.Name.Set("different column set")
	_, err = fusion.InsertBatch(Tags, h, []*rgTag{first, second}).ExecRows(ctx)
	if err == nil {
		t.Fatal("batch with a violating row should fail")
	}
	if cnt, _ := fusion.From(Tags, h).Count(ctx); cnt != 0 {
		t.Errorf("batch must be atomic: found %d rows after failure", cnt)
	}
}

// --- Upsert：类型化 API、DO NOTHING 的主键回填、ReturnAll ---

func TestReg_UpsertTypedAPI(t *testing.T) {
	_, h := rgOpen(t)
	Tags := rgTagT
	Counters := rgCounterT
	ctx := context.Background()

	rgExec(t, h, `INSERT INTO rg_tags (id, code) VALUES (1, 'b')`)

	// DO NOTHING：被冲突跳过的行不返回 RETURNING，主键必须保持零值、不能错配到别的行上
	rows := make([]*rgTag, 3)
	for k, code := range []string{"a", "b", "c"} {
		rows[k] = &rgTag{}
		rows[k].Code.Set(code)
	}
	n, err := fusion.InsertBatch(Tags, h, rows).
		OnConflictCols(Tags.Proto.Code).DoNothing().ExecRows(ctx)
	if err != nil {
		t.Fatalf("batch do nothing: %v", err)
	}
	if n != 2 {
		t.Errorf("affected = %d, want 2 (one skipped by conflict)", n)
	}
	// a → 新行 id 2；b → 已存在，跳过，id 保持 0；c → 新行 id 3
	if rows[0].ID.Get() != 2 || rows[1].ID.Get() != 0 || rows[2].ID.Get() != 3 {
		t.Errorf("ids after DO NOTHING batch: got %d, %d, %d; want 2, 0, 3",
			rows[0].ID.Get(), rows[1].ID.Get(), rows[2].ID.Get())
	}

	// DO UPDATE（覆盖）：每个输入行都返回一行，主键全部回填
	up := []*rgTag{{}, {}}
	up[0].Code.Set("b")
	up[0].Name.Set("renamed")
	up[1].Code.Set("d")
	up[1].Name.Set("new")
	n, err = fusion.InsertBatch(Tags, h, up).OnConflictCols(Tags.Proto.Code).DoUpdate(Tags.Proto.Name).ExecRows(ctx)
	if err != nil || n != 2 {
		t.Fatalf("batch do update: rows=%d err=%v", n, err)
	}
	if up[0].ID.Get() != 1 {
		t.Errorf("existing row's id should be backfilled, got %d", up[0].ID.Get())
	}
	got, _ := fusion.From(Tags, h).Where(Tags.Proto.Code.Eq("b")).One(ctx)
	if got.Name.Get() != "renamed" {
		t.Errorf("DoUpdate should overwrite name, got %q", got.Name.Get())
	}

	// DO UPDATE SET 表达式：计数器累加
	for want := 1; want <= 3; want++ {
		c := &rgCounter{}
		c.Code.Set("hits")
		c.N.Set(1)
		if _, err := fusion.Insert(Counters, h, c).
			OnConflictCols(Counters.Proto.Code).
			DoUpdateSet(builder.SetExprOf(Counters.Proto.N, expr.Add(expr.OwnCol(Counters.Proto.N), expr.ExcludedCol(Counters.Proto.N)))).
			ReturnAll(). // RETURNING 全列：累加后的 N 回填进对象（默认只回填主键）
			ExecRows(ctx); err != nil {
			t.Fatalf("counter upsert #%d: %v", want, err)
		}
		if c.N.Get() != want {
			t.Errorf("after upsert #%d: N = %d, want %d", want, c.N.Get(), want)
		}
		got, _ := fusion.From(Counters, h).Where(Counters.Proto.Code.Eq("hits")).One(ctx)
		if got.N.Get() != want {
			t.Errorf("db N after upsert #%d = %d, want %d", want, got.N.Get(), want)
		}
	}
}

func TestReg_ReturnAll(t *testing.T) {
	_, h := rgOpen(t)
	Users := rgUserT
	ctx := context.Background()

	// SQLite 走 RETURNING 全列；MySQL 没有 RETURNING、靠按主键回读，见 realdb_regression_test.go。
	u := &rgUser{}
	u.Name.Set("ra")
	if err := fusion.Insert(Users, h, u).ReturnAll().Exec(ctx); err != nil {
		t.Fatalf("insert returnall: %v", err)
	}
	if u.ID.Get() == 0 || u.Code.Get() != "x" || u.CreatedAt.Get().IsZero() {
		t.Errorf("ReturnAll should backfill generated/default columns: id=%d code=%q created=%v", u.ID.Get(), u.Code.Get(), u.CreatedAt.Get())
	}
	if u.Code.IsSet() || !u.Name.IsSet() {
		t.Errorf("ReturnAll must not change dirty flags")
	}
}

// --- 关联：逐层批量、软删除过滤、NULL 外键、类型化 PreloadRel ---

func TestReg_NestedPreloadOneQueryPerLevel(t *testing.T) {
	_, h := rgOpen(t)
	rgSeed(t, h)
	Users := rgUserT
	ctx := context.Background()
	sqls := rgSQLCapture(t)

	// 多放一些数据，让“每个父元素各查一遍”的 N+1 明显可见
	for i := 0; i < 20; i++ {
		rgExec(t, h, fmt.Sprintf(`INSERT INTO rg_users (id, name, age, dept_id) VALUES (%d, 'u%d', 1, 1)`, 100+i, i))
		rgExec(t, h, fmt.Sprintf(`INSERT INTO rg_posts (id, user_id, dept_id, title) VALUES (%d, %d, 1, 't')`, 1000+i, 100+i))
		rgExec(t, h, fmt.Sprintf(`INSERT INTO rg_comments (id, post_id, body) VALUES (%d, %d, 'b')`, 2000+i, 1000+i))
	}

	users, err := fusion.From(Users, h).OrderBy(Users.Proto.ID.Asc()).
		Preload("Posts.Comments").
		Preload("Dept.Posts").
		All(ctx)
	if err != nil {
		t.Fatalf("preload: %v", err)
	}
	// 主查询 + posts + comments + dept + dept.posts = 5 条，与用户数无关
	if got := len(*sqls); got != 5 {
		t.Errorf("queries executed = %d, want 5 (one IN batch per level, not per parent)", got)
		for _, q := range *sqls {
			t.Logf("  %s", q)
		}
	}

	// 正确性
	for i := range users {
		u := users[i]
		switch u.Name.Get() {
		case "alice":
			posts, _ := u.Posts.All()
			if len(posts) != 2 { // p4 已软删除，不出现在关联里
				t.Errorf("alice posts = %d, want 2", len(posts))
			}
			c1, _ := posts[0].Comments.All()
			c2, _ := posts[1].Comments.All()
			if len(c1) != 2 || len(c2) != 1 || c1[0].Body.Get() != "c1" || c2[0].Body.Get() != "c3" {
				t.Errorf("nested comments wrong: %d / %d", len(c1), len(c2))
			}
			dept, _ := u.Dept.Get()
			if dept == nil || dept.Name.Get() != "eng" {
				t.Fatalf("alice dept = %v", dept)
			}
			dp, _ := dept.Posts.All()
			if len(dp) != 22 { // d1 的可见 posts：p1 p2 + 下面补的 20 条（p4 已删，不计入）
				t.Errorf("eng dept posts = %d, want 2", len(dp))
			}
		case "carol":
			if posts, _ := u.Posts.All(); !u.Posts.Loaded() || len(posts) != 0 {
				t.Errorf("carol should have loaded-but-empty posts, loaded=%v len=%d", u.Posts.Loaded(), len(posts))
			}
			if !u.Dept.Loaded() || !u.Dept.IsNil() {
				t.Errorf("carol has NULL dept_id: Dept should be loaded and nil")
			}
		}
	}
}

func TestReg_PreloadRelTyped(t *testing.T) {
	_, h := rgOpen(t)
	rgSeed(t, h)
	Users := rgUserT
	ctx := context.Background()

	// 等价于 Preload("Posts.Comments")
	users, err := fusion.From(Users, h).
		PreloadRel(func(u *rgUser) any { return &u.Posts }, func(p *rgPost) any { return &p.Comments }).
		All(ctx)
	if err != nil {
		t.Fatalf("PreloadRel: %v", err)
	}
	alice := users[0]
	posts, _ := alice.Posts.All()
	if len(posts) != 2 || !posts[0].Comments.Loaded() {
		t.Errorf("PreloadRel should behave like Preload(\"Posts.Comments\")")
	}

	// 第一个回调不是查询模型上的字段：构造期记下，执行期返回错误（不是 panic）
	_, err = fusion.From(Users, h).PreloadRel(func(p *rgPost) any { return &p.Comments }).All(ctx)
	if err == nil || !strings.Contains(err.Error(), "PreloadRel") {
		t.Errorf("mismatched first picker: got %v", err)
	}
	// 路径类型不衔接：User → Dept → Comments（Comments 在 Post 上，不在 Dept 上）
	_, err = fusion.From(Users, h).
		PreloadRel(func(u *rgUser) any { return &u.Dept }, func(p *rgPost) any { return &p.Comments }).
		All(ctx)
	if err == nil || !strings.Contains(err.Error(), "PreloadRel") {
		t.Errorf("broken path: got %v", err)
	}
	// 回调不是 func(*T) any
	_, err = fusion.From(Users, h).PreloadRel(42).All(ctx)
	if err == nil || !strings.Contains(err.Error(), "PreloadRel") {
		t.Errorf("invalid picker: got %v", err)
	}
}

// --- 流式读取 / 查询副本 ---

func TestReg_Iterate(t *testing.T) {
	raw, h := rgOpen(t)
	rgSeed(t, h)
	Users := rgUserT
	raw.SetMaxOpenConns(1) // 迭代期间结果集占着唯一的连接：结束后必须归还，否则下一步就卡死
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var names []string
	err := fusion.From(Users, h).OrderBy(Users.Proto.ID.Asc()).Iterate(ctx, func(u rgUser) error {
		names = append(names, u.Name.Get())
		return nil
	})
	if err != nil {
		t.Fatalf("iterate: %v", err)
	}
	if strings.Join(names, ",") != "alice,bob,carol,dave" {
		t.Errorf("iterated %v", names)
	}

	seen := 0
	err = fusion.From(Users, h).Iterate(ctx, func(u rgUser) error {
		seen++
		if seen == 2 {
			return fusion.ErrStopIterate
		}
		return nil
	})
	if err != nil || seen != 2 {
		t.Errorf("ErrStopIterate should end early without error: seen=%d err=%v", seen, err)
	}
	seen = 0
	err = fusion.From(Users, h).Iterate(ctx, func(u rgUser) error {
		seen++
		if seen == 1 {
			return io.EOF
		}
		return nil
	})
	if err != nil || seen != 1 {
		t.Errorf("io.EOF should end early without error: seen=%d err=%v", seen, err)
	}
	myErr := errors.New("callback failed")
	err = fusion.From(Users, h).Iterate(ctx, func(u rgUser) error { return myErr })
	if !errors.Is(err, myErr) {
		t.Errorf("callback error should be returned as-is, got %v", err)
	}

	// Preload 与 Iterate 不能同时使用：以前静默忽略，关联停在“未加载”；现在明确报错，且一条语句都不发
	sqls := rgSQLCapture(t)
	called := false
	err = fusion.From(Users, h).Preload("Posts").Iterate(ctx, func(u rgUser) error { called = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "Preload") {
		t.Errorf("Iterate with Preload: got %v, want an error mentioning Preload", err)
	}
	if called || len(*sqls) != 0 {
		t.Errorf("Iterate with Preload must not run: callback called=%v, statements sent=%d", called, len(*sqls))
	}

	// 连接已归还：还能继续查询
	if n, err := fusion.From(Users, h).Count(ctx); err != nil || n != 4 {
		t.Errorf("query after Iterate: rows=%d err=%v", n, err)
	}
}

func TestReg_Clone(t *testing.T) {
	_, h := rgOpen(t)
	rgSeed(t, h)
	Users := rgUserT
	ctx := context.Background()

	base := fusion.From(Users, h).Where(Users.Proto.Age.Gte(20))
	adults := base.Clone().Where(Users.Proto.Name.Like("a%")).Limit(1)
	n, _ := adults.Count(ctx)
	if n != 1 {
		t.Errorf("clone count = %d, want 1", n)
	}
	// 原查询不受副本影响
	n, _ = base.Count(ctx)
	if n != 4 {
		t.Errorf("base count = %d, want 4 (clone must not leak into base)", n)
	}
}
