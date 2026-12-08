package col

import (
	"database/sql/driver"
	"strings"
	"testing"
)

// errValuer 的 Value() 总是返回 error（模拟校验失败的自定义类型）。
type errValuer struct{}

func (errValuer) Value() (driver.Value, error) { return nil, errFake("invalid value") }

type errFake string

func (e errFake) Error() string { return string(e) }

// TestValue_PropagatesValuerError：自定义 Valuer 的 error 必须上抛，不能被吞成 NULL。
func TestValue_PropagatesValuerError(t *testing.T) {
	c := &Col[errValuer]{}
	c.Set(errValuer{})
	v, err := c.SQLValue()
	if err == nil {
		t.Fatalf("SQLValue should return the Valuer error, got value %v", v)
	}
	if v != nil {
		t.Errorf("on error the value should be nil, got %v", v)
	}
}

// badJSON 含不可序列化的成员（函数）。
type badJSON struct {
	F func() `json:"f"`
}

// TestValue_PropagatesMarshalError：JSON 兜底序列化失败必须上抛。
func TestValue_PropagatesMarshalError(t *testing.T) {
	c := &Col[badJSON]{}
	c.Set(badJSON{F: func() {}})
	if _, err := c.Value(); err == nil {
		t.Fatal("json.Marshal failure should surface as an error, not as NULL")
	}
}

// TestValue_TypedNilStaysNull：typed-nil 指针列仍表示 NULL。
func TestValue_TypedNilStaysNull(t *testing.T) {
	c := &Col[*string]{}
	c.Set(nil)
	v, err := c.Value()
	if err != nil || v != nil {
		t.Fatalf("typed-nil should be NULL without error, got %v, %v", v, err)
	}
}

// TestScan_RejectsLossyConversions：有损转换必须报错，而不是静默产出错误值。
func TestScan_RejectsLossyConversions(t *testing.T) {
	type namedInt int64
	type namedStr string
	cases := []struct {
		name string
		scan func(src any) error
		src  any
	}{
		{"int8 <- 300", (&Col[int8]{}).Scan, int64(300)},
		{"string <- int64(65)", (&Col[string]{}).Scan, int64(65)},
		{"string <- bool", (&Col[string]{}).Scan, true},
		{"int <- 1.9", (&Col[int]{}).Scan, float64(1.9)},
		{"uint8 <- -1", (&Col[uint8]{}).Scan, int64(-1)},
		{"int32 <- 1e20", (&Col[int32]{}).Scan, float64(1e20)},
		{"int8 <- \"300\"", (&Col[int8]{}).Scan, "300"},
		{"int <- \"1.9\"", (&Col[int]{}).Scan, "1.9"},
		{"int <- \"abc\"", (&Col[int]{}).Scan, "abc"},
		{"int <- time string", (&Col[int]{}).Scan, "2026-01-02"},
		{"namedInt <- \"x\"", (&Col[namedInt]{}).Scan, "x"},
	}
	for _, tc := range cases {
		if err := tc.scan(tc.src); err == nil {
			t.Errorf("%s: expected an error, got none", tc.name)
		}
	}
}

// TestScan_AcceptsSafeConversions：无损或值相等的转换照常通过。
func TestScan_AcceptsSafeConversions(t *testing.T) {
	type namedInt int64
	type namedStr string
	type namedBool bool

	var a Col[int8]
	if err := a.Scan(int64(100)); err != nil || a.Get() != 100 {
		t.Errorf("int8 <- 100: %d, %v", a.Get(), err)
	}
	var b Col[int]
	if err := b.Scan(float64(7)); err != nil || b.Get() != 7 {
		t.Errorf("int <- 7.0: %d, %v", b.Get(), err)
	}
	var c Col[float64]
	if err := c.Scan(int64(3)); err != nil || c.Get() != 3 {
		t.Errorf("float64 <- 3: %v, %v", c.Get(), err)
	}
	var d Col[namedInt]
	if err := d.Scan(int64(9)); err != nil || d.Get() != 9 {
		t.Errorf("namedInt <- 9: %d, %v", d.Get(), err)
	}
	var e Col[namedStr]
	if err := e.Scan("s"); err != nil || e.Get() != "s" {
		t.Errorf("namedStr <- \"s\": %q, %v", e.Get(), err)
	}
	var f Col[namedBool]
	if err := f.Scan(true); err != nil || !f.Get() {
		t.Errorf("namedBool <- true: %v, %v", f.Get(), err)
	}
	var g Col[string]
	if err := g.Scan([]byte("bytes")); err != nil || g.Get() != "bytes" {
		t.Errorf("string <- []byte: %q, %v", g.Get(), err)
	}
	var h Col[[]byte]
	if err := h.Scan("str"); err != nil || string(h.Get()) != "str" {
		t.Errorf("[]byte <- string: %q, %v", h.Get(), err)
	}
	var i Col[uint32]
	if err := i.Scan(int64(70000)); err != nil || i.Get() != 70000 {
		t.Errorf("uint32 <- 70000: %d, %v", i.Get(), err)
	}
	var j Col[int64]
	if err := j.Scan("123.00"); err != nil || j.Get() != 123 {
		t.Errorf("int64 <- \"123.00\" (PG numeric): %d, %v", j.Get(), err)
	}
}

// TestScan_ByteSliceIsCloned：驱动只保证 []byte 到下一次 Next 之前有效，保留它必须克隆。
func TestScan_ByteSliceIsCloned(t *testing.T) {
	buf := []byte("driver-buffer")
	var c Col[[]byte]
	if err := c.Scan(buf); err != nil {
		t.Fatal(err)
	}
	copy(buf, "OVERWRITTEN!")
	if string(c.Get()) != "driver-buffer" {
		t.Fatalf("Col[[]byte] must own its bytes; got %q after the driver reused its buffer", c.Get())
	}
}

// TestValue_ByteSliceIsRaw：Col[[]byte] 写入时必须原样交给驱动。回归：以前落到“slice → JSON”的
// 兜底分支，json.Marshal([]byte) 得到带引号的 base64 文本，写进库的是 "aGVsbG8=" 这串 ASCII，
// 而读取时按原始字节接收——写进去和读回来对不上。
func TestValue_ByteSliceIsRaw(t *testing.T) {
	var c Col[[]byte]
	c.Set([]byte("hello"))
	v, err := c.Value()
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := v.([]byte); !ok || string(b) != "hello" {
		t.Errorf("Col[[]byte].Value() = %#v, want the raw bytes", v)
	}

	// 可空指针：nil → NULL，非 nil → 原始字节
	var p Col[*[]byte]
	if v, err := p.Value(); err != nil || v != nil {
		t.Errorf("nil *[]byte: %#v, %v, want nil", v, err)
	}
	raw := []byte{0, 1, 2, 0xff}
	p.Set(&raw)
	if v, err := p.Value(); err != nil {
		t.Fatal(err)
	} else if b, ok := v.([]byte); !ok || string(b) != string(raw) {
		t.Errorf("Col[*[]byte].Value() = %#v, want the raw bytes", v)
	}

	// 空切片是空 BLOB，不是两个引号
	var e Col[[]byte]
	e.Set([]byte{})
	v, _ = e.Value()
	if b, ok := v.([]byte); !ok || len(b) != 0 {
		t.Errorf("empty []byte: %#v, want an empty []byte", v)
	}

	// 其它切片 / 映射仍然走 JSON
	var s Col[[]int]
	s.Set([]int{1, 2})
	v, _ = s.Value()
	if b, ok := v.([]byte); !ok || string(b) != "[1,2]" {
		t.Errorf("Col[[]int].Value() = %#v, want JSON [1,2]", v)
	}
}

// TestRef_PanicsWithoutMetadata：未绑定元数据的 Col 构造表达式时 fail-fast。
func TestRef_PanicsWithoutMetadata(t *testing.T) {
	var c Col[string]
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected a panic pointing to Table.Proto usage")
		}
		if !strings.Contains(strings.ToLower(toStr(r)), "proto") {
			t.Errorf("panic message should mention Proto, got: %v", r)
		}
	}()
	_ = c.Eq("x")
}

func toStr(v any) string {
	s, _ := v.(string)
	return s
}

// TestMarkSet：显式置脏不改值。
func TestMarkSet(t *testing.T) {
	c := &Col[int]{}
	if c.IsSet() {
		t.Fatal("zero Col should not be set")
	}
	c.MarkSet()
	if !c.IsSet() || c.Get() != 0 {
		t.Errorf("MarkSet should flag the field dirty without changing the value: set=%v val=%d", c.IsSet(), c.Get())
	}
	c.Reset()
	if c.IsSet() {
		t.Error("Reset should clear the flag")
	}
}
