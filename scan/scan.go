// Package scan 把 *sql.Rows 扫描进模型实例。
//
// 全包装方案下，模型字段是 col.Col[T]，它们实现 sql.Scanner（见 col 包）。
// scan 包按结果集列名路由到对应字段，构造 []any 调用 rows.Scan。
// 列→字段的路由对每个结果集只计算一次；行元素与扫描目标在行间复用。
//
// 详见 docs/DESIGN.md 决策 1。
package scan

import (
	"database/sql"
	"fmt"
	"io"
	"reflect"

	"github.com/sth4me/fusion/logging"
	"github.com/sth4me/fusion/meta"
)

// scanner 是可被 rows.Scan 接受的目标接口（即 sql.Scanner）。
type scanner interface {
	Scan(src any) error
}

// Rows 抽象 *sql.Rows 所需的最小接口，便于测试与扩展（raw 查询复用）。
type Rows interface {
	Columns() ([]string, error)
	Next() bool
	Scan(dest ...any) error
	Err() error
}

// rowScanner 是流式扫描的内部实现：列路由只算一次，行元素与扫描目标在行间复用。
type rowScanner struct {
	rows Rows
	elem reflect.Value // 复用的行元素（指向结构体）
	rv   reflect.Value // elem.Elem()
	dest []any         // 指向 rv 各字段的扫描目标
	err  error
}

// newRowScanner 按结果集列名预先算好 列→字段 路由。
// elemType 是行结构体类型；m 是它的元数据（字段路径可能经过嵌入结构体）。
func newRowScanner(rows Rows, m *meta.ModelMeta, elemType reflect.Type) (*rowScanner, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("fusion: read columns: %w", err)
	}
	s := &rowScanner{rows: rows, elem: reflect.New(elemType)}
	s.rv = s.elem.Elem()
	s.dest = make([]any, len(cols))
	for i, name := range cols {
		fm := m.FieldByColumn(name)
		if fm == nil {
			// 列名找不到对应字段：扫描时用丢弃占位符。
			// SELECT * 多出一列很常见，不报错；发一次 Debug 帮助排查模型/schema 漂移。
			logUnknownColumn(m, name)
			var discard any
			s.dest[i] = &discard
			continue
		}
		fv := meta.FieldByPath(s.rv, fm.IndexPath)
		if !fv.CanAddr() {
			var discard any
			s.dest[i] = &discard
			continue
		}
		addr := fv.Addr().Interface()
		if sc, ok := addr.(scanner); ok {
			s.dest[i] = sc
		} else {
			// 非 Col 字段（投影结构体的普通字段，或实现了 Scanner 的自定义类型），直接用字段地址
			s.dest[i] = addr
		}
	}
	return s, nil
}

// next 读下一行并扫描；返回 false 表示结束或出错（见 err）。
func (s *rowScanner) next() bool {
	if s.err != nil {
		return false
	}
	if !s.rows.Next() {
		if err := s.rows.Err(); err != nil {
			s.err = fmt.Errorf("fusion: iterate rows: %w", err)
		}
		return false
	}
	// 行元素在行间复用：先清零，避免上一行的指针/切片值带入下一行。
	s.rv.SetZero()
	if err := s.rows.Scan(s.dest...); err != nil {
		s.err = fmt.Errorf("fusion: scan row: %w", err)
		return false
	}
	return true
}

// Cursor 逐行读取结果集并扫描进模型 T（流式：内存中只保留当前行）。
// 用完必须 Close。
type Cursor[T any] struct {
	s     *rowScanner
	isPtr bool
}

// NewCursor 创建流式游标。
func NewCursor[T any](rows Rows, m *meta.ModelMeta) (*Cursor[T], error) {
	var zero T
	isPtr := reflect.TypeOf(zero) != m.Type
	s, err := newRowScanner(rows, m, m.Type)
	if err != nil {
		return nil, err
	}
	return &Cursor[T]{s: s, isPtr: isPtr}, nil
}

// Next 读下一行；返回 false 表示结束或出错（用 Err 检查）。
func (c *Cursor[T]) Next() bool { return c.s.next() }

// Get 返回当前行的副本（Next 返回 true 后有效）。行元素在行间复用，
// 不要保存 Get 之外来自游标内部的引用。
func (c *Cursor[T]) Get() T {
	if c.isPtr {
		p := reflect.New(c.s.rv.Type())
		p.Elem().Set(c.s.rv)
		return p.Interface().(T)
	}
	return c.s.rv.Interface().(T)
}

// Err 返回迭代期间发生的错误（扫描失败/连接中断），nil 表示正常结束。
func (c *Cursor[T]) Err() error { return c.s.err }

// Close 释放结果集。非 io.Closer 的 Rows（如测试桩）返回 nil。
func (c *Cursor[T]) Close() error {
	if cl, ok := c.s.rows.(io.Closer); ok {
		return cl.Close()
	}
	return nil
}

// All 把 rows 扫描进 []T，逐行扫描直至 Next 返回 false。
// model 必须是已注册的模型类型（字段为 col.Col[T]）。
//
// 路由：rows 列名 → ModelMeta.byCol → 结构体字段 → *Col[T]（Scanner）。
// 扫描中途出错时返回已成功扫描的行与错误。
func All[T any](rows Rows, m *meta.ModelMeta) ([]T, error) {
	c, err := NewCursor[T](rows, m)
	if err != nil {
		return nil, err
	}
	out := make([]T, 0, 16)
	for c.Next() {
		out = append(out, c.Get())
	}
	return out, c.Err()
}

// AllRaw 是 All 的非泛型版，按 elemType 扫描进切片返回 any。
// 供 query.AllInto 用（投影结构体 V 非模型 T，无法用泛型 All[V]）。
func AllRaw(rows Rows, m *meta.ModelMeta, elemType reflect.Type) (any, error) {
	s, err := newRowScanner(rows, m, elemType)
	if err != nil {
		return nil, err
	}
	out := reflect.MakeSlice(reflect.SliceOf(elemType), 0, 16)
	for s.next() {
		out = reflect.Append(out, s.rv)
	}
	return out.Interface(), s.err
}

// logUnknownColumn 记录一次 Debug：结果集里的列在模型中找不到字段。
// 帮助排查模型/数据库 schema 漂移（少写字段、SELECT * 多列、列名大小写不一致）。
// 使用包级 logger（默认 Level=Warn 不输出，需用户设 Debug 级才可见）。
func logUnknownColumn(m *meta.ModelMeta, col string) {
	l := logging.Logger()
	if l == nil {
		return
	}
	l.Debug("fusion: scan: result column not found in model, discarded",
		"column", col, "model", m.Type.String(), "table", m.Table)
}

// One 扫描单行：无行返回 sql.ErrNoRows。
func One[T any](rows *sql.Rows, m *meta.ModelMeta) (T, error) {
	var zero T
	c, err := NewCursor[T](rows, m)
	if err != nil {
		return zero, err
	}
	if !c.Next() {
		if err := c.Err(); err != nil {
			return zero, err
		}
		return zero, sql.ErrNoRows
	}
	return c.Get(), nil
}
