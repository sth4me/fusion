package col

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// setPtrNil 若 T 是指针则返回 nil 指针，否则返回零值。
func setPtrNil[T any](zero T) T {
	rv := reflect.ValueOf(&zero).Elem()
	if rv.Kind() == reflect.Ptr {
		rv.Set(reflect.Zero(rv.Type()))
	}
	return zero
}

// assignReflect 把 SQL 源值 src 赋给 rv（可设值的反射 Value）。
func assignReflect(rv reflect.Value, src any) error {
	// 时间类型特殊处理（SQL 常返回 time.Time 或字符串）
	if rv.Type() == reflect.TypeOf(time.Time{}) {
		return assignTime(rv, src)
	}
	// 接收方实现了 Scanner，优先使用
	if rv.CanAddr() {
		if sc, ok := rv.Addr().Interface().(sqlScanner); ok {
			return sc.Scan(src)
		}
	}

	// bool 特殊处理：SQLite/MySQL 把 BOOLEAN 存为 INTEGER(0/1)，
	// 驱动返回 int64/int/[]byte，不能直接 Convert 到 bool。按"非零=true"转换。
	if rv.Kind() == reflect.Bool {
		if b, ok := scanBoolFromIntish(src); ok {
			rv.SetBool(b)
			return nil
		}
	}

	srcVal := reflect.ValueOf(src)
	// 直接类型匹配
	if srcVal.Type().AssignableTo(rv.Type()) {
		if isByteSlice(rv) {
			// 驱动交出的 []byte 只保证到下一次 Next 之前有效（go-sql-driver/pgx 都会复用读缓冲）。
			// Scanner 自行保留它就必须克隆，否则大结果集里各行会互相串数据。
			rv.SetBytes(bytes.Clone(srcVal.Bytes()))
			return nil
		}
		rv.Set(srcVal)
		return nil
	}
	// 同类之间的安全转换（数值做范围检查、字节切片与字符串互转）。
	// 不用 ConvertibleTo 兜底：它是有损的（int8 收 300 得 44、string 收 65 得 "A"、int 收 1.9 得 1），
	// 与下面 parseNumeric/assignTime"失败不静默置零"的原则相悖。
	if applied, err := convertSameClass(srcVal, rv); applied {
		if err != nil {
			return fmt.Errorf("fusion: cannot scan %T into %s: %w", src, rv.Type(), err)
		}
		return nil
	}
	// fallback：string / []byte → 数值类型（PG numeric/money 等列驱动默认返回 string）。
	// 解析失败时不静默置零，落到下面的 return error（与 assignTime 失败语义一致）。
	if s, ok := srcString(src); ok {
		if v, ok := parseNumeric(s, rv); ok {
			rv.Set(v)
			return nil
		}
	}
	// fallback：[]byte / string（jsonb 原始 JSON）→ map/slice/struct/json.Unmarshaler。
	// PG jsonb 经 pgx 返回 []byte，目标若是结构化类型则 json.Unmarshal。
	// 仅对 map/slice/struct/json.Unmarshaler 目标尝试，避免与 numeric/bool/time 冲突。
	// 解析失败不吞错误，落到 return error。
	if data, ok := toBytes(src); ok {
		if ok := unmarshalJSON(data, rv); ok {
			return nil
		}
	}
	return fmt.Errorf("fusion: cannot scan %T into %s", src, rv.Type())
}

func isByteSlice(v reflect.Value) bool {
	return v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8
}

func isSignedIntKind(k reflect.Kind) bool {
	return k == reflect.Int || k == reflect.Int8 || k == reflect.Int16 || k == reflect.Int32 || k == reflect.Int64
}

func isUnsignedIntKind(k reflect.Kind) bool {
	return k == reflect.Uint || k == reflect.Uint8 || k == reflect.Uint16 || k == reflect.Uint32 || k == reflect.Uint64 || k == reflect.Uintptr
}

func isFloatKind(k reflect.Kind) bool {
	return k == reflect.Float32 || k == reflect.Float64
}

var errOverflow = errors.New("value overflows the target type")

// convertSameClass 在"同一种值"的不同 Go 表示之间转换：整型↔整型（范围检查）、
// 整型↔浮点（浮点→整型要求无小数部分且不溢出）、浮点↔浮点、字符串↔具名字符串、
// []byte↔字符串、bool↔具名 bool、[]byte↔[]byte（克隆）。
//
// 返回 applied=false 表示这一对类型不归它管（调用方继续尝试其它 fallback）；
// applied=true 时 err 为转换失败原因（溢出/非整数）。
func convertSameClass(src, dst reflect.Value) (applied bool, err error) {
	sk, dk := src.Kind(), dst.Kind()
	if isByteSlice(src) && isByteSlice(dst) {
		dst.SetBytes(bytes.Clone(src.Bytes()))
		return true, nil
	}
	switch {
	case isSignedIntKind(sk) || isUnsignedIntKind(sk):
		switch {
		case isSignedIntKind(dk):
			var i int64
			if isSignedIntKind(sk) {
				i = src.Int()
			} else {
				u := src.Uint()
				if u > math.MaxInt64 {
					return true, errOverflow
				}
				i = int64(u)
			}
			if dst.OverflowInt(i) {
				return true, errOverflow
			}
			dst.SetInt(i)
			return true, nil
		case isUnsignedIntKind(dk):
			if isSignedIntKind(sk) && src.Int() < 0 {
				return true, errOverflow
			}
			var u uint64
			if isSignedIntKind(sk) {
				u = uint64(src.Int())
			} else {
				u = src.Uint()
			}
			if dst.OverflowUint(u) {
				return true, errOverflow
			}
			dst.SetUint(u)
			return true, nil
		case isFloatKind(dk):
			if isSignedIntKind(sk) {
				dst.SetFloat(float64(src.Int()))
			} else {
				dst.SetFloat(float64(src.Uint()))
			}
			return true, nil
		}
	case isFloatKind(sk):
		switch {
		case isFloatKind(dk):
			dst.SetFloat(src.Float())
			return true, nil
		case isSignedIntKind(dk) || isUnsignedIntKind(dk):
			f := src.Float()
			if f != math.Trunc(f) || math.IsNaN(f) || math.IsInf(f, 0) {
				return true, errors.New("value is not an integer")
			}
			if isSignedIntKind(dk) {
				i := int64(f)
				if float64(i) != f || dst.OverflowInt(i) {
					return true, errOverflow
				}
				dst.SetInt(i)
			} else {
				u := uint64(f)
				if float64(u) != f || dst.OverflowUint(u) {
					return true, errOverflow
				}
				dst.SetUint(u)
			}
			return true, nil
		}
	case sk == reflect.String && dk == reflect.String:
		dst.SetString(src.String())
		return true, nil
	case isByteSlice(src) && dk == reflect.String:
		dst.SetString(string(src.Bytes()))
		return true, nil
	case sk == reflect.String && isByteSlice(dst):
		dst.SetBytes([]byte(src.String()))
		return true, nil
	case sk == reflect.Bool && dk == reflect.Bool:
		dst.SetBool(src.Bool())
		return true, nil
	}
	return false, nil
}

// srcString 把 string / []byte 源值统一成 string；其它类型返回 false。
func srcString(src any) (string, bool) {
	switch x := src.(type) {
	case string:
		return x, true
	case []byte:
		return string(x), true
	}
	return "", false
}

// parseNumeric 按 rv.Kind() 解析数值字符串。
// 整数目标：先按整数解析；失败时接受"值恰为整数"的 PG numeric 文本（如 SUM(numeric) 的
// "123.00"、科学计数 "1e3"）。带小数部分的值（"1.9"）仍然失败——这是有意的，不截断。
// 非数值 Kind 返回 false（交回原错误路径）。
func parseNumeric(s string, rv reflect.Value) (reflect.Value, bool) {
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		bits := rv.Type().Bits()
		if n, err := strconv.ParseInt(s, 10, bits); err == nil {
			return reflect.ValueOf(n).Convert(rv.Type()), true
		}
		n, ok := exactInt(s)
		if !ok || n < -(int64(1)<<(bits-1)) || n > (int64(1)<<(bits-1))-1 {
			return reflect.Value{}, false
		}
		return reflect.ValueOf(n).Convert(rv.Type()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		bits := rv.Type().Bits()
		if n, err := strconv.ParseUint(s, 10, bits); err == nil {
			return reflect.ValueOf(n).Convert(rv.Type()), true
		}
		n, ok := exactInt(s)
		if !ok || n < 0 || (bits < 64 && n > (int64(1)<<bits)-1) {
			return reflect.Value{}, false
		}
		return reflect.ValueOf(uint64(n)).Convert(rv.Type()), true
	case reflect.Float32, reflect.Float64:
		n, err := strconv.ParseFloat(s, rv.Type().Bits())
		if err != nil {
			return reflect.Value{}, false
		}
		return reflect.ValueOf(n).Convert(rv.Type()), true
	}
	return reflect.Value{}, false
}

// exactInt 把"值恰为整数"的十进制/科学计数文本精确转成 int64（不走浮点，避免精度丢失）。
func exactInt(s string) (int64, bool) {
	if !strings.ContainsAny(s, ".eE") {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	return r.Num().Int64(), true
}

// toBytes 把 []byte / string 源值统一为 []byte；其它类型返回 false。
func toBytes(src any) ([]byte, bool) {
	switch x := src.(type) {
	case []byte:
		return x, true
	case string:
		return []byte(x), true
	}
	return nil, false
}

// unmarshalJSON 尝试把 JSON 字节解析进 rv（可寻址）。
// 仅当目标 Kind 是 map/slice/struct，或目标实现了 json.Unmarshaler 时才尝试。
// 数值/bool/string/time 等目标不处理（交回原错误路径，避免与 numeric/bool 冲突）。
// 成功返回 true；失败或不适用返回 false（不报错，让上层走 return error）。
func unmarshalJSON(data []byte, rv reflect.Value) bool {
	// 空数据不处理（空 []byte 不是合法 JSON，交回原路径报错更清晰）
	if len(data) == 0 {
		return false
	}
	// 优先：目标实现了 json.Unmarshaler（自定义类型的自定义反序列化逻辑）
	if rv.CanAddr() {
		if u, ok := rv.Addr().Interface().(json.Unmarshaler); ok {
			if err := u.UnmarshalJSON(data); err != nil {
				return false // 解析失败交回原路径报错
			}
			return true
		}
	}
	// 仅对 map/slice/struct 目标尝试 json.Unmarshal
	switch rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Struct:
		// map/slice 需要 Init（零值 map/slice 无法直接 Unmarshal）
		if rv.Kind() == reflect.Map && rv.IsNil() {
			rv.Set(reflect.MakeMap(rv.Type()))
		}
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			rv.Set(reflect.MakeSlice(rv.Type(), 0, 0))
		}
		if err := json.Unmarshal(data, rv.Addr().Interface()); err != nil {
			return false
		}
		return true
	}
	return false
}

// 非 0 → true；0 → false。非整数类返回 (false, false)。
func scanBoolFromIntish(src any) (bool, bool) {
	switch x := src.(type) {
	case int64:
		return x != 0, true
	case int:
		return x != 0, true
	case int32:
		return x != 0, true
	case []byte:
		// "1"/"0"/"true"/"false" 等
		s := string(x)
		if s == "1" || s == "true" || s == "TRUE" || s == "t" || s == "T" {
			return true, true
		}
		if s == "0" || s == "false" || s == "FALSE" || s == "f" || s == "F" {
			return false, true
		}
		return false, false
	case string:
		if x == "1" || x == "true" || x == "TRUE" {
			return true, true
		}
		if x == "0" || x == "false" || x == "FALSE" {
			return false, true
		}
		return false, false
	}
	return false, false
}

// assignTime 把 src（可能是 time.Time、string、[]byte）赋给 time.Time 字段。
func assignTime(rv reflect.Value, src any) error {
	switch x := src.(type) {
	case time.Time:
		rv.Set(reflect.ValueOf(x))
		return nil
	case string:
		if t, err := time.Parse(time.RFC3339Nano, x); err == nil {
			rv.Set(reflect.ValueOf(t))
			return nil
		}
		// 回退到其他常见格式
		for _, layout := range []string{
			time.RFC3339,
			"2006-01-02 15:04:05.999999999 -0700 MST", // Go time.Time.String() 带小数秒
			"2006-01-02 15:04:05 -0700 MST",           // Go time.Time.String() 无小数秒
			"2006-01-02 15:04:05",
			"2006-01-02 15:04:05.999999999",
			"2006-01-02",
		} {
			if t, err := time.Parse(layout, x); err == nil {
				rv.Set(reflect.ValueOf(t))
				return nil
			}
		}
		// 解析全部失败：返回 error 而非静默置零（避免数据损坏无感知）。
		return fmt.Errorf("fusion: cannot parse time %q into time.Time (tried common layouts)", x)
	case []byte:
		return assignTime(rv, string(x))
	}
	return fmt.Errorf("fusion: cannot scan %T into time.Time", src)
}

// sqlScanner 是 database/sql.Scanner 的本地别名，避免直接导入 database/sql
// 带来循环依赖风险（col 不应依赖上层）。
type sqlScanner interface {
	Scan(src any) error
}

// 确保 Col 实现关键接口
var (
	_ driver.Valuer   = Col[int]{}
	_ sqlScanner      = (*Col[int])(nil)
	_ jsonMarshaler   = Col[int]{}
	_ jsonUnmarshaler = (*Col[int])(nil)
)

type jsonMarshaler interface {
	MarshalJSON() ([]byte, error)
}
type jsonUnmarshaler interface {
	UnmarshalJSON([]byte) error
}
