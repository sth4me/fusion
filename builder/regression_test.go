package builder

import (
	"strings"
	"testing"

	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/meta"
)

// 有 JOIN 但没起别名时，主表列引用用表名限定，避免与连接表的同名列歧义。
func TestBuildSelectJoinAutoQualifies(t *testing.T) {
	Users := jUserTab()
	Depts := jDeptTab()
	sqlStr, _ := BuildSELECT(Users.Meta, SelectQuery{
		Joins:  []JoinSpec{{Kind: "LEFT", Table: "jdepts", On: Users.Proto.DeptID.EqCol(Depts.Proto.ID)}},
		Where:  Users.Proto.Name.Eq("alice"),
		Orders: nil,
	}, dialect.PostgresDialect)

	if !strings.Contains(sqlStr, `SELECT "jusers"."id", "jusers"."name", "jusers"."dept_id" FROM "jusers"`) {
		t.Errorf("main table columns should stay table-qualified: %q", sqlStr)
	}
	if !strings.Contains(sqlStr, `LEFT JOIN "jdepts" ON "jusers"."dept_id" = "jdepts"."id"`) {
		t.Errorf("ON should reference both tables by name: %q", sqlStr)
	}
	if !strings.Contains(sqlStr, `WHERE "jusers"."name" = $1`) {
		t.Errorf("WHERE should be table-qualified: %q", sqlStr)
	}
}

// 单表查询保持原样：列引用不带表前缀。
func TestBuildSelectSingleTableStaysUnqualified(t *testing.T) {
	Users := jUserTab()
	sqlStr, _ := BuildSELECT(Users.Meta, SelectQuery{Where: Users.Proto.ID.Gt(1)}, dialect.PostgresDialect)
	if !strings.Contains(sqlStr, `SELECT "id", "name", "dept_id" FROM "jusers" WHERE "id" > $1`) {
		t.Errorf("unexpected single-table SQL: %q", sqlStr)
	}
}

// 自连接：Table.As 产出别名视图，同一张表的两个角色各自渲染成对应的别名。
func TestBuildSelectSelfJoinAliasView(t *testing.T) {
	Users := jUserTab()
	m := Users.As("m")
	sqlStr, args := BuildSELECT(Users.Meta, SelectQuery{
		Alias:      "u",
		Joins:      []JoinSpec{{Kind: "LEFT", Table: "jusers", Alias: "m", On: Users.Proto.DeptID.EqCol(m.Proto.ID)}},
		Where:      m.Proto.Name.Eq("ceo"),
		SelectCols: []SelectItem{Users.Proto.Name.As("employee"), m.Proto.Name.As("manager")},
	}, dialect.PostgresDialect)

	want := `SELECT "u"."name" AS employee, "m"."name" AS manager FROM "jusers" AS "u" ` +
		`LEFT JOIN "jusers" AS "m" ON "u"."dept_id" = "m"."id" WHERE "m"."name" = $1`
	if sqlStr != want {
		t.Errorf("self join:\n got %q\nwant %q", sqlStr, want)
	}
	if len(args) != 1 || args[0] != "ceo" {
		t.Errorf("args = %v", args)
	}
}

// PostgreSQL 的 $N 是位置参数：同一个 $1 出现多次只对应一个实参。
func TestBuildCTEPositionalParams(t *testing.T) {
	Users := jUserTab()
	sqlStr, args := BuildSELECT(Users.Meta, SelectQuery{
		CTEs: []CTESpec{{Name: "c", SQL: `SELECT $1 AS a WHERE $1 > 0`, Args: []any{5}}},
	}, dialect.PostgresDialect)

	if len(args) != 1 || args[0] != 5 {
		t.Fatalf("one arg should be bound once, got %v", args)
	}
	if !strings.Contains(sqlStr, `"c" AS (SELECT $1 AS a WHERE $1 > 0)`) {
		t.Errorf("repeated $1 should keep sharing one placeholder: %q", sqlStr)
	}
	// CTE 之后的占位符编号继续递增
	sqlStr, args = BuildSELECT(Users.Meta, SelectQuery{
		CTEs:  []CTESpec{{Name: "c", SQL: `SELECT $1 AS a WHERE $1 > 0`, Args: []any{5}}},
		Where: Users.Proto.ID.Eq(7),
	}, dialect.PostgresDialect)
	if !strings.Contains(sqlStr, `WHERE "id" = $2`) || len(args) != 2 {
		t.Errorf("placeholder numbering should continue after the CTE: %q %v", sqlStr, args)
	}
}

// 位置风格 SQL 里的 ? 是 jsonb 运算符，不是占位符。
func TestBuildCTEJsonbOperator(t *testing.T) {
	Users := jUserTab()
	sqlStr, args := BuildSELECT(Users.Meta, SelectQuery{
		CTEs: []CTESpec{{Name: "c", SQL: `SELECT id FROM docs WHERE data ? 'k' AND owner = $1`, Args: []any{3}}},
	}, dialect.PostgresDialect)
	if !strings.Contains(sqlStr, `data ? 'k' AND owner = $1`) {
		t.Errorf("jsonb ? operator must survive: %q", sqlStr)
	}
	if len(args) != 1 || args[0] != 3 {
		t.Errorf("args = %v", args)
	}
}

// UPDATE 的"列 = 表达式"赋值：参数顺序为 SET 值、SET 表达式、WHERE。
func TestBuildUpdateSetExprs(t *testing.T) {
	Stocks := meta.Register[stockRow]("b_stocks")
	sqlStr, args := BuildUPDATE(Stocks.Meta, UpdateQuery{
		SetCols:  []string{"note"},
		SetExprs: []UpsertSet{{Col: "qty", Value: expr.Sub(expr.OwnCol(Stocks.Proto.Qty), expr.Literal(1))}},
		Where:    Stocks.Proto.ID.Eq(9),
	}, []any{"n"}, dialect.PostgresDialect)

	want := `UPDATE "b_stocks" SET "note" = $1, "qty" = ("qty" - $2) WHERE "id" = $3`
	if sqlStr != want {
		t.Errorf("\n got %q\nwant %q", sqlStr, want)
	}
	if len(args) != 3 || args[0] != "n" || args[1] != 1 || args[2] != int64(9) {
		t.Errorf("args = %v", args)
	}
}

type stockRow struct {
	ID   col.Col[int64]
	Qty  col.Col[int64]
	Note col.Col[string]
}

// ReturningAll：RETURNING 列出全部物理列。
func TestBuildInsertReturningAll(t *testing.T) {
	Stocks := meta.Register[stockRow]("b_stocks")
	sqlStr, _ := BuildINSERT(Stocks.Meta, InsertQuery{
		Cols:         []string{"qty"},
		ReturningAll: true,
	}, []any{1}, dialect.PostgresDialect)
	if !strings.HasSuffix(sqlStr, `RETURNING "id", "qty", "note"`) {
		t.Errorf("RETURNING should list every column: %q", sqlStr)
	}
}

type sdRow struct {
	ID   col.Col[int64]
	Del  col.SoftDelete
	Name col.Col[string]
}

func TestSoftDeleteFilter(t *testing.T) {
	sd := meta.Register[sdRow]("b_sd")
	e := SoftDeleteFilter(sd.Meta)
	if e.IsZero() {
		t.Fatal("soft-delete model must produce a filter")
	}
	sqlStr, args := BuildSELECT(sd.Meta, SelectQuery{Where: sd.Proto.Name.Eq("x").And(e)}, dialect.PostgresDialect)
	if !strings.Contains(sqlStr, `WHERE "name" = $1 AND "deleted_at" IS NULL`) {
		t.Errorf("unexpected filter SQL: %q", sqlStr)
	}
	if len(args) != 1 {
		t.Errorf("filter takes no args, got %v", args)
	}
	if !SoftDeleteFilter(jUserTab().Meta).IsZero() {
		t.Error("model without soft delete must yield a zero filter")
	}
}

// LastInsertIDPK 只在 MySQL 的两种 Upsert 渲染路径下生效，放在更新赋值的最前面；其它方言忽略。
func TestBuildINSERTLastInsertIDPK(t *testing.T) {
	m := dmlMeta()
	for name, q := range map[string]InsertQuery{
		"overwrite": {UpdateCols: []string{"name"}},
		"sets": {ConflictSets: []UpsertSet{
			{Col: "age", Value: expr.Add(expr.Column("users", "age"), expr.Excluded("age"))},
		}},
	} {
		q.Cols = []string{"name", "age"}
		q.DoUpsert = true
		q.ConflictCols = []string{"id"}
		q.LastInsertIDPK = "id"

		sqlMy, args := BuildINSERT(m, q, []any{"alice", 30}, dialect.MySQLDialect)
		want := "INSERT INTO `users` (`name`, `age`) VALUES (?, ?) ON DUPLICATE KEY UPDATE `id` = LAST_INSERT_ID(`id`), "
		if name == "overwrite" {
			want += "`name` = VALUES(`name`)"
		} else {
			want += "`age` = (`users`.`age` + VALUES(`age`))"
		}
		if sqlMy != want {
			t.Errorf("mysql %s:\n got %q\nwant %q", name, sqlMy, want)
		}
		if len(args) != 2 {
			t.Errorf("mysql %s: args = %v, want the insert values only", name, args)
		}

		// PG 不实现 LastInsertIDPker：子句原样
		sqlPG, _ := BuildINSERT(m, q, []any{"alice", 30}, dialect.PostgresDialect)
		if strings.Contains(sqlPG, "LAST_INSERT_ID") || !strings.Contains(sqlPG, `ON CONFLICT ("id") DO UPDATE SET `) {
			t.Errorf("postgres %s must ignore LastInsertIDPK: %q", name, sqlPG)
		}
	}
}
