package fusion_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sth4me/fusion"
	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/meta"
	"github.com/sth4me/fusion/rel"
	"github.com/sth4me/fusion/relation"
)

// 本文件覆盖“执行器层”的行为：事务感知、跨库事务、句柄方言、Engine 日志，
// 以及 schema 比对的可空性选项和多对多预加载。

func TestReg_RawDBIsTransactionAware(t *testing.T) {
	raw, h := rgOpen(t)
	Users := rgUserT
	ctx := context.Background()

	boom := errors.New("boom")
	err := fusion.Tx(ctx, raw, func(ctx context.Context) error {
		// 关键：这里传的是裸 *sql.DB，不是 fusion.Open/WrapDB 的句柄。
		var u rgUser
		u.Name.Set("tx-user")
		if err := fusion.Insert(Users, raw, &u).Exec(ctx); err != nil {
			return err
		}
		if _, err := fusion.Exec(ctx, raw, `INSERT INTO rg_users (id, name) VALUES (500, 'raw-in-tx')`); err != nil {
			return err
		}
		// 事务内可见（走的是事务连接）
		if n, err := fusion.From(Users, raw).Where(Users.Proto.Name.Eq("tx-user")).Count(ctx); err != nil || n != 1 {
			return fmt.Errorf("in-tx count = %d, %v", n, err)
		}
		if fusion.TxRunner(ctx) == nil {
			return errors.New("TxRunner should return the transaction inside Tx")
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Tx should return the callback error, got %v", err)
	}
	// 回滚：两条写入都没有落库（以前裸 *sql.DB 的写入会落到事务之外，提交成功）
	if n, _ := fusion.From(Users, h).Where(Users.Proto.Name.In([]string{"tx-user", "raw-in-tx"})).Count(ctx); n != 0 {
		t.Errorf("writes inside a rolled-back Tx must not persist, found %d", n)
	}

	// 正常提交
	if err := fusion.Tx(ctx, raw, func(ctx context.Context) error {
		var u rgUser
		u.Name.Set("committed")
		return fusion.Insert(Users, raw, &u).Exec(ctx)
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if n, _ := fusion.From(Users, h).Where(Users.Proto.Name.Eq("committed")).Count(ctx); n != 1 {
		t.Errorf("committed write not found (rows=%d)", n)
	}
	if fusion.TxRunner(context.Background()) != nil {
		t.Error("TxRunner outside a transaction should be nil")
	}
}

func TestReg_TxCrossDatabase(t *testing.T) {
	rawA, hA := rgOpen(t)
	rawB, hB := rgOpen(t)
	Users := rgUserT
	ctx := context.Background()

	err := fusion.Tx(ctx, rawA, func(ctx context.Context) error {
		// 在 A 库的事务里用 B 库的句柄写：语句不该被发到 A 的事务连接上（那会写进另一个库）。
		var u rgUser
		u.Name.Set("wrong-db")
		return fusion.Insert(Users, rawB, &u).Exec(ctx)
	})
	if !errors.Is(err, fusion.ErrTxCrossDatabase) {
		t.Fatalf("cross-database write: got %v, want ErrTxCrossDatabase", err)
	}
	for name, h := range map[string]fusion.DB{"A": hA, "B": hB} {
		if n, _ := fusion.From(Users, h).Where(Users.Proto.Name.Eq("wrong-db")).Count(ctx); n != 0 {
			t.Errorf("database %s: found the rejected row", name)
		}
	}
}

func TestReg_NestedBatchInsideTxUsesSavepoint(t *testing.T) {
	raw, h := rgOpen(t)
	Tags := rgTagT
	ctx := context.Background()

	ok := &rgTag{}
	ok.Code.Set("outer")
	err := fusion.Tx(ctx, raw, func(ctx context.Context) error {
		if err := fusion.Insert(Tags, raw, ok).Exec(ctx); err != nil {
			return err
		}
		// 批量需要多条语句 → 在已有事务里开 SAVEPOINT；失败只回滚这批，外层继续
		dup1 := &rgTag{}
		dup1.Code.Set("dup")
		dup2 := &rgTag{}
		dup2.Code.Set("dup")
		dup2.Name.Set("x")
		if _, err := fusion.InsertBatch(Tags, raw, []*rgTag{dup1, dup2}).ExecRows(ctx); err == nil {
			return errors.New("batch should fail on the unique violation")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("tx: %v", err)
	}
	// 外层的插入提交了；失败的批次没有残留
	if n, _ := fusion.From(Tags, h).Where(Tags.Proto.Code.Eq("outer")).Count(ctx); n != 1 {
		t.Errorf("outer insert should be committed, found %d", n)
	}
	if n, _ := fusion.From(Tags, h).Where(Tags.Proto.Code.Eq("dup")).Count(ctx); n != 0 {
		t.Errorf("failed batch must not leave rows, found %d", n)
	}
}

func TestReg_OpenHandleCarriesDialect(t *testing.T) {
	_, h := rgOpen(t)
	Users := rgUserT
	sqls := rgSQLCapture(t)

	prev := fusion.DefaultDialect()
	fusion.SetDefaultDialect(dialect.PostgresDialect) // 模拟“之后又 Open 了另一个库”
	defer fusion.SetDefaultDialect(prev)

	if _, err := fusion.From(Users, h).Where(Users.Proto.Name.Eq("alice")).All(context.Background()); err != nil {
		t.Fatalf("query with the Open handle: %v", err)
	}
	// 句柄自带 SQLite 方言：占位符仍是 ?，不受全局默认方言被改影响
	if len(*sqls) == 0 || !strings.Contains((*sqls)[0], `WHERE "name" = ?`) {
		t.Errorf("handle should keep its own dialect, got %v", *sqls)
	}
}

func TestReg_EngineLoggerWithoutCtx(t *testing.T) {
	raw, h := rgOpen(t)
	rgSeed(t, h)
	Users := rgUserT
	ctx := context.Background()

	var buf bytes.Buffer
	eng := fusion.New(raw,
		fusion.WithDialect(dialect.SQLiteDialect),
		fusion.WithLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		fusion.WithSlowThreshold(time.Hour),
	)
	// 不调 engine.Ctx：Engine 的日志配置跟着执行器走
	if _, err := eng.From(Users).All(ctx); err != nil {
		t.Fatalf("engine query: %v", err)
	}
	// slog 的 TextHandler 会把 SQL 里的双引号转义，所以只断言不涉及引号的片段
	if !strings.Contains(buf.String(), "msg=query") || !strings.Contains(buf.String(), "rg_users") {
		t.Errorf("Engine logger should receive the query without engine.Ctx, got: %s", buf.String())
	}

	// Preload 的子查询、批量写入也走 Engine 的 logger
	buf.Reset()
	if _, err := eng.From(Users).Preload("Posts.Comments").All(ctx); err != nil {
		t.Fatalf("preload: %v", err)
	}
	if got := strings.Count(buf.String(), "msg=query"); got != 3 {
		t.Errorf("main + posts + comments should log 3 queries to the Engine logger, got %d:\n%s", got, buf.String())
	}
	if err := eng.InsertBatch(rgTagT, []*rgTag{func() *rgTag { x := &rgTag{}; x.Code.Set("e1"); return x }()}).Exec(ctx); err != nil {
		t.Fatalf("engine insert: %v", err)
	}
	if !strings.Contains(buf.String(), "op=INSERT") {
		t.Errorf("Engine insert should be logged by the Engine logger, got: %s", buf.String())
	}

	// Engine 的事务同样生效
	buf.Reset()
	if err := eng.Tx(ctx, func(c context.Context) error {
		_, err := eng.From(Users).Where(Users.Proto.ID.Eq(1)).One(c)
		return err
	}); err != nil {
		t.Fatalf("engine tx: %v", err)
	}
	if !strings.Contains(buf.String(), "msg=query") {
		t.Errorf("query inside Engine.Tx should use the Engine logger, got: %s", buf.String())
	}
}

func TestReg_NilDB(t *testing.T) {
	_, h := rgOpen(t) // 模型在这里注册（rgUserT 等变量随之赋值）；测试可能以任意顺序运行
	Users := rgUserT
	ctx := context.Background()

	// nil 的 fusion.DB 接口值：以前是空指针 panic，现在是明确的错误
	if _, err := fusion.From(Users, nil).All(ctx); !errors.Is(err, fusion.ErrNilDB) {
		t.Errorf("From(nil).All: got %v, want ErrNilDB", err)
	}
	if _, err := fusion.From(Users, nil).Count(ctx); !errors.Is(err, fusion.ErrNilDB) {
		t.Errorf("From(nil).Count: got %v, want ErrNilDB", err)
	}
	u := &rgUser{}
	u.Name.Set("nodb")
	if err := fusion.Insert(Users, nil, u).Exec(ctx); !errors.Is(err, fusion.ErrNilDB) {
		t.Errorf("Insert(nil): got %v, want ErrNilDB", err)
	}
	var typedNil *sql.DB // 类型非空、值为 nil 的接口
	if _, err := fusion.From(Users, typedNil).All(ctx); err == nil {
		t.Error("typed-nil *sql.DB should fail instead of panicking")
	}

	// Register 之前 Table 变量是 nil（启动时忘了 model.RegisterAll）：在构造处就给出指明原因的 panic，
	// 而不是执行时在很深的地方空指针 panic。
	var unregistered *meta.Table[rgUser]
	for name, build := range map[string]func(){
		"From":        func() { fusion.From(unregistered, h) },
		"Insert":      func() { fusion.Insert(unregistered, h, &rgUser{}) },
		"InsertBatch": func() { fusion.InsertBatch(unregistered, h, nil) },
		"Update":      func() { fusion.Update(unregistered, h, &rgUser{}) },
		"Delete":      func() { fusion.Delete(unregistered, h) },
		"DeleteByID":  func() { fusion.DeleteByID(unregistered, h, int64(1)) },
	} {
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Errorf("%s(nil table) should panic", name)
				} else if msg, _ := r.(string); !strings.Contains(msg, "model.RegisterAll") {
					t.Errorf("%s(nil table) panic should explain the cause, got %v", name, r)
				}
			}()
			build()
		}()
	}
}

func TestReg_AllIntoUnregisteredProjection(t *testing.T) {
	_, h := rgOpen(t)
	rgSeed(t, h)
	Users := rgUserT
	ctx := context.Background()

	// 投影结构体没有 Register：以前报 “projection type not registered”，现在按结构体现场分析
	type deptAgg struct {
		DeptID col.Col[*int64] `db:"dept_id"`
		Total  col.Col[int64]  `db:"total"`
		Label  string          `db:"label"` // 普通 Go 字段也能直接接收
	}
	var rows []deptAgg
	err := fusion.From(Users, h).
		Select(Users.Proto.DeptID.As("dept_id"), col.Count[rgUser]().As("total"), col.Max(Users.Proto.Name).As("label")).
		GroupBy(Users.Proto.DeptID.GroupBy()).
		AllInto(ctx, &rows)
	if err != nil {
		t.Fatalf("AllInto: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("groups = %d, want 3 (dept 1, dept 2, NULL)", len(rows))
	}
	for _, r := range rows {
		if r.DeptID.Get() != nil && *r.DeptID.Get() == 1 && (r.Total.Get() != 2 || r.Label != "dave") {
			t.Errorf("dept 1: total=%d label=%q, want 2 / dave", r.Total.Get(), r.Label)
		}
	}
	// out 不是 *[]V：明确报错而不是 panic
	if err := fusion.From(Users, h).AllInto(ctx, rows); err == nil {
		t.Error("AllInto with a non-pointer should fail")
	}
}

// --- schema 比对：可空性选项 ---

type rgNote struct {
	ID   col.Col[int64]
	Note col.Col[string] // 库列允许 NULL，模型却不是指针 → 有损
}

type rgNotePtr struct {
	ID   col.Col[int64]
	Note col.Col[*string]
}

func TestReg_BindNullableOption(t *testing.T) {
	_, h := rgOpen(t)
	Notes := fusion.Register[rgNote]("rg_notes")
	NotesPtr := fusion.Register[rgNotePtr]("rg_notes")
	ctx := context.Background()

	cat, err := fusion.LoadSchema(ctx, h, dialect.SQLiteDialect, "rg_notes")
	if err != nil {
		t.Fatalf("load schema: %v", err)
	}
	// 默认不比对可空性（与历史行为一致，不会让启动期的 MustBind 突然失败）
	if diffs := fusion.BindModel(cat, Notes); len(diffs) != 0 {
		t.Errorf("BindModel should not compare nullability by default, got %v", diffs)
	}
	diffs := fusion.BindModelWith(cat, Notes, fusion.BindOptions{Nullable: true})
	if len(diffs) != 1 || string(diffs[0].Kind) != "nullable_mismatch" || diffs[0].Column != "note" {
		t.Errorf("nullable mismatch not reported: %v", diffs)
	}
	if diffs := fusion.BindModelWith(cat, NotesPtr, fusion.BindOptions{Nullable: true}); len(diffs) != 0 {
		t.Errorf("pointer column matches a nullable column, got %v", diffs)
	}
}

// --- 多对多 ---

type rgArticle struct {
	ID    col.Col[int64]
	Title col.Col[string]
	Tags  rel.RelMany[rgLabel]
}

type rgLabel struct {
	ID   col.Col[int64]
	Name col.Col[string]
}

type rgArticleTag struct {
	ArticleID col.Col[int64]
	TagID     col.Col[int64]
}

func TestReg_ManyToManyPreload(t *testing.T) {
	_, h := rgOpen(t)
	ctx := context.Background()
	for _, ddl := range []string{
		`CREATE TABLE rg_articles (id INTEGER PRIMARY KEY, title TEXT NOT NULL)`,
		`CREATE TABLE rg_labels (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`,
		`CREATE TABLE rg_article_tags (article_id INTEGER NOT NULL, tag_id INTEGER NOT NULL)`,
	} {
		rgExec(t, h, ddl)
	}
	Articles := fusion.Register[rgArticle]("rg_articles")
	fusion.Register[rgLabel]("rg_labels")
	fusion.Register[rgArticleTag]("rg_article_tags")
	relation.ManyToMany(
		func(a *rgArticle) any { return &a.Tags },
		func(j *rgArticleTag) any { return &j.ArticleID },
		func(j *rgArticleTag) any { return &j.TagID },
		func(a *rgArticle) any { return &a.ID },
		func(l *rgLabel) any { return &l.ID },
	)
	rgExec(t, h, `INSERT INTO rg_labels (id, name) VALUES (1, 'go'), (2, 'orm'), (3, 'sql')`)
	rgExec(t, h, `INSERT INTO rg_articles (id, title) VALUES (1, 'a1'), (2, 'a2'), (3, 'a3')`)
	rgExec(t, h, `INSERT INTO rg_article_tags (article_id, tag_id) VALUES (1, 1), (1, 2), (2, 3), (3, 1), (3, 2), (3, 3)`)

	sqls := rgSQLCapture(t)
	articles, err := fusion.From(Articles, h).OrderBy(Articles.Proto.ID.Asc()).Preload("Tags").All(ctx)
	if err != nil {
		t.Fatalf("preload m2m: %v", err)
	}
	if len(*sqls) != 3 {
		t.Errorf("m2m should take main + join map + labels = 3 queries, got %d", len(*sqls))
	}
	want := []string{"go,orm", "sql", "go,orm,sql"}
	for i, a := range articles {
		var names []string
		tags, err := a.Tags.All()
		if err != nil {
			t.Fatalf("article %d tags not loaded: %v", a.ID.Get(), err)
		}
		for _, tg := range tags {
			names = append(names, tg.Name.Get())
		}
		if strings.Join(names, ",") != want[i] {
			t.Errorf("article %d: tags = %v, want %s", a.ID.Get(), names, want[i])
		}
	}

	// 没有标签的文章：已加载、空集合
	rgExec(t, h, `INSERT INTO rg_articles (id, title) VALUES (4, 'a4')`)
	lone, _ := fusion.From(Articles, h).Where(Articles.Proto.ID.Eq(4)).Preload("Tags").One(ctx)
	if tags, err := lone.Tags.All(); !lone.Tags.Loaded() || err != nil || len(tags) != 0 {
		t.Errorf("article without tags should be loaded-but-empty: loaded=%v len=%d err=%v", lone.Tags.Loaded(), len(tags), err)
	}
}
