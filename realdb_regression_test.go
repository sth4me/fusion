//go:build postgres || mysql

// 实库回归测试：验证依赖真实驱动/数据库的行为。
//
// 两库共用的场景写一遍（realScenarios），在 PostgreSQL 与 MySQL 上各跑一遍；
// 只对某一库成立的路径（MySQL 的 LastInsertId/ON DUPLICATE KEY、PG 的 RETURNING/uuid 等）
// 各自写成 TestRealMySQL_* / TestRealPG_*。
//
// 环境来源见 docker_itest_test.go：显式 DSN 优先，否则一次性 Docker 容器（回环临时端口）。
package fusion_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sth4me/fusion"
	"github.com/sth4me/fusion/builder"
	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/meta"
	"github.com/sth4me/fusion/rel"
	"github.com/sth4me/fusion/relation"

	mysql "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

type realKind int

const (
	realPG realKind = iota
	realMySQL
)

func (k realKind) String() string {
	if k == realPG {
		return "PG"
	}
	return "MySQL"
}

// realEnv 一次实库场景的环境：连接、方言、按方言差异的 DDL 片段、测试表清理。
type realEnv struct {
	t      *testing.T
	kind   realKind
	db     *sql.DB
	w      fusion.DB
	d      dialect.Dialect
	eng    *fusion.Engine // 自带方言的 Engine：不依赖进程级的全局默认方言
	tables []string
}

func realOpen(t *testing.T, k realKind) *realEnv {
	t.Helper()
	var dsn, drv string
	var d dialect.Dialect
	if k == realPG {
		dsn = itestDSN(t, itestPG)
		drv = "pgx"
		d = dialect.PostgresDialect
	} else {
		dsn = itestDSN(t, itestMySQL)
		drv = "mysql"
		d = dialect.NewMySQL(false)
	}
	db, err := sql.Open(drv, dsn)
	if err != nil {
		t.Fatalf("open %s: %v", k, err)
	}
	if err := db.PingContext(context.Background()); err != nil {
		db.Close()
		t.Skipf("%s unreachable: %v", k, err)
	}
	e := &realEnv{t: t, kind: k, db: db, w: fusion.WrapDB(db), d: d}
	e.eng = fusion.New(db, fusion.WithDialect(d))
	t.Cleanup(func() {
		for _, tbl := range e.tables {
			db.Exec(e.drop(tbl))
		}
		db.Close()
	})
	realRegister()
	return e
}

// create 建测试表并登记，场景结束时自动清理。
func (e *realEnv) create(table, body string) {
	e.t.Helper()
	e.tables = append(e.tables, table)
	e.exec("CREATE TABLE " + table + " (" + body + ")")
}

// placeholders 生成本方言的占位符列表（PG 用 $N，MySQL 用 ?）。
func (e *realEnv) placeholders(n int) string {
	ph := make([]string, n)
	for i := range ph {
		if e.kind == realPG {
			ph[i] = "$" + strconv.Itoa(i+1)
		} else {
			ph[i] = "?"
		}
	}
	return strings.Join(ph, ", ")
}

// insert 用原生 SQL 插入一行（基线数据），按方言生成占位符。
func (e *realEnv) insert(table, cols string, args ...any) {
	e.t.Helper()
	e.exec("INSERT INTO "+table+" ("+cols+") VALUES ("+e.placeholders(len(args))+")", args...)
}

func (e *realEnv) drop(table string) string {
	if e.kind == realPG {
		return `DROP TABLE IF EXISTS ` + table + ` CASCADE`
	}
	return `DROP TABLE IF EXISTS ` + table
}

func (e *realEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(q, args...); err != nil {
		e.t.Fatalf("exec %q: %v", q, err)
	}
}

// scalar 读一个标量并转成字符串（用于比较 COUNT(*) / 普通列的值）。
func (e *realEnv) scalar(q string, args ...any) string {
	e.t.Helper()
	var v any
	if err := e.db.QueryRow(q, args...).Scan(&v); err != nil {
		e.t.Fatalf("query %q: %v", q, err)
	}
	switch x := v.(type) {
	case nil:
		return "<nil>"
	case []byte:
		return string(x)
	}
	return fmt.Sprint(v)
}

// idTy 自增主键列定义。
func (e *realEnv) idTy() string {
	if e.kind == realPG {
		return "BIGSERIAL PRIMARY KEY"
	}
	return "BIGINT AUTO_INCREMENT PRIMARY KEY"
}

// bytesTy 二进制列类型。
func (e *realEnv) bytesTy() string {
	if e.kind == realPG {
		return "BYTEA"
	}
	return "VARBINARY(255)"
}

// blobTy 大对象列类型（可存数百 KB）。
func (e *realEnv) blobTy() string {
	if e.kind == realPG {
		return "BYTEA"
	}
	return "LONGBLOB"
}

// nowDefault “当前时间”列默认值：MySQL 的 DATETIME(6) 要求默认值精度一致。
func (e *realEnv) nowDefault() string {
	if e.kind == realPG {
		return "CURRENT_TIMESTAMP"
	}
	return "CURRENT_TIMESTAMP(6)"
}

// timeTy 时间戳列类型。
func (e *realEnv) timeTy() string {
	if e.kind == realPG {
		return "TIMESTAMPTZ"
	}
	return "DATETIME(6)"
}

func (e *realEnv) ctx() context.Context { return context.Background() }

// realQueries 统计此后执行的 SQL 条数（钩子在查询的调用方 goroutine 里同步触发）。
func realQueries(t *testing.T) *int {
	t.Helper()
	n := 0
	un := fusion.AddQueryHook(func(context.Context, fusion.QueryInfo) error {
		n++
		return nil
	})
	t.Cleanup(un)
	return &n
}

// realScenarios 两库共用的场景。
var realScenarios = []struct {
	name string
	fn   func(e *realEnv)
}{
	{"BlobScanNotAliased", realBlobScanNotAliased},
	{"BatchReturningFollowsRowOrder", realBatchReturningFollowsRowOrder},
	{"BatchGroupsByColumnSet", realBatchGroupsByColumnSet},
	{"ReturnAllWithUpsert", realReturnAllWithUpsert},
	{"SoftDeletePreloadAndGuards", realSoftDeletePreloadAndGuards},
	{"SetExprAtomicDecrement", realSetExprAtomicDecrement},
	{"RawDBTransactionAware", realRawDBTransactionAware},
	{"TypedUpsertCounter", realTypedUpsertCounter},
	{"ScalarExpressions", realScalarExpressions},
}

func TestRealPG_Common(t *testing.T) {
	for _, s := range realScenarios {
		t.Run(s.name, func(t *testing.T) { s.fn(realOpen(t, realPG)) })
	}
}

func TestRealMySQL_Common(t *testing.T) {
	for _, s := range realScenarios {
		t.Run(s.name, func(t *testing.T) { s.fn(realOpen(t, realMySQL)) })
	}
}

// --- 模型与关联 ---

// RealBlob BLOB 列模型。
type RealBlob struct {
	ID   col.Col[int64]
	Data col.Col[[]byte]
	Note col.Col[string]
}

// RealOrdered 批量插入的行序验证。
type RealOrdered struct {
	ID   col.Col[int64]
	Code col.Col[string]
}

// RealGrouped 带 NOT NULL DEFAULT 列的模型（批量按列集合分组）。
type RealGrouped struct {
	ID     col.Col[int64]
	Name   col.Col[string]
	Status col.Col[string]
}

// RealRA ReturnAll 验证（显式主键 + 默认值列 + Upsert）。
type RealRA struct {
	ID        col.Col[int64]
	Code      col.Col[string]
	N         col.Col[int]
	UpdatedAt col.Col[time.Time]
}

// RealAuthor / RealBook / RealPage 软删除 + 嵌套预加载。
type RealAuthor struct {
	ID      col.Col[int64]
	Name    col.Col[string]
	Deleted col.SoftDelete
	Books   rel.RelMany[RealBook]
}

type RealBook struct {
	ID       col.Col[int64]
	AuthorID col.Col[int64]
	Title    col.Col[string]
	Deleted  col.SoftDelete
	Pages    rel.RelMany[RealPage]
}

type RealPage struct {
	ID     col.Col[int64]
	BookID col.Col[int64]
	Body   col.Col[string]
}

// RealStock 原子增减。
type RealStock struct {
	ID  col.Col[int64]
	Sku col.Col[string]
	Qty col.Col[int]
}

// RealComp 复合主键（MySQL：id 自增 + tenant）。
type RealComp struct {
	ID     col.Col[int64] `db:"pk"`
	Tenant col.Col[int64] `db:"pk"`
	Note   col.Col[string]
}

// RealUp MySQL：自增主键 + 唯一键，验证 Upsert 的主键回填与受影响行数口径。
type RealUp struct {
	ID    col.Col[int64]
	Email col.Col[string]
	Name  col.Col[string]
}

// RealRL MySQL：ReturnAll 的按主键回读（默认值列）。
type RealRL struct {
	ID        col.Col[int64]
	Name      col.Col[string]
	CreatedAt col.Col[time.Time]
}

// RealDN PG：DO NOTHING 批量。
type RealDN struct {
	ID   col.Col[int64]
	Code col.Col[string]
}

// RealUItem / RealUTag / RealUItemTag PG：uuid 主键的多对多。
type RealUItem struct {
	ID   col.Col[uuid.UUID]
	Name col.Col[string]
	Tags rel.RelMany[RealUTag]
}

type RealUTag struct {
	ID   col.Col[uuid.UUID]
	Name col.Col[string]
}

type RealUItemTag struct {
	ItemID col.Col[uuid.UUID]
	TagID  col.Col[uuid.UUID]
}

var (
	realOnce    sync.Once
	realOrdered *meta.Table[RealOrdered]
)

// realRegister 注册实库测试用到的模型与关联（全进程一次）。
func realRegister() {
	realOnce.Do(func() {
		fusion.Register[RealBlob]("real_blob")
		realOrdered = fusion.Register[RealOrdered]("real_ordered")
		fusion.Register[RealGrouped]("real_grouped")
		fusion.Register[RealRA]("real_ra")
		fusion.Register[RealAuthor]("real_authors")
		fusion.Register[RealBook]("real_books")
		fusion.Register[RealPage]("real_pages")
		fusion.Register[RealStock]("real_stock")
		fusion.Register[RealComp]("real_comp")
		fusion.Register[RealUp]("real_up")
		fusion.Register[RealRL]("real_rl")
		fusion.Register[RealDN]("real_dn")
		fusion.Register[RealUItem]("real_uitems")
		fusion.Register[RealUTag]("real_utags")
		fusion.Register[RealUItemTag]("real_uitem_tags")

		relation.HasMany(
			func(a *RealAuthor) any { return &a.Books },
			func(b *RealBook) any { return &b.AuthorID },
			func(a *RealAuthor) any { return &a.ID })
		relation.HasMany(
			func(b *RealBook) any { return &b.Pages },
			func(p *RealPage) any { return &p.BookID },
			func(b *RealBook) any { return &b.ID })
		relation.ManyToMany(
			func(i *RealUItem) any { return &i.Tags },
			func(j *RealUItemTag) any { return &j.ItemID },
			func(j *RealUItemTag) any { return &j.TagID },
			func(i *RealUItem) any { return &i.ID },
			func(t *RealUTag) any { return &t.ID })
	})
}

// --- 共用场景 ---

// realBlobScanNotAliased：驱动的 []byte 只保证到下一次 Next 之前有效，扫描多行时各行必须拿到自己的数据。
func realBlobScanNotAliased(e *realEnv) {
	e.create("real_blob", "id "+e.idTy()+", data "+e.blobTy()+", note VARCHAR(100)")
	// 小值 + 大值：大结果集会跨多次底层读取，驱动是否复用缓冲区与数据量有关。
	want := [][]byte{
		[]byte("row-1-blob-aaaa"),
		bytes.Repeat([]byte{2}, 64<<10),
		bytes.Repeat([]byte{3}, 100<<10),
		bytes.Repeat([]byte{4}, 7),
	}
	for _, b := range want {
		e.insert("real_blob", "data, note", b, "n")
	}

	// 基线：直接 rows.Scan 进 []byte
	type rawRow struct {
		id   int64
		data []byte
		note string
	}
	var raws []rawRow
	rows, err := e.db.Query("SELECT id, data, note FROM real_blob ORDER BY id")
	if err != nil {
		e.t.Fatal(err)
	}
	for rows.Next() {
		var r rawRow
		if err := rows.Scan(&r.id, &r.data, &r.note); err != nil {
			e.t.Fatal(err)
		}
		raws = append(raws, r)
	}
	rows.Close()
	for i, r := range raws {
		if !slices.Equal(r.data, want[i]) {
			e.t.Errorf("[baseline] raw rows.Scan row %d: got %d bytes %q, want %d bytes", i, len(r.data), head(r.data), len(want[i]))
		}
	}

	// fusion：From(T).All
	T := fusion.Register[RealBlob]("real_blob")
	got, err := e.eng.From(T).OrderBy(T.Proto.ID.Asc()).All(e.ctx())
	if err != nil {
		e.t.Fatalf("fusion All: %v", err)
	}
	if len(got) != len(want) {
		e.t.Fatalf("got %d rows, want %d", len(got), len(want))
	}
	for i, g := range got {
		if !slices.Equal(g.Data.Get(), want[i]) {
			e.t.Errorf("[fusion All] row %d: got %d bytes %q, want %d bytes", i, len(g.Data.Get()), head(g.Data.Get()), len(want[i]))
		}
	}

	// 经 fusion 写入（单条 / 批量 / 更新）：二进制必须原样落库。回归：以前 Col[[]byte] 写入时被当成 JSON
	// 序列化（json.Marshal([]byte) 是带引号的 base64 文本），库里存的是那串 ASCII，读回来对不上原始字节。
	one := &RealBlob{}
	one.Data.Set(want[0])
	one.Note.Set("fusion-single")
	if err := e.eng.Insert(T, one).Exec(e.ctx()); err != nil {
		e.t.Fatalf("fusion insert blob: %v", err)
	}
	batch := make([]*RealBlob, 0, 2)
	for _, b := range want[1:3] {
		r := &RealBlob{}
		r.Data.Set(b)
		r.Note.Set("fusion-batch")
		batch = append(batch, r)
	}
	if err := e.eng.InsertBatch(T, batch).Exec(e.ctx()); err != nil {
		e.t.Fatalf("fusion batch insert blob: %v", err)
	}
	one.Data.Set(want[3]) // 第 5 行从 want[0] 更新成 want[3]
	one.Note.Set("fusion-updated")
	if _, err := e.eng.Update(T, one).ExecRows(e.ctx()); err != nil {
		e.t.Fatalf("fusion update blob: %v", err)
	}
	// fusion 写入的 4 行（单条 → 已被更新、批量 2 行）接在原生 SQL 写入的 4 行之后
	wantAll := append(slices.Clone(want), want[3], want[1], want[2])
	all, err := e.eng.From(T).OrderBy(T.Proto.ID.Asc()).All(e.ctx())
	if err != nil {
		e.t.Fatalf("fusion All after writes: %v", err)
	}
	if len(all) != len(wantAll) {
		e.t.Fatalf("got %d rows, want %d", len(all), len(wantAll))
	}
	for i, g := range all {
		if !slices.Equal(g.Data.Get(), wantAll[i]) {
			e.t.Errorf("[fusion write → read] row %d: got %d bytes %q, want %d bytes", i+1, len(g.Data.Get()), head(g.Data.Get()), len(wantAll[i]))
		}
	}
	// 库里存的就是原始字节（不依赖 fusion 的读取路径）
	rows, err = e.db.Query("SELECT data FROM real_blob ORDER BY id")
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	for i := 0; rows.Next(); i++ {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			e.t.Fatal(err)
		}
		if i >= len(wantAll) || !slices.Equal(data, wantAll[i]) {
			e.t.Errorf("[raw] row %d in db: got %d bytes %q, want %d bytes", i+1, len(data), head(data), len(wantAll[min(i, len(wantAll)-1)]))
		}
	}
}

// realBatchReturningFollowsRowOrder：批量插入后每个对象拿到的主键必须是自己那一行的。
// PG 靠 RETURNING 的行序，MySQL 靠逐行插入的 LastInsertId。
func realBatchReturningFollowsRowOrder(e *realEnv) {
	e.create("real_ordered", "id "+e.idTy()+", code VARCHAR(32) NOT NULL")
	T := realOrdered
	const n = 60
	rows := make([]*RealOrdered, n)
	for i := range rows {
		rows[i] = &RealOrdered{}
		rows[i].Code.Set(fmt.Sprintf("c%03d", (i*37)%n)) // 37 与 60 互质：code 是输入下标的置换
	}
	if _, err := e.eng.InsertBatch(T, rows).ExecRows(e.ctx()); err != nil {
		e.t.Fatalf("batch insert: %v", err)
	}
	for k, r := range rows {
		if r.ID.Get() == 0 {
			e.t.Fatalf("row %d: id not backfilled", k)
		}
		got := e.scalar("SELECT code FROM real_ordered WHERE id = "+e.placeholders(1), r.ID.Get())
		if got != r.Code.Get() {
			e.t.Fatalf("row %d: id %d belongs to code %q, but the object holds code %q", k, r.ID.Get(), got, r.Code.Get())
		}
	}
}

// realBatchGroupsByColumnSet：各行 Set 的列不同也能批量插入，没 Set 的列由数据库默认值填充。
func realBatchGroupsByColumnSet(e *realEnv) {
	e.create("real_grouped", "id "+e.idTy()+", name VARCHAR(32) NOT NULL, status VARCHAR(16) NOT NULL DEFAULT 'new'")
	T := fusion.Register[RealGrouped]("real_grouped")
	rows := make([]*RealGrouped, 6)
	for i := range rows {
		rows[i] = &RealGrouped{}
		rows[i].Name.Set(fmt.Sprintf("g%d", i))
		if i%2 == 0 {
			rows[i].Status.Set("ready") // 奇数行不设 status
		}
	}
	n, err := e.eng.InsertBatch(T, rows).ExecRows(e.ctx())
	if err != nil {
		e.t.Fatalf("batch insert: %v", err)
	}
	if n != 6 {
		e.t.Errorf("affected = %d, want 6", n)
	}
	for i, r := range rows {
		want := "new"
		if i%2 == 0 {
			want = "ready"
		}
		if got := e.scalar("SELECT status FROM real_grouped WHERE id = "+e.placeholders(1), r.ID.Get()); got != want {
			e.t.Errorf("row %d: status = %q, want %q", i, got, want)
		}
	}
}

// realReturnAllWithUpsert：ReturnAll 把数据库里的整行回填进对象（PG 的 RETURNING 全列、
// MySQL 的按主键回读），Upsert 更新已有行时同样成立。
func realReturnAllWithUpsert(e *realEnv) {
	e.create("real_ra", "id BIGINT PRIMARY KEY, code VARCHAR(32) NOT NULL UNIQUE, n INT NOT NULL DEFAULT 0, updated_at "+
		e.timeTy()+" NOT NULL DEFAULT "+e.nowDefault())
	T := fusion.Register[RealRA]("real_ra")
	upsert := func(code string) (*RealRA, int64) {
		a := &RealRA{}
		a.ID.Set(7)
		a.Code.Set(code)
		n, err := e.eng.Insert(T, a).
			OnConflictCols(T.Proto.ID).
			DoUpdateSet(builder.SetExprOf(T.Proto.N, expr.Add(expr.OwnCol(T.Proto.N), expr.Literal(1)))).
			ReturnAll().
			ExecRows(e.ctx())
		if err != nil {
			e.t.Fatalf("upsert: %v", err)
		}
		return a, n
	}
	a, _ := upsert("k")
	if a.ID.Get() != 7 || a.N.Get() != 0 || a.UpdatedAt.Get().IsZero() {
		e.t.Errorf("first insert: id=%d n=%d updated_at=%v (default columns should be backfilled)", a.ID.Get(), a.N.Get(), a.UpdatedAt.Get())
	}
	if !a.Code.IsSet() || a.N.IsSet() || a.UpdatedAt.IsSet() {
		e.t.Errorf("ReturnAll must not change dirty flags")
	}
	a, _ = upsert("k")
	if a.N.Get() != 1 {
		e.t.Errorf("after conflict update: n = %d, want 1", a.N.Get())
	}
	a, n := upsert("k")
	if a.N.Get() != 2 {
		e.t.Errorf("after second conflict update: n = %d, want 2", a.N.Get())
	}
	if e.kind == realMySQL && n != 2 {
		e.t.Logf("note: MySQL reports %d for an updated row (expected 2 without clientFoundRows)", n)
	}
}

// realSoftDeletePreloadAndGuards：DELETE 护栏、软删除/物理删除、预加载过滤已删除行、嵌套预加载的查询次数。
func realSoftDeletePreloadAndGuards(e *realEnv) {
	e.create("real_authors", "id "+e.idTy()+", name VARCHAR(32) NOT NULL, deleted_at "+e.timeTy())
	e.create("real_books", "id "+e.idTy()+", author_id BIGINT NOT NULL, title VARCHAR(32) NOT NULL, deleted_at "+e.timeTy())
	e.create("real_pages", "id "+e.idTy()+", book_id BIGINT NOT NULL, body VARCHAR(32) NOT NULL")
	Authors := fusion.Register[RealAuthor]("real_authors")
	ctx := e.ctx()
	e.insert("real_authors", "name", "a1")
	e.insert("real_authors", "name", "a2")
	e.insert("real_authors", "name", "a3")
	e.insert("real_books", "author_id, title", 1, "b1")
	e.insert("real_books", "author_id, title, deleted_at", 1, "b2-deleted", time.Now())
	e.insert("real_books", "author_id, title", 2, "b3")
	e.insert("real_pages", "book_id, body", 1, "p1")
	e.insert("real_pages", "book_id, body", 1, "p2")
	e.insert("real_pages", "book_id, body", 3, "p3")

	// 护栏：不带条件的删除被拦截，一行不少
	if _, err := e.eng.Delete(Authors).ExecRows(ctx); !errors.Is(err, fusion.ErrMissingWhereClause) {
		e.t.Fatalf("delete without Where: got %v", err)
	}
	if got := e.scalar("SELECT COUNT(*) FROM real_authors"); got != "3" {
		e.t.Fatalf("authors after blocked delete = %s, want 3", got)
	}

	// 软删除
	if n, err := e.eng.Delete(Authors).Where(Authors.Proto.Name.Eq("a3")).ExpectAffected(1).ExecRows(ctx); err != nil || n != 1 {
		e.t.Fatalf("soft delete: rows=%d err=%v", n, err)
	}
	if got := e.scalar("SELECT COUNT(*) FROM real_authors"); got != "3" {
		e.t.Errorf("soft delete must keep the row, physical rows = %s", got)
	}
	if n, _ := e.eng.From(Authors).Count(ctx); n != 2 {
		e.t.Errorf("visible authors = %d, want 2", n)
	}

	// 嵌套预加载：查询次数 = 路径长度 + 1，与父元素个数无关；已软删除的子行被过滤
	q := realQueries(e.t)
	authors, err := e.eng.From(Authors).OrderBy(Authors.Proto.ID.Asc()).Preload("Books.Pages").All(ctx)
	if err != nil {
		e.t.Fatalf("preload: %v", err)
	}
	if got := *q; got != 3 {
		e.t.Errorf("queries = %d, want 3 (authors + books + pages)", got)
	}
	books, err := authors[0].Books.All()
	if err != nil || len(books) != 1 || books[0].Title.Get() != "b1" {
		e.t.Fatalf("a1 books = %v (err %v), want only b1", books, err)
	}
	pages, err := books[0].Pages.All()
	if err != nil || len(pages) != 2 {
		e.t.Errorf("b1 pages = %d (err %v), want 2", len(pages), err)
	}
	b3, err := authors[1].Books.All()
	if err != nil || len(b3) != 1 {
		e.t.Fatalf("a2 books = %d (err %v), want b3", len(b3), err)
	}
	p3, err := b3[0].Pages.All()
	if err != nil || len(p3) != 1 || p3[0].Body.Get() != "p3" {
		e.t.Errorf("a2 → b3 → p3 not loaded correctly: %v (err %v)", p3, err)
	}

	// 物理删除已软删除的行
	if n, err := e.eng.Delete(Authors).Where(Authors.Proto.Name.Eq("a3")).Unscoped().ExecRows(ctx); err != nil || n != 1 {
		e.t.Fatalf("hard delete: rows=%d err=%v", n, err)
	}
	if got := e.scalar("SELECT COUNT(*) FROM real_authors"); got != "2" {
		e.t.Errorf("physical rows after hard delete = %s, want 2", got)
	}
}

// realSetExprAtomicDecrement：SetExpr 的原子扣减 + ExpectAffected 防超卖。
func realSetExprAtomicDecrement(e *realEnv) {
	e.create("real_stock", "id "+e.idTy()+", sku VARCHAR(32) NOT NULL UNIQUE, qty INT NOT NULL")
	T := fusion.Register[RealStock]("real_stock")
	ctx := e.ctx()
	s := &RealStock{}
	s.Sku.Set("a")
	s.Qty.Set(10)
	if err := e.eng.Insert(T, s).Exec(ctx); err != nil {
		e.t.Fatalf("insert: %v", err)
	}
	dec := func(k int) (int64, error) {
		return e.eng.Update(T, &RealStock{}).
			Where(T.Proto.Sku.Eq("a")).Where(T.Proto.Qty.Gte(k)).
			SetExpr(T.Proto.Qty, expr.Sub(expr.OwnCol(T.Proto.Qty), expr.Literal(k))).
			ExpectAffected(1).ExecRows(ctx)
	}
	if n, err := dec(3); err != nil || n != 1 {
		e.t.Fatalf("decrement: rows=%d err=%v", n, err)
	}
	if got := e.scalar("SELECT qty FROM real_stock"); got != "7" {
		e.t.Fatalf("qty = %s, want 7", got)
	}
	// 只剩 7：扣 10 不满足条件 → 0 行 → 报冲突，库存不变
	if n, err := dec(10); !errors.Is(err, fusion.ErrExpectAffectedMismatch) || n != 0 {
		e.t.Errorf("insufficient stock: rows=%d err=%v, want ErrExpectAffectedMismatch", n, err)
	}
	if got := e.scalar("SELECT qty FROM real_stock"); got != "7" {
		e.t.Errorf("qty must be untouched after the conflict, got %s", got)
	}
}

// realRawDBTransactionAware：在 fusion.Tx 里传裸 *sql.DB，写入也走事务、随回调的错误回滚。
func realRawDBTransactionAware(e *realEnv) {
	e.create("real_stock", "id "+e.idTy()+", sku VARCHAR(32) NOT NULL UNIQUE, qty INT NOT NULL")
	T := fusion.Register[RealStock]("real_stock")
	ctx := e.ctx()
	boom := errors.New("boom")
	err := fusion.Tx(ctx, e.db, func(ctx context.Context) error {
		s := &RealStock{}
		s.Sku.Set("in-tx")
		s.Qty.Set(1)
		// 裸 *sql.DB + 全局入口：必须在事务里
		if err := fusion.InsertDialect(T, e.db, e.d, s).Exec(ctx); err != nil {
			return err
		}
		if n, err := fusion.FromDialect(T, e.db, e.d).Count(ctx); err != nil || n != 1 {
			return fmt.Errorf("in-tx count = %d, %v", n, err)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		e.t.Fatalf("Tx: got %v", err)
	}
	if got := e.scalar("SELECT COUNT(*) FROM real_stock"); got != "0" {
		e.t.Errorf("rolled-back write persisted: %s rows", got)
	}
}

// realTypedUpsertCounter：类型化 Upsert（字段描述符声明冲突目标与表达式赋值）。
func realTypedUpsertCounter(e *realEnv) {
	e.create("real_stock", "id "+e.idTy()+", sku VARCHAR(32) NOT NULL UNIQUE, qty INT NOT NULL")
	T := fusion.Register[RealStock]("real_stock")
	ctx := e.ctx()
	for want := 1; want <= 3; want++ {
		s := &RealStock{}
		s.Sku.Set("hits")
		s.Qty.Set(1)
		ins := e.eng.Insert(T, s).
			OnConflictCols(T.Proto.Sku).
			DoUpdateSet(builder.SetExprOf(T.Proto.Qty, expr.Add(expr.OwnCol(T.Proto.Qty), expr.ExcludedCol(T.Proto.Qty)))).
			ReturnAll() // PG 走 RETURNING 全列；MySQL 按主键回读（Upsert 的主键由 LAST_INSERT_ID 拿到）
		if _, err := ins.ExecRows(ctx); err != nil {
			e.t.Fatalf("upsert #%d: %v", want, err)
		}
		if s.ID.Get() == 0 {
			e.t.Errorf("after upsert #%d: the row's primary key should be on the object", want)
		}
		if s.Qty.Get() != want {
			e.t.Errorf("after upsert #%d: qty in object = %d, want %d", want, s.Qty.Get(), want)
		}
	}
	if got := e.scalar("SELECT qty FROM real_stock"); got != "3" {
		e.t.Errorf("qty in db = %s, want 3", got)
	}
}

// --- PostgreSQL 专属 ---

func TestRealPG_UpsertDoNothingBatch(t *testing.T) {
	e := realOpen(t, realPG)
	T := fusion.Register[RealDN]("real_dn")
	e.create("real_dn", "id "+e.idTy()+", code VARCHAR(32) NOT NULL UNIQUE")
	e.insert("real_dn", "code", "b") // id 1

	// 被冲突跳过的行不返回 RETURNING：它的主键必须保持零值，不能错配到别的行上
	rows := make([]*RealDN, 4)
	for i, code := range []string{"a", "b", "c", "b"} {
		rows[i] = &RealDN{}
		rows[i].Code.Set(code)
	}
	n, err := e.eng.InsertBatch(T, rows).OnConflictCols(T.Proto.Code).DoNothing().ExecRows(e.ctx())
	if err != nil {
		e.t.Fatalf("batch do nothing: %v", err)
	}
	if n != 2 {
		e.t.Errorf("affected = %d, want 2", n)
	}
	// 被跳过的两行主键保持 0；插入成功的两行各拿到自己的 id（PG 的序列会被失败的尝试消耗，数值不连续）
	if rows[1].ID.Get() != 0 || rows[3].ID.Get() != 0 {
		e.t.Errorf("skipped rows must keep a zero id, got %d, %d", rows[1].ID.Get(), rows[3].ID.Get())
	}
	for _, k := range []int{0, 2} {
		if rows[k].ID.Get() == 0 {
			e.t.Errorf("inserted row %d: id not backfilled", k)
			continue
		}
		if got := e.scalar("SELECT code FROM real_dn WHERE id = "+e.placeholders(1), rows[k].ID.Get()); got != rows[k].Code.Get() {
			e.t.Errorf("row %d: id %d belongs to code %q, object holds %q", k, rows[k].ID.Get(), got, rows[k].Code.Get())
		}
	}
	if got := e.scalar("SELECT COUNT(*) FROM real_dn"); got != "3" {
		e.t.Errorf("rows = %s, want 3", got)
	}

	// 单条：冲突跳过不算错误，主键保持零值
	skip := &RealDN{}
	skip.Code.Set("a")
	if n, err := e.eng.Insert(T, skip).DoNothing().ExecRows(e.ctx()); err != nil || n != 0 || skip.ID.Get() != 0 {
		e.t.Errorf("single do-nothing on conflict: rows=%d err=%v id=%d", n, err, skip.ID.Get())
	}
}

// TestRealPG_UuidManyToMany：uuid 主键的多对多预加载。连接表的两列以驱动原生类型扫出来
// （不是经 Col 转换过的），归一化后必须与父/子两侧的键对得上。
func TestRealPG_UuidManyToMany(t *testing.T) {
	e := realOpen(t, realPG)
	Items := fusion.Register[RealUItem]("real_uitems")
	e.create("real_uitems", "id UUID PRIMARY KEY, name VARCHAR(32) NOT NULL")
	e.create("real_utags", "id UUID PRIMARY KEY, name VARCHAR(32) NOT NULL")
	e.create("real_uitem_tags", "item_id UUID NOT NULL, tag_id UUID NOT NULL")

	tagIDs := []uuid.UUID{uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())}
	for i, id := range tagIDs {
		e.insert("real_utags", "id, name", id, fmt.Sprintf("t%d", i))
	}
	items := make([]*RealUItem, 3)
	for i := range items {
		items[i] = &RealUItem{}
		items[i].ID.Set(uuid.Must(uuid.NewV7()))
		items[i].Name.Set(fmt.Sprintf("i%d", i))
		if err := e.eng.Insert(Items, items[i]).Exec(e.ctx()); err != nil {
			e.t.Fatalf("insert item: %v", err)
		}
	}
	e.insert("real_uitem_tags", "item_id, tag_id", items[0].ID.Get(), tagIDs[0])
	e.insert("real_uitem_tags", "item_id, tag_id", items[0].ID.Get(), tagIDs[1])
	e.insert("real_uitem_tags", "item_id, tag_id", items[2].ID.Get(), tagIDs[2])

	q := realQueries(t)
	got, err := e.eng.From(Items).OrderBy(Items.Proto.Name.Asc()).Preload("Tags").All(e.ctx())
	if err != nil {
		e.t.Fatalf("preload m2m: %v", err)
	}
	if n := *q; n != 3 {
		e.t.Errorf("queries = %d, want 3 (items + join map + tags)", n)
	}
	want := []string{"t0,t1", "", "t2"}
	for i, it := range got {
		var names []string
		tags, err := it.Tags.All()
		if err != nil {
			e.t.Fatalf("item %d tags not loaded: %v", i, err)
		}
		for _, tg := range tags {
			names = append(names, tg.Name.Get())
		}
		if strings.Join(names, ",") != want[i] {
			e.t.Errorf("item %s: tags = %v, want %q", it.Name.Get(), names, want[i])
		}
	}
}

// --- MySQL 专属 ---

func TestRealMySQL_CompositePKLastInsertID(t *testing.T) {
	e := realOpen(t, realMySQL)
	T := fusion.Register[RealComp]("real_comp")
	// InnoDB 要求自增列是某个索引的首列：这里让它做复合主键的首列
	e.create("real_comp", "id BIGINT AUTO_INCREMENT, tenant BIGINT NOT NULL, note VARCHAR(32), PRIMARY KEY (id, tenant)")

	m := &RealComp{}
	m.Tenant.Set(7)
	m.Note.Set("first")
	if err := e.eng.Insert(T, m).Exec(e.ctx()); err != nil {
		e.t.Fatalf("insert: %v", err)
	}
	// 只回填没提供的 id；调用方给的 tenant 不能被自增 id 覆盖
	if m.ID.Get() != 1 || m.Tenant.Get() != 7 {
		e.t.Errorf("after insert: id=%d tenant=%d, want 1 / 7", m.ID.Get(), m.Tenant.Get())
	}
	if got := e.scalar("SELECT tenant FROM real_comp"); got != "7" {
		e.t.Errorf("tenant in db = %s, want 7", got)
	}

	m2 := &RealComp{}
	m2.Tenant.Set(9)
	m2.Note.Set("second")
	if err := e.eng.Insert(T, m2).Exec(e.ctx()); err != nil {
		e.t.Fatalf("insert: %v", err)
	}
	if m2.ID.Get() != 2 || m2.Tenant.Get() != 9 {
		e.t.Errorf("after second insert: id=%d tenant=%d, want 2 / 9", m2.ID.Get(), m2.Tenant.Get())
	}
}

// TestRealMySQL_UpsertBackfillsRealPK：没提供自增主键的 Upsert 在 ON DUPLICATE KEY UPDATE 里带上
// `id` = LAST_INSERT_ID(`id`)，无论新插入、更新了已有行还是值未变化，对象上拿到的都是这一行的真实主键。
// 以前只有新插入时回填，更新已有行时主键保持 0。
func TestRealMySQL_UpsertBackfillsRealPK(t *testing.T) {
	e := realOpen(t, realMySQL)
	T := fusion.Register[RealUp]("real_up")
	e.create("real_up", "id "+e.idTy()+", email VARCHAR(64) NOT NULL UNIQUE, name VARCHAR(32) NOT NULL")
	ctx := e.ctx()

	upsert := func(email, name string) (*RealUp, int64) {
		u := &RealUp{}
		u.Email.Set(email)
		u.Name.Set(name)
		n, err := e.eng.Insert(T, u).
			OnConflictCols(T.Proto.Email).DoUpdate(T.Proto.Name).ExecRows(ctx)
		if err != nil {
			e.t.Fatalf("upsert %s: %v", email, err)
		}
		return u, n
	}
	emailOf := func(id int64) string {
		return e.scalar("SELECT email FROM real_up WHERE id = " + strconv.FormatInt(id, 10))
	}

	first, n := upsert("a@x", "alice")
	if n != 1 || first.ID.Get() != 1 {
		e.t.Fatalf("insert: rows=%d id=%d, want 1 / 1", n, first.ID.Get())
	}
	// 冲突 → 更新已有行：回填的是这一行的主键，不是“下一个自增值”，也不再是 0
	updated, n := upsert("a@x", "alicia")
	if n != 2 || updated.ID.Get() != 1 {
		e.t.Errorf("updated: rows=%d id=%d, want 2 / 1", n, updated.ID.Get())
	}
	if got := emailOf(updated.ID.Get()); got != "a@x" {
		e.t.Errorf("the id on the object points at email %q, want a@x", got)
	}
	if got := e.scalar("SELECT name FROM real_up WHERE id = 1"); got != "alicia" {
		e.t.Errorf("row not updated: name = %q", got)
	}
	// 值未变化（MySQL 报 0 行）：同样拿到真实主键
	same, n := upsert("a@x", "alicia")
	if n != 0 || same.ID.Get() != 1 {
		e.t.Errorf("unchanged: rows=%d id=%d, want 0 / 1", n, same.ID.Get())
	}
	// 对象带着真实主键，可以接着按主键更新（Engine 自带方言；裸 *sql.DB 走的是全局默认方言）
	updated.Name.Set("alicia2")
	if _, err := e.eng.Update(T, updated).ExecRows(ctx); err != nil {
		e.t.Fatalf("update by the backfilled pk: %v", err)
	}
	if got := e.scalar("SELECT name FROM real_up WHERE id = 1"); got != "alicia2" {
		e.t.Errorf("update by the backfilled pk hit another row: name = %q", got)
	}

	// 批量（MySQL 逐行执行）：其中一行是更新、两行是新插入，各自拿到各自的主键
	batch := make([]*RealUp, 0, 3)
	for _, x := range [][2]string{{"b@x", "bob"}, {"a@x", "alicia3"}, {"c@x", "carol"}} {
		u := &RealUp{}
		u.Email.Set(x[0])
		u.Name.Set(x[1])
		batch = append(batch, u)
	}
	if _, err := e.eng.InsertBatch(T, batch).
		OnConflictCols(T.Proto.Email).DoUpdate(T.Proto.Name).ExecRows(ctx); err != nil {
		e.t.Fatalf("batch upsert: %v", err)
	}
	for k, u := range batch {
		if u.ID.Get() == 0 {
			e.t.Errorf("batch row %d: pk not backfilled", k)
			continue
		}
		if got := emailOf(u.ID.Get()); got != u.Email.Get() {
			e.t.Errorf("batch row %d: id %d belongs to email %q, but the object holds %q", k, u.ID.Get(), got, u.Email.Get())
		}
	}

	// ReturnAll + 未提供主键的 Upsert：主键可靠之后可以按主键回读（以前构造期直接拒绝）
	RL := fusion.Register[RealRL]("real_rl")
	e.create("real_rl", "id "+e.idTy()+", name VARCHAR(32) NOT NULL UNIQUE, created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)")
	ra := &RealRL{}
	ra.Name.Set("ra-upsert")
	if _, err := e.eng.Insert(RL, ra).OnConflictCols(RL.Proto.Name).DoUpdate(RL.Proto.Name).
		ReturnAll().ExecRows(ctx); err != nil {
		e.t.Fatalf("upsert + ReturnAll without pk: %v", err)
	}
	if ra.ID.Get() == 0 || ra.CreatedAt.Get().IsZero() {
		e.t.Errorf("upsert + ReturnAll: id=%d created_at=%v (not backfilled)", ra.ID.Get(), ra.CreatedAt.Get())
	}
	again := &RealRL{}
	again.Name.Set("ra-upsert")
	if _, err := e.eng.Insert(RL, again).OnConflictCols(RL.Proto.Name).DoUpdate(RL.Proto.Name).
		ReturnAll().ExecRows(ctx); err != nil {
		e.t.Fatalf("upsert + ReturnAll on an existing row: %v", err)
	}
	if again.ID.Get() != ra.ID.Get() || again.CreatedAt.Get().IsZero() {
		e.t.Errorf("upsert + ReturnAll on an existing row: id=%d (want %d) created_at=%v",
			again.ID.Get(), ra.ID.Get(), again.CreatedAt.Get())
	}
}

// TestRealMySQL_ClientFoundRows：MySQL 默认把“实际变化的行数”报成受影响行数——把相同的值再写一遍
// 是 0 行，ExpectAffected(1) 会误判成并发冲突；DSN 加 clientFoundRows=true 后按“匹配到的行数”计，
// 与 PG/SQLite 一致（README 里的建议）。这里对着真库验证这条建议成立，并确认这个开关会让
// “值未变化的 Upsert”也报 1 行、但不影响主键回填。
func TestRealMySQL_ClientFoundRows(t *testing.T) {
	e := realOpen(t, realMySQL) // 默认 DSN：按 changed rows 计
	T := fusion.Register[RealUp]("real_up")
	e.create("real_up", "id "+e.idTy()+", email VARCHAR(64) NOT NULL UNIQUE, name VARCHAR(32) NOT NULL")
	ctx := e.ctx()

	// 文档建议的 DSN。从同一个 DSN 派生并显式打开开关：无论环境变量里的 DSN 怎么配，两种口径都是确定的。
	cfg, err := mysql.ParseDSN(itestDSN(t, itestMySQL))
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ClientFoundRows = true
	found, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("open with clientFoundRows: %v", err)
	}
	t.Cleanup(func() { found.Close() })

	// UPDATE 写入与库里相同的值
	noop := func(eng *fusion.Engine) (int64, error) {
		u := &RealUp{}
		u.ID.Set(1)
		u.Email.Set("a@x")
		u.Name.Set("alice")
		return eng.Update(T, u).ExpectAffected(1).ExecRows(ctx)
	}
	e.insert("real_up", "email, name", "a@x", "alice")
	if n, err := noop(e.eng); !errors.Is(err, fusion.ErrExpectAffectedMismatch) || n != 0 {
		e.t.Errorf("default dsn: rows=%d err=%v, want 0 / ErrExpectAffectedMismatch", n, err)
	}
	if n, err := noop(fusion.New(found, fusion.WithDialect(e.d))); err != nil || n != 1 {
		e.t.Errorf("clientFoundRows=true: rows=%d err=%v, want 1 / nil", n, err)
	}

	// Upsert 的三种结果：主键回填与开关无关；受影响行数只有“值未变化”不同
	for name, tc := range map[string]struct {
		eng           *fusion.Engine
		email         string
		unchangedRows string
	}{
		"default":         {eng: e.eng, email: "d@x", unchangedRows: "0"},
		"clientFoundRows": {eng: fusion.New(found, fusion.WithDialect(e.d)), email: "f@x", unchangedRows: "1"},
	} {
		upsert := func(nm string) (*RealUp, string) {
			u := &RealUp{}
			u.Email.Set(tc.email)
			u.Name.Set(nm)
			n, err := tc.eng.Insert(T, u).OnConflictCols(T.Proto.Email).DoUpdate(T.Proto.Name).ExecRows(ctx)
			if err != nil {
				e.t.Fatalf("%s: upsert: %v", name, err)
			}
			return u, strconv.FormatInt(n, 10)
		}
		inserted, rows := upsert("alice")
		realID := e.scalar("SELECT id FROM real_up WHERE email = '" + tc.email + "'")
		check := func(step string, u *RealUp, gotRows, wantRows string) {
			e.t.Helper()
			if gotRows != wantRows {
				e.t.Errorf("%s: %s: affected rows = %s, want %s", name, step, gotRows, wantRows)
			}
			if strconv.FormatInt(u.ID.Get(), 10) != realID {
				e.t.Errorf("%s: %s: id on the object = %d, want the row's real id %s", name, step, u.ID.Get(), realID)
			}
		}
		check("inserted", inserted, rows, "1")
		changed, rows := upsert("alicia")
		check("updated", changed, rows, "2")
		same, rows := upsert("alicia")
		check("unchanged", same, rows, tc.unchangedRows)
		if got := e.scalar("SELECT COUNT(*) FROM real_up WHERE email = '" + tc.email + "'"); got != "1" {
			e.t.Errorf("%s: rows with this email = %s, want 1", name, got)
		}
	}
}

// TestRealMySQL_ReturnAllReload：MySQL 没有 RETURNING，ReturnAll 在插入后按主键回读整行。
func TestRealMySQL_ReturnAllReload(t *testing.T) {
	e := realOpen(t, realMySQL)
	T := fusion.Register[RealRL]("real_rl")
	e.create("real_rl", "id "+e.idTy()+", name VARCHAR(32), created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)")

	r := &RealRL{}
	r.Name.Set("ra")
	if err := e.eng.Insert(T, r).ReturnAll().Exec(e.ctx()); err != nil {
		e.t.Fatalf("insert: %v", err)
	}
	if r.ID.Get() != 1 {
		e.t.Errorf("id = %d, want 1", r.ID.Get())
	}
	if r.CreatedAt.Get().IsZero() {
		t.Error("CreatedAt default should be backfilled by the reload")
	}
	if r.CreatedAt.IsSet() || !r.Name.IsSet() {
		t.Error("ReturnAll must not change dirty flags")
	}
	// 批量 + ReturnAll：逐行回读，每行拿到自己的时间
	batch := make([]*RealRL, 3)
	for i := range batch {
		batch[i] = &RealRL{}
		batch[i].Name.Set(fmt.Sprintf("b%d", i))
	}
	if _, err := e.eng.InsertBatch(T, batch).ReturnAll().ExecRows(e.ctx()); err != nil {
		e.t.Fatalf("batch insert: %v", err)
	}
	for i, b := range batch {
		if b.ID.Get() == 0 || b.CreatedAt.Get().IsZero() {
			e.t.Errorf("batch row %d: id=%d created_at=%v (not backfilled)", i, b.ID.Get(), b.CreatedAt.Get())
		}
	}
}

// head 返回字节切片的开头一小段，用于错误信息。
func head(b []byte) []byte {
	if len(b) > 24 {
		return b[:24]
	}
	return b
}
