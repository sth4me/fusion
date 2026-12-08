package query

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/sth4me/fusion/builder"
	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/meta"
)

// 本文件是不依赖数据库的回归测试：SQL 生成、方言相关的校验、MySQL 无 RETURNING 路径的回填规则。

// stubResult 是可配置的 sql.Result 桩。
type stubResult struct {
	id   int64
	rows int64
}

func (r stubResult) LastInsertId() (int64, error) { return r.id, nil }
func (r stubResult) RowsAffected() (int64, error) { return r.rows, nil }

// mysqlStub 捕获 SQL 并返回预设的 LastInsertId / 受影响行数，同时数一数发了多少条语句。
type mysqlStub struct {
	fakeDMLExecer
	res stubResult
	n   int
}

func (f *mysqlStub) ExecContext(_ context.Context, q string, args ...any) (sql.Result, error) {
	f.lastSQL = q
	f.lastArgs = args
	f.n++
	return f.res, f.execErr
}

// sdModel 带软删除字段的模型。
type sdModel struct {
	ID      col.Col[int64]
	Name    col.Col[string]
	Deleted col.SoftDelete
}

func regSDModel() *meta.Table[sdModel] { return meta.Register[sdModel]("q_sd_users") }

// stockModel 带数量列的模型（SetExpr / UPSERT 累加）。
type stockModel struct {
	ID  col.Col[int64]
	Sku col.Col[string]
	Qty col.Col[int]
}

func regStockModel() *meta.Table[stockModel] { return meta.Register[stockModel]("q_stocks") }

// accountModel 同时有“Set 的字段”和“表达式赋值的字段”，验证 SET 子句的参数顺序。
type accountModel struct {
	ID      col.Col[int64]
	Name    col.Col[string]
	Balance col.Col[int]
}

func regAccountModel() *meta.Table[accountModel] { return meta.Register[accountModel]("q_accounts") }

// failType 是 Valuer 永远报错的列类型。
type failType struct{}

var errBadValue = errors.New("value is not valid")

func (failType) Value() (driver.Value, error) { return nil, errBadValue }

type valModel struct {
	ID  col.Col[int64]
	Bad col.Col[failType]
}

func regValModel() *meta.Table[valModel] { return meta.Register[valModel]("q_vals") }

func strp(s string) *string { return &s }

func insertRows(withID bool, n int) []*dmlTestModel {
	rows := make([]*dmlTestModel, n)
	for i := range rows {
		rows[i] = &dmlTestModel{}
		rows[i].Name.Set("x")
		if withID {
			rows[i].ID.Set(int64(i + 1))
		}
	}
	return rows
}

// TestMySQLLastInsertIDOnlyUnsetPK：LastInsertId 只回填“本次 INSERT 没有提供的那一个主键列”。
// 回归：以前把自增 id 写进所有主键字段，复合主键里调用方给定的那一列会被覆盖。
func TestMySQLLastInsertIDOnlyUnsetPK(t *testing.T) {
	tab := regDMLModel()
	ctx := context.Background()
	fe := &mysqlStub{res: stubResult{id: 1, rows: 1}}

	// 提供了主键：保持调用方给的值
	u := &dmlTestModel{}
	u.ID.Set(42)
	u.Name.Set("alice")
	if err := NewInsert(tab, dialect.MySQLDialect, fe, u).Exec(ctx); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if u.ID.Get() != 42 {
		t.Errorf("explicit primary key must not be overwritten: got %d, want 42", u.ID.Get())
	}

	// 没提供主键：回填
	u2 := &dmlTestModel{}
	u2.Name.Set("bob")
	if err := NewInsert(tab, dialect.MySQLDialect, fe, u2).Exec(ctx); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if u2.ID.Get() != 1 {
		t.Errorf("auto-increment id should be backfilled, got %d", u2.ID.Get())
	}

	// 复合主键：只回填没提供的 user_id，调用方给的 role_id 必须原样保留
	ctab := regCompositePKModel()
	m := &compositePKModel{}
	m.RoleID.Set(7)
	m.Name.Set("admin")
	if err := NewInsert(ctab, dialect.MySQLDialect, fe, m).Exec(ctx); err != nil {
		t.Fatalf("composite insert: %v", err)
	}
	if m.UserID.Get() != 1 || m.RoleID.Get() != 7 {
		t.Errorf("composite pk backfill: got user_id=%d role_id=%d, want 1 / 7", m.UserID.Get(), m.RoleID.Get())
	}

	// 复合主键两列都没提供：无从判断 LastInsertId 属于哪列，保持零值、不报错
	m2 := &compositePKModel{}
	m2.Name.Set("both-defaulted")
	if err := NewInsert(ctab, dialect.MySQLDialect, fe, m2).Exec(ctx); err != nil {
		t.Fatalf("composite insert: %v", err)
	}
	if m2.UserID.Get() != 0 || m2.RoleID.Get() != 0 {
		t.Errorf("ambiguous backfill should be skipped, got user_id=%d role_id=%d", m2.UserID.Get(), m2.RoleID.Get())
	}
}

// TestMySQLUpsertBackfillsRealPK：MySQL 的 Upsert 没提供自增主键时，语句带上
// `id` = LAST_INSERT_ID(`id`)，LastInsertId 在“新插入 / 更新了已有行 / 值未变化”三种结果下
// 都是这一行的主键——回填不再依赖受影响行数（DSN 的 clientFoundRows=true 时“值未变化”也计 1，
// 以前“受影响 1 行即新插入”的判断在那种配置下并不成立）。
func TestMySQLUpsertBackfillsRealPK(t *testing.T) {
	tab := regDMLModel()
	ctx := context.Background()

	upsert := func(cfg func(*Inserter[dmlTestModel]) *Inserter[dmlTestModel], rows int64) (*dmlTestModel, *mysqlStub) {
		u := &dmlTestModel{}
		u.Email.Set(strp("a@b.c"))
		u.Name.Set("alice")
		fe := &mysqlStub{res: stubResult{id: 999, rows: rows}}
		if _, err := cfg(NewInsert(tab, dialect.MySQLDialect, fe, u)).ExecRows(ctx); err != nil {
			t.Fatalf("upsert: %v", err)
		}
		return u, fe
	}
	overwrite := func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] {
		return i.OnConflictCols(tab.Proto.Email).DoUpdate(tab.Proto.Name)
	}
	want := "ON DUPLICATE KEY UPDATE `id` = LAST_INSERT_ID(`id`), `name` = VALUES(`name`)"
	for _, rows := range []int64{1, 2, 0} {
		u, fe := upsert(overwrite, rows)
		if u.ID.Get() != 999 {
			t.Errorf("affected=%d: the row's real pk should be backfilled, got %d", rows, u.ID.Get())
		}
		if !strings.Contains(fe.lastSQL, want) {
			t.Errorf("affected=%d: sql = %q, want it to contain %q", rows, fe.lastSQL, want)
		}
	}

	// 调用方的冲突更新给主键赋了值：不能再追加 LAST_INSERT_ID（同一列赋值两次），
	// 退回到按受影响行数判断：更新了已有行（2）时不回填。
	assignPK := func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] {
		return i.OnConflictSet([]string{"email"}, []builder.UpsertSet{
			builder.SetCol(tab.Proto.ID, int64(5)), builder.SetCol(tab.Proto.Name, "x"),
		})
	}
	if u, fe := upsert(assignPK, 2); u.ID.Get() != 0 || strings.Contains(fe.lastSQL, "LAST_INSERT_ID") {
		t.Errorf("pk assigned by the caller: id=%d sql=%q", u.ID.Get(), fe.lastSQL)
	}
	if u, _ := upsert(assignPK, 1); u.ID.Get() != 999 {
		t.Errorf("pk assigned by the caller, inserted: id=%d, want 999", u.ID.Get())
	}

	// 提供了主键：不需要回填，语句保持原样
	u := &dmlTestModel{}
	u.ID.Set(42)
	u.Email.Set(strp("a@b.c"))
	fe := &mysqlStub{res: stubResult{id: 999, rows: 1}}
	if err := NewInsert(tab, dialect.MySQLDialect, fe, u).OnConflictCols(tab.Proto.Email).DoUpdate(tab.Proto.Name).Exec(ctx); err != nil {
		t.Fatalf("upsert with pk: %v", err)
	}
	if fe.lastSQL != "INSERT INTO `dml_users` (`id`, `email`) VALUES (?, ?) ON DUPLICATE KEY UPDATE `name` = VALUES(`name`)" || u.ID.Get() != 42 {
		t.Errorf("upsert with pk: sql=%q id=%d", fe.lastSQL, u.ID.Get())
	}

	// 字符串主键：LAST_INSERT_ID 只接受整数（真库上直接报错），不能追加；LastInsertId 也不代表它
	code := meta.Register[codeModel]("q_codes")
	c := &codeModel{}
	c.N.Set(1)
	fe = &mysqlStub{res: stubResult{id: 7, rows: 1}}
	if err := NewInsert(code, dialect.MySQLDialect, fe, c).OnConflictCols(code.Proto.Code).DoUpdate(code.Proto.N).Exec(ctx); err != nil {
		t.Fatalf("string pk upsert: %v", err)
	}
	if strings.Contains(fe.lastSQL, "LAST_INSERT_ID") || c.Code.Get() != "" {
		t.Errorf("string pk: sql=%q code=%q", fe.lastSQL, c.Code.Get())
	}

	// 复合主键只缺一列：只给缺的那一列追加 LAST_INSERT_ID，调用方给的另一列原样保留
	ctab := regCompositePKModel()
	cm := &compositePKModel{}
	cm.RoleID.Set(7)
	cm.Name.Set("admin")
	fe = &mysqlStub{res: stubResult{id: 3, rows: 1}}
	if err := NewInsert(ctab, dialect.MySQLDialect, fe, cm).DoUpdate(ctab.Proto.Name).Exec(ctx); err != nil {
		t.Fatalf("composite pk upsert: %v", err)
	}
	if want := "ON DUPLICATE KEY UPDATE `user_id` = LAST_INSERT_ID(`user_id`), `name` = VALUES(`name`)"; !strings.Contains(fe.lastSQL, want) {
		t.Errorf("composite pk: sql=%q, want it to contain %q", fe.lastSQL, want)
	}
	if cm.UserID.Get() != 3 || cm.RoleID.Get() != 7 {
		t.Errorf("composite pk: user_id=%d role_id=%d, want 3 / 7", cm.UserID.Get(), cm.RoleID.Get())
	}

	// 主键声明在嵌入结构体（mixin）里：同样识别得出整型主键
	mtab := meta.Register[mixinPKModel]("q_mixin_pk")
	mm := &mixinPKModel{}
	mm.Email.Set("m@x")
	mm.Name.Set("mixin")
	fe = &mysqlStub{res: stubResult{id: 5, rows: 1}}
	if err := NewInsert(mtab, dialect.MySQLDialect, fe, mm).DoUpdate(mtab.Proto.Name).Exec(ctx); err != nil {
		t.Fatalf("mixin pk upsert: %v", err)
	}
	if want := "ON DUPLICATE KEY UPDATE `id` = LAST_INSERT_ID(`id`), `name` = VALUES(`name`)"; !strings.Contains(fe.lastSQL, want) || mm.ID.Get() != 5 {
		t.Errorf("mixin pk: sql=%q id=%d", fe.lastSQL, mm.ID.Get())
	}

	// MariaDB（配置了 RETURNING）：主键由 RETURNING 回填，不走 LastInsertId
	maria := &dmlTestModel{}
	maria.Email.Set(strp("a@b.c"))
	sqlStr, _, err := NewInsert(tab, dialect.NewMySQL(true), &mysqlStub{}, maria).
		OnConflictCols(tab.Proto.Email).DoUpdate(tab.Proto.Name).SQL()
	if err != nil {
		t.Fatalf("sql: %v", err)
	}
	if strings.Contains(sqlStr, "LAST_INSERT_ID") || !strings.Contains(sqlStr, `RETURNING `+"`id`") {
		t.Errorf("mysql with RETURNING: %q", sqlStr)
	}

	// 批量：MySQL 逐行插入，每条语句都带上 LAST_INSERT_ID，各自回填自己的主键
	rows := insertRows(false, 2)
	seq := &seqStub{}
	if _, err := NewInsertBatch(tab, dialect.MySQLDialect, seq, rows).OnConflictCols(tab.Proto.Email).DoUpdate(tab.Proto.Name).ExecRows(ctx); err != nil {
		t.Fatalf("batch upsert: %v", err)
	}
	if seq.n != 2 {
		t.Errorf("batch upsert on MySQL should run row by row, sent %d statements", seq.n)
	}
	for k, r := range rows {
		if r.ID.Get() != int64(k+101) {
			t.Errorf("row %d: id=%d, want %d", k, r.ID.Get(), k+101)
		}
	}
}

// seqStub 每次执行返回递增的 LastInsertId（模拟自增）。
type seqStub struct {
	mysqlStub
	next int64
}

func (s *seqStub) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	s.next++
	s.res = stubResult{id: 100 + s.next, rows: 1}
	return s.mysqlStub.ExecContext(ctx, q, args...)
}

// codeModel 字符串主键的模型。
type codeModel struct {
	Code col.Col[string] `db:"pk"`
	N    col.Col[int]
}

// pkMixin 把主键放在嵌入结构体里。
type pkMixin struct {
	ID col.Col[int64]
}

// mixinPKModel 主键来自嵌入的 pkMixin。
type mixinPKModel struct {
	pkMixin
	Email col.Col[string]
	Name  col.Col[string]
}

// TestUpsertSQLTypedAPI 类型化 Upsert 在两种方言下的 SQL。
func TestUpsertSQLTypedAPI(t *testing.T) {
	tab := regStockModel()
	s := &stockModel{}
	s.Sku.Set("a")
	s.Qty.Set(3)
	incr := builder.SetExprOf(tab.Proto.Qty, expr.Add(expr.OwnCol(tab.Proto.Qty), expr.ExcludedCol(tab.Proto.Qty)))

	// PostgreSQL / SQLite
	sqlStr, _, err := NewInsert(tab, dialect.PostgresDialect, &mysqlStub{}, s).
		OnConflictCols(tab.Proto.Sku).DoUpdateSet(incr).SQL()
	if err != nil {
		t.Fatalf("sql: %v", err)
	}
	if !strings.Contains(sqlStr, `ON CONFLICT ("sku") DO UPDATE SET "qty" = ("q_stocks"."qty" + excluded."qty")`) {
		t.Errorf("PG upsert sql: %q", sqlStr)
	}
	sqlStr, _, _ = NewInsert(tab, dialect.PostgresDialect, &mysqlStub{}, s).
		OnConflictCols(tab.Proto.Sku).DoUpdate(tab.Proto.Qty).SQL()
	if !strings.Contains(sqlStr, `ON CONFLICT ("sku") DO UPDATE SET "qty" = excluded."qty"`) {
		t.Errorf("PG overwrite sql: %q", sqlStr)
	}
	sqlStr, _, _ = NewInsert(tab, dialect.PostgresDialect, &mysqlStub{}, s).
		OnConflictCols(tab.Proto.Sku).DoNothing().SQL()
	if !strings.HasSuffix(sqlStr, `ON CONFLICT ("sku") DO NOTHING RETURNING "id"`) {
		t.Errorf("PG do-nothing sql: %q", sqlStr)
	}
	// 不指定冲突目标：任意唯一约束冲突都忽略
	sqlStr, _, _ = NewInsert(tab, dialect.PostgresDialect, &mysqlStub{}, s).DoNothing().SQL()
	if !strings.Contains(sqlStr, " ON CONFLICT DO NOTHING ") {
		t.Errorf("PG do-nothing without target: %q", sqlStr)
	}

	// MySQL：没有冲突目标，右值用 VALUES(col)；没提供自增主键时带上 LAST_INSERT_ID（见 TestMySQLUpsertBackfillsRealPK）
	sqlStr, _, err = NewInsert(tab, dialect.MySQLDialect, &mysqlStub{}, s).
		OnConflictCols(tab.Proto.Sku).DoUpdateSet(incr).SQL()
	if err != nil {
		t.Fatalf("sql: %v", err)
	}
	if !strings.Contains(sqlStr, "ON DUPLICATE KEY UPDATE `id` = LAST_INSERT_ID(`id`), `qty` = (`q_stocks`.`qty` + VALUES(`qty`))") {
		t.Errorf("MySQL upsert sql: %q", sqlStr)
	}
	if strings.Contains(sqlStr, "CONFLICT") || strings.Contains(sqlStr, "RETURNING") {
		t.Errorf("MySQL must not render ON CONFLICT / RETURNING: %q", sqlStr)
	}
	// 提供了主键：不需要回填，语句里没有 LAST_INSERT_ID
	withID := &stockModel{}
	withID.ID.Set(5)
	withID.Sku.Set("a")
	withID.Qty.Set(3)
	sqlStr, _, _ = NewInsert(tab, dialect.MySQLDialect, &mysqlStub{}, withID).
		OnConflictCols(tab.Proto.Sku).DoUpdateSet(incr).SQL()
	if want := "ON DUPLICATE KEY UPDATE `qty` = (`q_stocks`.`qty` + VALUES(`qty`))"; !strings.Contains(sqlStr, want) || strings.Contains(sqlStr, "LAST_INSERT_ID") {
		t.Errorf("MySQL upsert sql with pk: %q, want it to contain %q", sqlStr, want)
	}
}

// TestUpsertValidation：配置错误在发 SQL 之前报出来，且不发任何语句。
func TestUpsertValidation(t *testing.T) {
	tab := regDMLModel()
	ctx := context.Background()
	cases := []struct {
		name string
		d    dialect.Dialect
		cfg  func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel]
		want string
	}{
		{"DoNothing on MySQL", dialect.MySQLDialect,
			func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] { return i.DoNothing() }, "不支持 MySQL"},
		{"OnConflictSet without target on PG", dialect.PostgresDialect,
			func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] {
				return i.OnConflictSet(nil, []builder.UpsertSet{builder.SetCol(tab.Proto.Name, "x")})
			}, "冲突目标列"},
		{"OnConflict without target on PG", dialect.PostgresDialect,
			func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] { return i.OnConflict(nil, []string{"name"}) }, "冲突目标列"},
		{"unknown conflict column", dialect.MySQLDialect,
			func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] {
				return i.OnConflict([]string{"nope"}, []string{"name"})
			}, `unknown column "nope"`},
		{"unknown set column", dialect.PostgresDialect,
			func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] {
				return i.OnConflictSet([]string{"id"}, []builder.UpsertSet{{Col: "nope", Value: expr.Literal(1)}})
			}, `unknown column "nope"`},
		{"OnConflictCols without action", dialect.PostgresDialect,
			func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] { return i.OnConflictCols(tab.Proto.ID) }, "DoUpdate"},
		{"column of another table", dialect.PostgresDialect,
			func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] {
				return i.OnConflictCols(tab.Proto.ID, regStockModel().Proto.Sku)
			}, "belongs to table"},
	}
	for _, c := range cases {
		u := &dmlTestModel{}
		u.Name.Set("alice")
		fe := &mysqlStub{res: stubResult{id: 1, rows: 1}}
		_, err := c.cfg(NewInsert(tab, c.d, fe, u)).ExecRows(ctx)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want error containing %q", c.name, err, c.want)
		}
		if fe.n != 0 {
			t.Errorf("%s: no statement may be sent, sent %d", c.name, fe.n)
		}
		// SQL() 同样报错，而不是渲染出一条必然失败的语句
		if _, _, err := c.cfg(NewInsert(tab, c.d, &mysqlStub{}, u)).SQL(); err == nil {
			t.Errorf("%s: SQL() should fail too", c.name)
		}
	}

	// MySQL 允许不带冲突目标（ON DUPLICATE KEY 自动判定）
	u := &dmlTestModel{}
	u.Name.Set("alice")
	fe := &mysqlStub{res: stubResult{id: 1, rows: 1}}
	if err := NewInsert(tab, dialect.MySQLDialect, fe, u).DoUpdate(tab.Proto.Name).Exec(ctx); err != nil {
		t.Errorf("MySQL upsert without conflict target should be allowed: %v", err)
	}
	if !strings.Contains(fe.lastSQL, "ON DUPLICATE KEY UPDATE `id` = LAST_INSERT_ID(`id`), `name` = VALUES(`name`)") {
		t.Errorf("MySQL sql: %q", fe.lastSQL)
	}
}

// TestDeleteGuardUnit：不带条件的 DELETE 被拦截，且不会发出任何语句。
func TestDeleteGuardUnit(t *testing.T) {
	tab := regDMLModel()
	sd := regSDModel()
	ctx := context.Background()

	fe := &mysqlStub{res: stubResult{rows: 4}}
	_, err := NewDelete(tab, dialect.PostgresDialect, fe).ExecRows(ctx)
	if !errors.Is(err, ErrMissingWhereClause) {
		t.Fatalf("got %v, want ErrMissingWhereClause", err)
	}
	// 软删除模型同样受保护（否则一条 UPDATE deleted_at = now() 就把全表标记删除了）
	_, err = NewDelete(sd, dialect.PostgresDialect, fe).ExecRows(ctx)
	if !errors.Is(err, ErrMissingWhereClause) {
		t.Fatalf("soft-delete model: got %v", err)
	}
	if fe.n != 0 {
		t.Errorf("no statement may be sent for a blocked delete, sent %d", fe.n)
	}

	// AllRows 显式放行；软删除模型默认是 UPDATE，Unscoped 才是 DELETE
	if _, err := NewDelete(tab, dialect.PostgresDialect, fe).AllRows().ExecRows(ctx); err != nil {
		t.Fatalf("AllRows: %v", err)
	}
	if fe.lastSQL != `DELETE FROM "dml_users"` {
		t.Errorf("AllRows sql: %q", fe.lastSQL)
	}
	if _, err := NewDelete(sd, dialect.PostgresDialect, fe).AllRows().ExecRows(ctx); err != nil {
		t.Fatalf("AllRows soft: %v", err)
	}
	if !strings.HasPrefix(fe.lastSQL, `UPDATE "q_sd_users" SET "deleted_at" = $1 WHERE "deleted_at" IS NULL`) {
		t.Errorf("soft delete-all sql: %q", fe.lastSQL)
	}
	if _, err := NewDelete(sd, dialect.PostgresDialect, fe).AllRows().Unscoped().ExecRows(ctx); err != nil {
		t.Fatalf("AllRows unscoped: %v", err)
	}
	if fe.lastSQL != `DELETE FROM "q_sd_users"` {
		t.Errorf("Unscoped sql: %q", fe.lastSQL)
	}

	// 按主键删除：校验失败同样不发语句
	fe.n = 0
	_, err = NewDeleteByID(regCompositePKModel(), dialect.PostgresDialect, fe, map[string]any{"user_id": int64(1)}).ExecRows(ctx)
	if err == nil || !strings.Contains(err.Error(), "role_id") {
		t.Errorf("partial composite pk: got %v", err)
	}
	if fe.n != 0 {
		t.Errorf("invalid DeleteByIDs must not send a statement, sent %d", fe.n)
	}
}

// TestUpdateSQLSetExprAndSoftDelete：SET 子句的参数顺序（Set 的值 → SetExpr 的参数 → WHERE 的参数），
// 以及软删除模型自动追加的过滤。
func TestUpdateSQLSetExprAndSoftDelete(t *testing.T) {
	ctx := context.Background()

	// Set 字段 + 表达式赋值 + Where
	acct := regAccountModel()
	fe := &mysqlStub{res: stubResult{rows: 1}}
	a := &accountModel{}
	a.Name.Set("renamed")
	if _, err := NewUpdate(acct, dialect.PostgresDialect, fe, a).
		Where(acct.Proto.ID.Eq(7)).
		SetExpr(acct.Proto.Balance, expr.Sub(expr.OwnCol(acct.Proto.Balance), expr.Literal(5))).
		ExecRows(ctx); err != nil {
		t.Fatalf("update: %v", err)
	}
	want := `UPDATE "q_accounts" SET "name" = $1, "balance" = ("balance" - $2) WHERE "id" = $3`
	if fe.lastSQL != want {
		t.Errorf("sql:\n got %q\nwant %q", fe.lastSQL, want)
	}
	if len(fe.lastArgs) != 3 || fe.lastArgs[0] != "renamed" || fe.lastArgs[1] != 5 || fe.lastArgs[2] != int64(7) {
		t.Errorf("args = %v, want [renamed 5 7]", fe.lastArgs)
	}

	// 软删除模型：按主键更新时自动追加 deleted_at IS NULL
	sd := regSDModel()
	u := &sdModel{}
	u.ID.Set(3)
	u.Name.Set("x")
	if _, err := NewUpdate(sd, dialect.PostgresDialect, fe, u).ExecRows(ctx); err != nil {
		t.Fatalf("update soft-delete model: %v", err)
	}
	if want := `UPDATE "q_sd_users" SET "name" = $1 WHERE "id" = $2 AND "deleted_at" IS NULL`; fe.lastSQL != want {
		t.Errorf("sql:\n got %q\nwant %q", fe.lastSQL, want)
	}
	// Unscoped：去掉过滤
	if _, err := NewUpdate(sd, dialect.PostgresDialect, fe, u).Unscoped().ExecRows(ctx); err != nil {
		t.Fatalf("unscoped: %v", err)
	}
	if strings.Contains(fe.lastSQL, "deleted_at") {
		t.Errorf("Unscoped update must not filter soft-deleted rows: %q", fe.lastSQL)
	}
}

// TestInsertReturningAllSQL：ReturnAll 让 RETURNING 带上模型的全部列。
func TestInsertReturningAllSQL(t *testing.T) {
	tab := regDMLModel()
	u := &dmlTestModel{}
	u.Name.Set("alice")

	sqlStr, _, err := NewInsert(tab, dialect.PostgresDialect, &mysqlStub{}, u).ReturnAll().SQL()
	if err != nil {
		t.Fatalf("sql: %v", err)
	}
	if !strings.HasSuffix(sqlStr, `RETURNING "id", "name", "age", "email"`) {
		t.Errorf("ReturnAll sql: %q", sqlStr)
	}
	// 默认只回主键
	sqlStr, _, _ = NewInsert(tab, dialect.PostgresDialect, &mysqlStub{}, u).SQL()
	if !strings.HasSuffix(sqlStr, `RETURNING "id"`) {
		t.Errorf("default sql: %q", sqlStr)
	}
	// MySQL 没有 RETURNING：SQL 里不出现
	sqlStr, _, _ = NewInsert(tab, dialect.MySQLDialect, &mysqlStub{}, u).ReturnAll().SQL()
	if strings.Contains(sqlStr, "RETURNING") {
		t.Errorf("MySQL sql must not contain RETURNING: %q", sqlStr)
	}
	// MySQL：ReturnAll + 未提供自增主键的 Upsert——语句带 LAST_INSERT_ID(id)，执行后主键可靠，允许
	sqlStr, _, err = NewInsert(tab, dialect.MySQLDialect, &mysqlStub{}, u).
		OnConflictCols(tab.Proto.Name).DoUpdate(tab.Proto.Age).ReturnAll().SQL()
	if err != nil || !strings.Contains(sqlStr, "LAST_INSERT_ID(`id`)") {
		t.Errorf("MySQL ReturnAll on an upsert without pk: sql=%q err=%v", sqlStr, err)
	}
	// MySQL：ReturnAll + Upsert 且冲突更新给主键赋了值——拿不到可靠主键，构造期就拒绝
	fe := &mysqlStub{}
	_, err = NewInsert(tab, dialect.MySQLDialect, fe, u).
		OnConflictSet([]string{"name"}, []builder.UpsertSet{builder.SetCol(tab.Proto.ID, int64(1))}).
		ReturnAll().ExecRows(context.Background())
	if err == nil || !strings.Contains(err.Error(), "ReturnAll") {
		t.Errorf("MySQL ReturnAll on an upsert that assigns the pk should fail up front, got %v", err)
	}
	if fe.n != 0 {
		t.Errorf("no statement may be sent, sent %d", fe.n)
	}
}

// TestRowByRowDecision：哪些批量必须逐条执行才能保证主键回填正确。
func TestRowByRowDecision(t *testing.T) {
	tab := regDMLModel()
	type cfgFn = func(*Inserter[dmlTestModel]) *Inserter[dmlTestModel]
	noop := cfgFn(func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] { return i })
	doNothing := cfgFn(func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] { return i.DoNothing() })
	doUpdate := cfgFn(func(i *Inserter[dmlTestModel]) *Inserter[dmlTestModel] {
		return i.OnConflictCols(tab.Proto.Name).DoUpdate(tab.Proto.Age)
	})
	decide := func(d dialect.Dialect, withID bool, cfg cfgFn) bool {
		t.Helper()
		i := NewInsertBatch(tab, d, &mysqlStub{}, insertRows(withID, 3))
		if cfg != nil {
			cfg(i)
		}
		groups, err := i.groupTargets(context.Background(), i.targets, false)
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		if len(groups) != 1 {
			t.Fatalf("expected one group, got %d", len(groups))
		}
		return i.rowByRow(groups[0])
	}
	pg, my := dialect.PostgresDialect, dialect.MySQLDialect
	cases := []struct {
		name         string
		d            dialect.Dialect
		withID       bool
		cfg          cfgFn
		wantRowByRow bool
	}{
		{"MySQL, auto pk: multi-row only yields the first id", my, false, noop, true},
		{"MySQL, pk provided: one multi-row statement is enough", my, true, noop, false},
		{"PG, plain insert: RETURNING rows align with VALUES", pg, false, noop, false},
		{"PG, DO NOTHING with auto pk: skipped rows are not returned", pg, false, doNothing, true},
		{"PG, DO NOTHING with pk provided: nothing to backfill", pg, true, doNothing, false},
		{"PG, DO UPDATE: every row comes back", pg, false, doUpdate, false},
	}
	for _, c := range cases {
		if got := decide(c.d, c.withID, c.cfg); got != c.wantRowByRow {
			t.Errorf("%s: rowByRow = %v, want %v", c.name, got, c.wantRowByRow)
		}
	}
}

// TestInsertValidationSendsNothing：目标不合法时在发 SQL 之前失败。
func TestInsertValidationSendsNothing(t *testing.T) {
	tab := regDMLModel()
	ctx := context.Background()
	fe := &mysqlStub{res: stubResult{id: 1, rows: 1}}

	if _, err := NewInsert(tab, dialect.MySQLDialect, fe, nil).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "target is nil") {
		t.Errorf("nil target: got %v", err)
	}
	if _, err := NewInsert(tab, dialect.MySQLDialect, fe, &dmlTestModel{}).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "no fields set") {
		t.Errorf("no fields: got %v", err)
	}
	if _, err := NewInsertBatch(tab, dialect.MySQLDialect, fe, nil).ExecRows(ctx); err == nil || !strings.Contains(err.Error(), "no targets") {
		t.Errorf("empty batch: got %v", err)
	}
	// 批量里有一行什么都没 Set：整批都不发（以前会渲染成列数不一致的 INSERT）
	if _, err := NewInsertBatch(tab, dialect.MySQLDialect, fe, insertRows(false, 2)[:1]).Batch([]*dmlTestModel{insertRows(false, 1)[0], {}}).ExecRows(ctx); err == nil {
		t.Error("batch row without fields should fail")
	}
	if fe.n != 0 {
		t.Errorf("no statement may be sent, sent %d", fe.n)
	}
}

// TestValuerErrorPropagates：字段取值失败（自定义 Valuer 报错）必须让写入失败，
// 不能被吞掉后写成 NULL（以前批量路径就是这样）。
func TestValuerErrorPropagates(t *testing.T) {
	tab := regValModel()
	ctx := context.Background()
	bad := &valModel{}
	bad.Bad.Set(failType{})
	for name, fn := range map[string]func() (int64, error){
		"single insert": func() (int64, error) {
			return NewInsert(tab, dialect.MySQLDialect, &mysqlStub{res: stubResult{id: 1, rows: 1}}, bad).ExecRows(ctx)
		},
		"batch insert": func() (int64, error) {
			return NewInsertBatch(tab, dialect.MySQLDialect, &mysqlStub{res: stubResult{id: 1, rows: 2}}, []*valModel{bad, bad}).ExecRows(ctx)
		},
	} {
		_, err := fn()
		if !errors.Is(err, errBadValue) {
			t.Errorf("%s: got %v, want the Valuer error", name, err)
		}
	}
}
