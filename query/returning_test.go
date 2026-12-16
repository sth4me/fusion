package query

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
)

// 本文件是不依赖数据库的 RETURNING / SKIP LOCKED 回归：只验证发出去的语句、参数与 MySQL 的拒绝路径。

var errStopQuery = errors.New("stop")

// returningStub 记录发出去的每一条语句（Exec 与 Query 都算）；Query 一律返回 errStopQuery。
type returningStub struct {
	fakeDMLExecer
	stmts []string
}

func (f *returningStub) ExecContext(_ context.Context, q string, args ...any) (sql.Result, error) {
	f.stmts = append(f.stmts, q)
	f.lastSQL, f.lastArgs = q, args
	return fakeResult{}, nil
}

func (f *returningStub) QueryContext(_ context.Context, q string, args ...any) (*sql.Rows, error) {
	f.stmts = append(f.stmts, q)
	f.lastSQL, f.lastArgs = q, args
	return nil, errStopQuery
}

// ReturnAll（PostgreSQL）：一条带 RETURNING 的 UPDATE，不另发语句。
func TestUpdateReturnAllPostgres(t *testing.T) {
	tab := regAccountModel()
	a := &accountModel{}
	a.Name.Set("bob")
	st := &returningStub{}

	err := NewUpdate(tab, dialect.PostgresDialect, st, a).Where(tab.Proto.ID.Eq(1)).ReturnAll().Exec(context.Background())
	if err == nil || !strings.Contains(err.Error(), "fusion: UPDATE: stop") {
		t.Fatalf("want the query error wrapped, got %v", err)
	}
	want := `UPDATE "q_accounts" SET "name" = $1 WHERE "id" = $2 RETURNING "id", "name", "balance"`
	if st.lastSQL != want {
		t.Errorf("\n got %q\nwant %q", st.lastSQL, want)
	}
	if len(st.lastArgs) != 2 || st.lastArgs[0] != "bob" || st.lastArgs[1] != int64(1) {
		t.Errorf("args = %v", st.lastArgs)
	}
	if len(st.stmts) != 1 {
		t.Errorf("ReturnAll on PostgreSQL must be a single statement, got %v", st.stmts)
	}
}

// ReturnAll（MySQL）：UPDATE 之后按主键回读；target 上没有主键时在发出 UPDATE 之前就报错。
func TestUpdateReturnAllMySQL(t *testing.T) {
	tab := regAccountModel()
	ctx := context.Background()

	a := &accountModel{}
	a.ID.Set(7)
	a.Balance.Set(100)
	st := &returningStub{}
	err := NewUpdate(tab, dialect.MySQLDialect, st, a).ReturnAll().Exec(ctx)
	if err == nil || !strings.Contains(err.Error(), "fusion: ReturnAll: stop") {
		t.Fatalf("want the reload error wrapped, got %v", err)
	}
	if len(st.stmts) != 2 {
		t.Fatalf("want UPDATE + reload, got %v", st.stmts)
	}
	if st.stmts[0] != "UPDATE `q_accounts` SET `balance` = ? WHERE `id` = ?" {
		t.Errorf("update: %q", st.stmts[0])
	}
	if st.stmts[1] != "SELECT `id`, `name`, `balance` FROM `q_accounts` WHERE `id` = ?" || len(st.lastArgs) != 1 || st.lastArgs[0] != int64(7) {
		t.Errorf("reload: %q %v", st.stmts[1], st.lastArgs)
	}

	// 主键是零值：回读注定失败，UPDATE 不能先发出去
	noPK := &accountModel{}
	noPK.Balance.Set(1)
	st = &returningStub{}
	err = NewUpdate(tab, dialect.MySQLDialect, st, noPK).Where(tab.Proto.ID.Eq(1)).ReturnAll().Exec(ctx)
	if err == nil || !strings.Contains(err.Error(), "主键 id 是零值") {
		t.Errorf("zero primary key should fail before the UPDATE, got %v", err)
	}
	if len(st.stmts) != 0 {
		t.Errorf("no statement may be sent, got %v", st.stmts)
	}
}

// ExecReturning：PostgreSQL 发 UPDATE … RETURNING；MySQL 直接报错、不发语句。
func TestUpdateExecReturning(t *testing.T) {
	tab := regAccountModel()
	ctx := context.Background()

	st := &returningStub{}
	_, err := NewUpdate(tab, dialect.PostgresDialect, st, &accountModel{}).
		Where(tab.Proto.ID.Gt(0)).
		SetExpr(tab.Proto.Balance, expr.Sub(expr.OwnCol(tab.Proto.Balance), expr.Literal(5))).
		ExecReturning(ctx)
	if err == nil || !strings.Contains(err.Error(), "fusion: UPDATE: stop") {
		t.Fatalf("postgres: want the query error wrapped, got %v", err)
	}
	want := `UPDATE "q_accounts" SET "balance" = ("balance" - $1) WHERE "id" > $2 RETURNING "id", "name", "balance"`
	if st.lastSQL != want {
		t.Errorf("\n got %q\nwant %q", st.lastSQL, want)
	}
	if len(st.lastArgs) != 2 || st.lastArgs[0] != 5 || st.lastArgs[1] != int64(0) {
		t.Errorf("args = %v", st.lastArgs)
	}

	st = &returningStub{}
	_, err = NewUpdate(tab, dialect.MySQLDialect, st, &accountModel{}).Where(tab.Proto.ID.Eq(1)).ExecReturning(ctx)
	if err == nil || !strings.Contains(err.Error(), "MySQL 不支持 UPDATE … RETURNING") {
		t.Errorf("mysql: want a clear error, got %v", err)
	}
	if len(st.stmts) != 0 {
		t.Errorf("mysql: no statement may be sent, got %v", st.stmts)
	}
}

// ExecRows 不带 RETURNING（既有路径不变）。
func TestUpdateExecRowsHasNoReturning(t *testing.T) {
	tab := regAccountModel()
	st := &returningStub{}
	a := &accountModel{}
	a.Balance.Set(3)
	if _, err := NewUpdate(tab, dialect.PostgresDialect, st, a).Where(tab.Proto.ID.Eq(1)).ExecRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.lastSQL != `UPDATE "q_accounts" SET "balance" = $1 WHERE "id" = $2` {
		t.Errorf("got %q", st.lastSQL)
	}
}

// Delete 的 ExecReturning：硬删除 / 软删除都带 RETURNING；ExecRows 不带；MySQL 报错不发语句。
func TestDeleteExecReturning(t *testing.T) {
	ctx := context.Background()

	st := &returningStub{}
	_, err := NewDelete(regDMLModel(), dialect.PostgresDialect, st).
		Where(regDMLModel().Proto.Name.Eq("alice")).ExecReturning(ctx)
	if err == nil || !strings.Contains(err.Error(), "fusion: DELETE: stop") {
		t.Fatalf("hard delete: want the query error wrapped, got %v", err)
	}
	want := `DELETE FROM "dml_users" WHERE "name" = $1 RETURNING "id", "name", "age", "email"`
	if st.lastSQL != want {
		t.Errorf("\n got %q\nwant %q", st.lastSQL, want)
	}

	sd := regSDModel()
	st = &returningStub{}
	_, err = NewDelete(sd, dialect.PostgresDialect, st).Where(sd.Proto.ID.Eq(3)).ExecReturning(ctx)
	if err == nil || !strings.Contains(err.Error(), "stop") {
		t.Fatalf("soft delete: want the query error wrapped, got %v", err)
	}
	if !strings.HasPrefix(st.lastSQL, `UPDATE "q_sd_users" SET "deleted_at" = $1 WHERE "id" = $2 AND "deleted_at" IS NULL RETURNING `) {
		t.Errorf("soft delete: %q", st.lastSQL)
	}
	if !strings.HasSuffix(st.lastSQL, `"deleted_at"`) || strings.Count(st.lastSQL, "RETURNING") != 1 {
		t.Errorf("soft delete must return every column once: %q", st.lastSQL)
	}

	// ExecRows：软删除是 ExecContext，不带 RETURNING
	st = &returningStub{}
	if _, err = NewDelete(sd, dialect.PostgresDialect, st).Where(sd.Proto.ID.Eq(3)).ExecRows(ctx); err != nil {
		t.Fatal(err)
	}
	if st.lastSQL != `UPDATE "q_sd_users" SET "deleted_at" = $1 WHERE "id" = $2 AND "deleted_at" IS NULL` {
		t.Errorf("soft delete ExecRows: %q", st.lastSQL)
	}

	st = &returningStub{}
	_, err = NewDelete(regDMLModel(), dialect.MySQLDialect, st).Where(regDMLModel().Proto.ID.Eq(1)).ExecReturning(ctx)
	if err == nil || !strings.Contains(err.Error(), "MySQL 不支持 DELETE … RETURNING") {
		t.Errorf("mysql: want a clear error, got %v", err)
	}
	if len(st.stmts) != 0 {
		t.Errorf("mysql: no statement may be sent, got %v", st.stmts)
	}
}

// ForUpdateSkipLocked：锁子句在 LIMIT 之后；SQLite 在校验阶段拒绝、不发语句。
func TestForUpdateSkipLockedSQL(t *testing.T) {
	tab := regQModel()
	ctx := context.Background()

	fe := &fakeExecer{queryErr: errors.New("stop")}
	_, _ = New[qModel](tab, dialect.PostgresDialect, fe).Where(tab.Proto.Age.Gt(18)).Limit(1).ForUpdateSkipLocked().All(ctx)
	want := `SELECT "id", "name", "age" FROM "q_users" WHERE "age" > $1 LIMIT $2 FOR UPDATE SKIP LOCKED`
	if fe.lastSQL != want {
		t.Errorf("postgres:\n got %q\nwant %q", fe.lastSQL, want)
	}

	fe = &fakeExecer{queryErr: errors.New("stop")}
	_, _ = New[qModel](tab, dialect.MySQLDialect, fe).Where(tab.Proto.Age.Gt(18)).Limit(1).ForUpdateSkipLocked().All(ctx)
	if fe.lastSQL != "SELECT `id`, `name`, `age` FROM `q_users` WHERE `age` > ? LIMIT ? FOR UPDATE SKIP LOCKED" {
		t.Errorf("mysql: %q", fe.lastSQL)
	}

	fe = &fakeExecer{}
	_, err := New[qModel](tab, dialect.SQLiteDialect, fe).Where(tab.Proto.Age.Gt(18)).Limit(1).ForUpdateSkipLocked().All(ctx)
	if err == nil || !strings.Contains(err.Error(), "SQLite 不支持 FOR UPDATE SKIP LOCKED") {
		t.Errorf("sqlite: want a clear error, got %v", err)
	}
	if fe.lastSQL != "" {
		t.Errorf("sqlite: no statement may be sent, got %q", fe.lastSQL)
	}
}
