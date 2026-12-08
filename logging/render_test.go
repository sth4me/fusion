package logging

import (
	"testing"
	"time"
)

// TestRenderSQL_Placeholders 验证 ? 和 $N 占位符按序替换为字面量。
func TestRenderSQL_Placeholders(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		args []any
		want string
	}{
		{
			name: "question_mark",
			sql:  "SELECT * FROM users WHERE id = ? AND name = ?",
			args: []any{int64(42), "alice"},
			want: "SELECT * FROM users WHERE id = 42 AND name = 'alice'",
		},
		{
			name: "pg_dollar",
			sql:  "SELECT * FROM users WHERE id = $1 AND name = $2",
			args: []any{int64(42), "alice"},
			want: "SELECT * FROM users WHERE id = 42 AND name = 'alice'",
		},
		{
			name: "in_list",
			sql:  "SELECT * FROM u WHERE id IN (?, ?, ?)",
			args: []any{int64(1), int64(2), int64(3)},
			want: "SELECT * FROM u WHERE id IN (1, 2, 3)",
		},
		{
			name: "between",
			sql:  "WHERE age BETWEEN ? AND ?",
			args: []any{int64(18), int64(65)},
			want: "WHERE age BETWEEN 18 AND 65",
		},
		{
			name: "no_args",
			sql:  "SELECT 1",
			args: nil,
			want: "SELECT 1",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := RenderSQL(c.sql, c.args)
			if got != c.want {
				t.Errorf("RenderSQL:\n got: %s\nwant: %s", got, c.want)
			}
		})
	}
}

// TestRenderSQL_StringLiteralNotReplaced 验证字符串字面量内的 ? 不被误替换。
func TestRenderSQL_StringLiteralNotReplaced(t *testing.T) {
	sql := "SELECT * FROM u WHERE note = 'is this?' AND id = ?"
	got := RenderSQL(sql, []any{int64(7)})
	want := "SELECT * FROM u WHERE note = 'is this?' AND id = 7"
	if got != want {
		t.Errorf("string literal protection failed:\n got: %s\nwant: %s", got, want)
	}
}

// TestSqlLiteral_Types 验证各 driver.Value 形态的字面量渲染。
func TestSqlLiteral_Types(t *testing.T) {
	now := time.Date(2026, 7, 16, 12, 30, 0, 0, time.UTC)
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"nil", nil, "NULL"},
		{"bool_true", true, "TRUE"},
		{"bool_false", false, "FALSE"},
		{"int", int(42), "42"},
		{"int64", int64(42), "42"},
		{"float64", float64(3.14), "3.14"},
		{"string", "abc", "'abc'"},
		{"string_escape", "it's", "'it''s'"},
		{"bytes", []byte{0xDE, 0xAD}, "0xdead"},
		{"time", now, "'2026-07-16T12:30:00Z'"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := sqlLiteral(c.v)
			if got != c.want {
				t.Errorf("sqlLiteral(%v):\n got: %s\nwant: %s", c.v, got, c.want)
			}
		})
	}
}

// TestRenderSQL_TooFewArgs 验证 args 少于占位符时占位符原样保留（容错不 panic）。
func TestRenderSQL_TooFewArgs(t *testing.T) {
	got := RenderSQL("WHERE id = ? AND age = ?", []any{int64(1)})
	want := "WHERE id = 1 AND age = ?"
	if got != want {
		t.Errorf("too few args:\n got: %s\nwant: %s", got, want)
	}
}

// TestRenderSQL_MixedDollarMultipleDigits 验证 $10 这种多位占位符按位置取第 10 个实参。
func TestRenderSQL_MixedDollarMultipleDigits(t *testing.T) {
	sql := "INSERT INTO t VALUES ($1, $2, $10)"
	args := make([]any, 10)
	for i := range args {
		args[i] = int64(i + 1)
	}
	got := RenderSQL(sql, args)
	want := "INSERT INTO t VALUES (1, 2, 10)"
	if got != want {
		t.Errorf("multi-digit placeholder:\n got: %s\nwant: %s", got, want)
	}
}

// TestRenderSQL_PositionalRepeated 同一个 $1 出现多次只对应一个实参；jsonb 的 ? 运算符原样保留。
func TestRenderSQL_PositionalRepeated(t *testing.T) {
	got := RenderSQL("SELECT $1 AS a, $1::int + 1 AS b, data ? 'k' FROM t", []any{int64(5)})
	want := "SELECT 5 AS a, 5::int + 1 AS b, data ? 'k' FROM t"
	if got != want {
		t.Errorf("positional:\n got: %s\nwant: %s", got, want)
	}
}
