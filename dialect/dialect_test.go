package dialect

import "testing"

func TestPostgresPlaceholder(t *testing.T) {
	d := PostgresDialect
	if got := d.Placeholder(1); got != "$1" {
		t.Errorf("got %q, want $1", got)
	}
	if got := d.Placeholder(5); got != "$5" {
		t.Errorf("got %q, want $5", got)
	}
}

func TestMySQLSQLitePlaceholder(t *testing.T) {
	if got := MySQLDialect.Placeholder(1); got != "?" {
		t.Errorf("mysql got %q, want ?", got)
	}
	if got := SQLiteDialect.Placeholder(1); got != "?" {
		t.Errorf("sqlite got %q, want ?", got)
	}
}

func TestQuoteIdent(t *testing.T) {
	if got := PostgresDialect.QuoteIdent("order"); got != `"order"` {
		t.Errorf("pg got %q", got)
	}
	if got := MySQLDialect.QuoteIdent("order"); got != "`order`" {
		t.Errorf("mysql got %q", got)
	}
	if got := SQLiteDialect.QuoteIdent("order"); got != `"order"` {
		t.Errorf("sqlite got %q", got)
	}
}

func TestQuoteIdentEscape(t *testing.T) {
	// 含双引号的列名需转义
	if got := PostgresDialect.QuoteIdent(`a"b`); got != `"a""b"` {
		t.Errorf("pg escape got %q", got)
	}
}

func TestQuoteTableSchema(t *testing.T) {
	got := PostgresDialect.QuoteTable("public.users")
	want := `"public"."users"`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSupportsReturning(t *testing.T) {
	if !PostgresDialect.SupportsReturning() {
		t.Error("pg should support returning")
	}
	if !SQLiteDialect.SupportsReturning() {
		t.Error("sqlite should support returning")
	}
	if MySQLDialect.SupportsReturning() {
		t.Error("default mysql (legacy) should not support returning")
	}
	m := &MySQL{SupportsRet: true}
	if !m.SupportsReturning() {
		t.Error("mysql 8.0+ should support returning when configured")
	}
}

// TestUpsertDiff 验证三方言 UPSERT 语法差异（#4 核心）
func TestUpsertDiff(t *testing.T) {
	conflict := []string{`"id"`}
	update := []string{`"name"`, `"age"`}

	pg := PostgresDialect.UpsertOnConflict(conflict, update)
	wantPG := ` ON CONFLICT ("id") DO UPDATE SET "name" = excluded."name", "age" = excluded."age"`
	if pg != wantPG {
		t.Errorf("pg got %q, want %q", pg, wantPG)
	}

	my := MySQLDialect.UpsertOnConflict(conflict, update)
	// MySQL 忽略 conflictCols
	wantMy := ` ON DUPLICATE KEY UPDATE "name" = VALUES("name"), "age" = VALUES("age")`
	if my != wantMy {
		t.Errorf("mysql got %q, want %q", my, wantMy)
	}

	sl := SQLiteDialect.UpsertOnConflict(conflict, update)
	if sl != wantPG {
		t.Errorf("sqlite should match pg syntax, got %q", sl)
	}
}

// TestPrependLastInsertID：LAST_INSERT_ID(pk) 放在 ON DUPLICATE KEY UPDATE 的最前面，列名照常引用。
func TestPrependLastInsertID(t *testing.T) {
	// *MySQL 实现了可选能力（编译期检查）；默认单例上能取到它
	var _ LastInsertIDPker = (*MySQL)(nil)
	m, ok := MySQLDialect.(LastInsertIDPker)
	if !ok {
		t.Fatal("MySQLDialect should implement LastInsertIDPker")
	}
	got := m.PrependLastInsertID(MySQLDialect.UpsertOnConflict(nil, []string{"`name`"}), "id")
	if want := " ON DUPLICATE KEY UPDATE `id` = LAST_INSERT_ID(`id`), `name` = VALUES(`name`)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// 列名含需要转义的字符时同样引用
	if got := m.PrependLastInsertID(" ON DUPLICATE KEY UPDATE `a` = 1", "select"); got != " ON DUPLICATE KEY UPDATE `select` = LAST_INSERT_ID(`select`), `a` = 1" {
		t.Errorf("quoted name: %q", got)
	}
	// 不是这个方言的更新子句：原样返回（不会被误拼到别的子句上）
	for _, clause := range []string{"", " ON CONFLICT (\"id\") DO UPDATE SET \"name\" = excluded.\"name\""} {
		if got := m.PrependLastInsertID(clause, "id"); got != clause {
			t.Errorf("clause %q: got %q", clause, got)
		}
	}
}
