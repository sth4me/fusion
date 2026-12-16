package logging

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// redSQL 按数组下标返回脱敏后的参数。
func redSQL(t *testing.T, sqlStr string, args ...any) []any {
	t.Helper()
	got := redactArgs(sqlStr, args)
	if len(got) != len(args) {
		t.Fatalf("%s: got %d args, want %d", sqlStr, len(got), len(args))
	}
	return got
}

// fusion 自己生成的 SQL 标识符一律带引号——脱敏必须对这种形态生效。
// 回归：旧扫描器只认裸标识符，导致 fusion 生成的语句里敏感列明文全部进日志。
func TestRedactArgs_QuotedIdentifiers(t *testing.T) {
	AddSensitiveColumn("password", "token")

	// PostgreSQL / SQLite 风格
	got := redSQL(t, `UPDATE "acc" SET "password" = $1 WHERE "id" = $2`, "hunter2", 1)
	if got[0] != "***" || got[1] != 1 {
		t.Errorf(`UPDATE "password": got %v`, got)
	}
	got = redSQL(t, `SELECT "id", "password" FROM "acc" WHERE "acc"."password" = $1 AND "acc"."id" IN ($2, $3) AND "age" BETWEEN $4 AND $5`, "x", 1, 2, 3, 4)
	if got[0] != "***" || got[1] != 1 || got[4] != 4 {
		t.Errorf(`WHERE qualified: got %v`, got)
	}
	got = redSQL(t, `INSERT INTO "acc" ("id", "username", "password") VALUES ($1, $2, $3), ($4, $5, $6) RETURNING "id"`, 1, "a", "p1", 2, "b", "p2")
	if got[0] != 1 || got[1] != "a" || got[2] != "***" || got[4] != "b" || got[5] != "***" {
		t.Errorf(`INSERT multi-row: got %v`, got)
	}
	// ON CONFLICT 之后 VALUES 区结束：后续占位符按通用规则识别
	got = redSQL(t, `INSERT INTO "acc" ("id", "password") VALUES ($1, $2) ON CONFLICT ("id") DO UPDATE SET "password" = "acc"."password" || $3 RETURNING "id"`, 1, "p", "x")
	if got[1] != "***" || got[2] != "***" {
		t.Errorf(`INSERT ... ON CONFLICT: got %v`, got)
	}
	got = redSQL(t, `INSERT INTO "acc" ("id", "password") VALUES ($1, $2) ON CONFLICT ("id") DO UPDATE SET "note" = excluded."note" || $3`, 1, "p", "x")
	if got[1] != "***" || got[2] != "x" {
		t.Errorf(`INSERT ... ON CONFLICT non-sensitive: got %v`, got)
	}
	// NULL 安全比较
	got = redSQL(t, `SELECT 1 FROM "acc" WHERE "acc"."token" IS NOT DISTINCT FROM $1`, "tk")
	if got[0] != "***" {
		t.Errorf(`IS NOT DISTINCT FROM: got %v`, got)
	}
	// 不区分大小写的 LIKE（Col.ILike）
	got = redSQL(t, `SELECT 1 FROM "acc" WHERE "acc"."password" NOT ILIKE $1 AND "token" ILIKE $2 AND "id" = $3`, "%x%", "%y%", 1)
	if got[0] != "***" || got[1] != "***" || got[2] != 1 {
		t.Errorf(`ILIKE: got %v`, got)
	}

	// MySQL 风格
	got = redSQL(t, "UPDATE `acc` SET `password` = ? WHERE `id` = ?", "hunter2", 1)
	if got[0] != "***" || got[1] != 1 {
		t.Errorf("MySQL UPDATE: got %v", got)
	}
	got = redSQL(t, "INSERT INTO `acc` (`id`, `password`) VALUES (?, ?), (?, ?)", 1, "p1", 2, "p2")
	if got[1] != "***" || got[3] != "***" {
		t.Errorf("MySQL INSERT: got %v", got)
	}
	got = redSQL(t, "SELECT * FROM acc WHERE acc.token <=> ? AND `password` NOT LIKE ?", "tk", "%x%")
	if got[0] != "***" || got[1] != "***" {
		t.Errorf("MySQL <=> / NOT LIKE: got %v", got)
	}
	got = redSQL(t, "SELECT * FROM acc WHERE password ILIKE ? AND id = ?", "%x%", 1)
	if got[0] != "***" || got[1] != 1 {
		t.Errorf("bare identifier ILIKE: got %v", got)
	}
}

// 不属于任何列的参数不能被误标（否则只是过度脱敏，但 LIMIT 的值应当可见）。
func TestRedactArgs_NonColumnParamsStay(t *testing.T) {
	AddSensitiveColumn("password")
	got := redSQL(t, `SELECT "id", "password" FROM "acc" WHERE "password" = $1 ORDER BY "id" LIMIT $2 OFFSET $3`, "p", 10, 20)
	if got[0] != "***" || got[1] != 10 || got[2] != 20 {
		t.Errorf("LIMIT/OFFSET params should stay visible: got %v", got)
	}
	got = redSQL(t, `SELECT "x" FROM "t" WHERE "note" = '?' AND "password" = $1 -- password = ?
`, "p")
	if got[0] != "***" {
		t.Errorf("literals/comments must not shift the mapping: got %v", got)
	}
	// 列名本身是关键字（带引号）仍按列名处理
	got = redSQL(t, `SELECT 1 FROM "t" WHERE "password" = $1 AND "values" = $2`, "p", "v")
	if got[0] != "***" || got[1] != "v" {
		t.Errorf(`quoted keyword column: got %v`, got)
	}
	// PostgreSQL 位置风格 SQL 里的 ? 是 jsonb 运算符
	got = redSQL(t, `SELECT data ? 'k' AS has FROM "acc" WHERE "id" = $1 AND "password" = $2`, 1, "p")
	if got[0] != 1 || got[1] != "***" {
		t.Errorf("jsonb ? operator: got %v", got)
	}
}

// 位置风格的 SQL：同一个 $1 出现多次只对应一个实参，脱敏结果一致。
func TestRedactArgs_PositionalRepeated(t *testing.T) {
	AddSensitiveColumn("token")
	got := redSQL(t, `SELECT * FROM "s" WHERE "token" = $1 OR "token" = $1`, "tk")
	if got[0] != "***" {
		t.Errorf("repeated $1: got %v", got)
	}
	// 位置不按出现顺序排列时，实参仍按位置对应
	got = redSQL(t, `SELECT * FROM "s" WHERE "id" = $2 AND "token" = $1`, "tk", 7)
	if got[0] != "***" || got[1] != 7 {
		t.Errorf("out-of-order positions: got %v", got)
	}
}

// TestQueryHookErrorIsLoggedNotSwallowed：钩子出错不能让调用方以为语句失败，但要有迹可循。
func TestQueryHookErrorIsLoggedNotSwallowed(t *testing.T) {
	var buf bytes.Buffer
	prev := Logger()
	SetLogger(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer SetLogger(prev)

	unsub := AddQueryHook(func(context.Context, QueryInfo) error {
		return errHook("audit sink down")
	})
	defer unsub()
	LogQuery(context.Background(), QueryInfo{Op: "INSERT", SQL: "INSERT INTO t (a) VALUES (1)"})
	if !strings.Contains(buf.String(), "query hook failed") || !strings.Contains(buf.String(), "audit sink down") {
		t.Errorf("hook failure should be logged at Warn, got: %s", buf.String())
	}
}

type errHook string

func (e errHook) Error() string { return string(e) }
