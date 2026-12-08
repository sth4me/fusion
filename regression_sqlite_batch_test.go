package fusion_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/sth4me/fusion"
	"github.com/sth4me/fusion/col"
)

// TestReg_BatchReturningFollowsRowOrder 批量 INSERT 的 RETURNING 行必须按 VALUES 顺序回填到
// 各自的对象上：任何一行错位，主键就会张冠李戴。行数多一些，让“跨多次底层读取”的情况也出现。
func TestReg_BatchReturningFollowsRowOrder(t *testing.T) {
	_, h := rgOpen(t)
	Tags := rgTagT
	ctx := context.Background()

	const n = 200
	rows := make([]*rgTag, n)
	for i := range rows {
		rows[i] = &rgTag{}
		rows[i].Code.Set(fmt.Sprintf("t%03d", (i*7919)%n)) // 7919 与 200 互质：code 是输入下标的置换
	}
	if _, err := fusion.InsertBatch(Tags, h, rows).ExecRows(ctx); err != nil {
		t.Fatalf("batch insert: %v", err)
	}
	for k, r := range rows {
		if r.ID.Get() == 0 {
			t.Fatalf("row %d: id not backfilled", k)
		}
		got, err := fusion.From(Tags, h).Where(Tags.Proto.ID.Eq(r.ID.Get())).One(ctx)
		if err != nil {
			t.Fatalf("row %d: reload by id %d: %v", k, r.ID.Get(), err)
		}
		if got.Code.Get() != r.Code.Get() {
			t.Fatalf("row %d: id %d belongs to code %q, but the object holds code %q (RETURNING rows misaligned)",
				k, r.ID.Get(), got.Code.Get(), r.Code.Get())
		}
	}
}

// rgBig 大字段模型：每行带一段不定长的二进制，用来把表撑到多个 B-tree 页。
type rgBig struct {
	ID   col.Col[int64]
	Code col.Col[string]
	Blob col.Col[[]byte]
}

// TestReg_BatchReturningFollowsRowOrderAcrossPages：体量跨多个 B-tree 页（含超出单页、要落到溢出页的
// 大字段）时，多行 INSERT 的 RETURNING 仍按 VALUES 顺序返回。fusion 靠这个顺序把主键回填到各自的
// 对象上；SQLite 没有在文档里承诺这一点，这里用足够大的体量把它钉成回归用例。
func TestReg_BatchReturningFollowsRowOrderAcrossPages(t *testing.T) {
	raw, h := rgOpen(t)
	rgExec(t, h, `CREATE TABLE rg_bigs (id INTEGER PRIMARY KEY, code TEXT NOT NULL, blob BLOB NOT NULL)`)
	Bigs := fusion.Register[rgBig]("rg_bigs")
	ctx := context.Background()
	pages := func() int {
		var n int
		if err := raw.QueryRow(`PRAGMA page_count`).Scan(&n); err != nil {
			t.Fatalf("page_count: %v", err)
		}
		return n
	}
	before := pages()

	const n = 1500
	rows := make([]*rgBig, n)
	for i := range rows {
		size := 100 + (i*37)%900 // 几百字节到 1KB
		if i%7 == 0 {
			size = 5000 + (i%11)*1000 // 5–15KB：超过默认 4KB 的页大小，要落溢出页
		}
		rows[i] = &rgBig{}
		rows[i].Code.Set(fmt.Sprintf("c%04d", (i*7919)%n)) // 7919 与 1500 互质：code 是输入下标的置换
		rows[i].Blob.Set(bytes.Repeat([]byte{byte(i), byte(i >> 8)}, size/2+1)[:size])
	}
	if _, err := fusion.InsertBatch(Bigs, h, rows).ExecRows(ctx); err != nil {
		t.Fatalf("batch insert: %v", err)
	}
	if grew := pages() - before; grew < 100 {
		t.Fatalf("the test data should span far more than one B-tree page, page_count grew by %d", grew)
	}
	for k, r := range rows {
		if r.ID.Get() == 0 {
			t.Fatalf("row %d: id not backfilled", k)
		}
		got, err := fusion.From(Bigs, h).Where(Bigs.Proto.ID.Eq(r.ID.Get())).One(ctx)
		if err != nil {
			t.Fatalf("row %d: reload by id %d: %v", k, r.ID.Get(), err)
		}
		if got.Code.Get() != r.Code.Get() || !bytes.Equal(got.Blob.Get(), r.Blob.Get()) {
			t.Fatalf("row %d: id %d belongs to code %q, but the object holds code %q (RETURNING rows misaligned)",
				k, r.ID.Get(), got.Code.Get(), r.Code.Get())
		}
	}
}

// TestReg_SoftDeleteFilteredInPreload 关联表里已软删除的行不出现在预加载结果里
// （与直接查询的可见性一致；以前预加载不过滤，会把已删除的子行带出来）。
func TestReg_SoftDeleteFilteredInPreload(t *testing.T) {
	_, h := rgOpen(t)
	rgSeed(t, h)
	Users := rgUserT
	ctx := context.Background()

	carol, err := fusion.From(Users, h).Where(Users.Proto.Name.Eq("carol")).Preload("Posts").One(ctx)
	if err != nil {
		t.Fatalf("one: %v", err)
	}
	if posts, err := carol.Posts.All(); !carol.Posts.Loaded() || err != nil || len(posts) != 0 {
		t.Errorf("carol's only post is soft-deleted: want loaded-but-empty, got loaded=%v len=%d err=%v",
			carol.Posts.Loaded(), len(posts), err)
	}

	// 已软删除的父元素也查不出关联：dept eng 的可见 posts 只有 p1、p2（p4 已删）
	eng, err := fusion.From(rgDeptT, h).Where(rgDeptT.Proto.Name.Eq("eng")).Preload("Posts").One(ctx)
	if err != nil {
		t.Fatalf("one dept: %v", err)
	}
	var titles []string
	ps, _ := eng.Posts.All()
	for _, p := range ps {
		titles = append(titles, p.Title.Get())
	}
	if fmt.Sprint(titles) != "[p1 p2]" {
		t.Errorf("dept posts = %v, want [p1 p2]", titles)
	}
}
