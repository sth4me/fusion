// Package meta 管理模型元数据（字段名→列名映射、类型信息）。
//
// 全包装方案下，模型字段是 orm.Col[T]/orm.Rel[T] 等描述符类型，它们实现
// FieldDescriptor 接口。Register[T] 通过反射遍历结构体字段，调用每个字段的
// SetMeta 填充列名/表别名等元数据，并缓存到 ModelMeta。查询/扫描只读元数据。
//
// 字段路径：模型可以嵌入普通结构体做 mixin（如 type Base struct { ID; CreatedAt }），
// Register 会把嵌入结构体里的描述符字段展开成普通列，FieldMeta.IndexPath 记录
// 它在模型内的逐级索引（直接字段的路径只有一个元素）。
//
// 详见 docs/DESIGN.md 决策 1、2、8。
package meta

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"unicode"
)

// FieldMeta 描述单个字段映射到数据库列的信息。
type FieldMeta struct {
	// FieldName 是结构体字段名（Go 名），如 "Name"。
	FieldName string
	// Column 是数据库列名（默认由字段名蛇形化得到，可被 db tag 覆盖）。
	Column string
	// Table 是字段所属的数据库表名（注册时填充，不可变）。
	// 用于生成稳定的列引用 "表名.列名"，别名在 render 时由 builder 映射替换（并发安全）。
	Table string
	// IsRelation 标记是否为关联字段（Col=false，Rel/RelMany=true）。
	IsRelation bool
	// IsPrimaryKey 标记是否为主键（db:"pk" 指定；未指定时首个非关联字段约定为主键）。
	IsPrimaryKey bool
	// IsSoftDelete 标记是否为软删除字段（col.SoftDelete 类型）。
	// 查询时自动追加 WHERE deleted_at IS NULL；Delete 改写为 UPDATE。
	IsSoftDelete bool
	// IndexPath 是字段在模型内的访问路径（reflect.Value.Field 的逐级索引）。
	// 直接字段只有一个元素；嵌入结构体（mixin）中的字段形如 [1, 0]。
	// 用 meta.FieldByPath 取值，不要假设字段是结构的直接成员。
	IndexPath []int
}

// FieldDescriptor 由 Col[T]/Json[T]/SoftDelete 等字段类型实现，供 Register 反射填充元数据。
type FieldDescriptor interface {
	// SetMeta 由 Register 在反射遍历时调用，传入该字段的元数据。
	SetMeta(m FieldMeta)
}

// sqlScanner 是 database/sql.Scanner 的本地形态：实现了它的嵌入类型视为单个列（如 sql.NullString），不展开。
type sqlScanner interface {
	Scan(src any) error
}

// ModelMeta 描述一个模型的全部字段映射。
type ModelMeta struct {
	// Type 是模型类型的 reflect.Type（指针元素类型）。
	Type reflect.Type
	// Table 是数据库表名。
	Table string
	// Fields 按结构体字段顺序排列（嵌入结构体的字段出现在其声明位置）。
	Fields []FieldMeta
	// Columns 是 Fields 中映射到物理列的字段（排除关联），按声明顺序。
	Columns []FieldMeta

	pkCols     []string
	softDelCol string
	byName     map[string]*FieldMeta
	byCol      map[string]*FieldMeta
}

// FieldByName 按结构体字段名查找 FieldMeta，找不到返回 nil。
func (m *ModelMeta) FieldByName(name string) *FieldMeta {
	return m.byName[name]
}

// FieldByColumn 按数据库列名查找 FieldMeta，找不到返回 nil。
func (m *ModelMeta) FieldByColumn(col string) *FieldMeta {
	return m.byCol[col]
}

// PrimaryKeyColumns 返回所有主键列名（按字段声明顺序）。
// 支持复合主键（多个 IsPrimaryKey 字段）；无主键返回 nil。
func (m *ModelMeta) PrimaryKeyColumns() []string { return m.pkCols }

// PrimaryKeyFields 返回所有主键字段（按声明顺序），无主键返回 nil。
func (m *ModelMeta) PrimaryKeyFields() []FieldMeta {
	out := make([]FieldMeta, 0, len(m.pkCols))
	for _, f := range m.Columns {
		if f.IsPrimaryKey {
			out = append(out, f)
		}
	}
	return out
}

// SoftDeleteColumn 返回软删除列名（deleted_at），无软删除字段返回空串。
// 供 query/builder 层判断是否自动追加 WHERE deleted_at IS NULL。
func (m *ModelMeta) SoftDeleteColumn() string { return m.softDelCol }

// Table 是注册后的模型表对象，泛型持有模型类型信息，供 query 层使用。
type Table[T any] struct {
	Meta *ModelMeta
	// Proto 是填充好元数据的原型实例（用于字段描述符访问、关联定位）。
	// 字段描述符在此实例上的值已携带列名等信息。
	Proto T
}

// TableOf 是 Table[T] 的非泛型接口，便于在 map 中缓存。
type TableOf interface {
	ModelMeta() *ModelMeta
}

func (t *Table[T]) ModelMeta() *ModelMeta { return t.Meta }

// As 返回表的"别名视图"：Meta 不变（仍用于 FROM/JOIN 子句），但视图 Proto 里的字段描述符
// 以 alias 作为限定名。用于同一张表在一个查询里出现多次的场景（自连接）：
//
//	u := Users.As("u")
//	m := Users.As("m")
//	fusion.From(Users, db).As("u").
//	    Join(fusion.LeftJoin, Users, "m", u.Proto.ManagerID.EqCol(m.Proto.ID))
//
// 别名必须与查询里声明的别名一致（主表用 Query.As，连接表用 Join 的 alias 参数）。
// 视图与原 Table 共享 Meta，注册信息不受影响。
func (t *Table[T]) As(alias string) *Table[T] {
	p := t.Proto
	rv := reflect.ValueOf(&p).Elem()
	for _, fm := range t.Meta.Fields {
		if fm.IsRelation {
			continue
		}
		d, ok := FieldByPath(rv, fm.IndexPath).Addr().Interface().(FieldDescriptor)
		if !ok {
			continue
		}
		view := fm
		view.Table = alias
		d.SetMeta(view)
	}
	return &Table[T]{Meta: t.Meta, Proto: p}
}

// registry 全局表注册缓存。
var (
	registryMu sync.RWMutex
	registry   = make(map[reflect.Type]any) // reflect.Type(模型) -> *Table[T]
)

// Register 注册模型并返回 Table[T]。name 为数据库表名（空则用类型名蛇形化）。
//
// Register 通过反射遍历 T 的字段：对实现 FieldDescriptor 的字段调用 SetMeta，
// 填充列名（默认蛇形化字段名）。同类型多次注册必须传一致的 name（或都为空走默认）——
// 不一致直接 panic，暴露"同类型对应多张表"的编程错误（DDD 上一个实体只对应一张表）。
//
// 以下模型错误同样在注册时 panic（fail-fast，见 analyze）：
//   - 两个映射到同一列名的字段
//   - 以指针形式嵌入的结构体（*Base）：请按值嵌入
func Register[T any](name string) *Table[T] {
	var zero T
	rt := reflect.TypeOf(zero)
	if rt.Kind() == reflect.Ptr {
		rt = rt.Elem()
	}
	if rt.Kind() != reflect.Struct {
		panic(fmt.Sprintf("fusion: Register requires a struct, got %s", rt.Kind()))
	}
	if name == "" {
		name = snake(rt.Name())
	}

	registryMu.RLock()
	if cached, ok := registry[rt]; ok {
		registryMu.RUnlock()
		checkRegisterName(rt, cached.(TableOf).ModelMeta().Table, name)
		return cached.(*Table[T])
	}
	registryMu.RUnlock()

	registryMu.Lock()
	defer registryMu.Unlock()
	// double-check
	if cached, ok := registry[rt]; ok {
		checkRegisterName(rt, cached.(TableOf).ModelMeta().Table, name)
		return cached.(*Table[T])
	}
	t, err := buildTable[T](rt, name)
	if err != nil {
		panic(fmt.Sprintf("fusion: Register[%s]: %v", typeQualifiedName(rt), err))
	}
	registry[rt] = t
	return t
}

// Analyze 只构建模型的元数据，不写入注册表。
// 供 Raw[T]/ExecReturning[T] 等入口使用：这些入口的表名由 SQL 字面量决定，
// 不应占用“类型→表名”的注册槽位（否则之后的显式 Register 会因表名不一致而 panic）。
// 类型已注册时直接返回已注册的元数据。T 必须是结构体。
func Analyze[T any]() (*ModelMeta, error) {
	var zero T
	return AnalyzeType(reflect.TypeOf(zero))
}

// AnalyzeType 同 Analyze，但按 reflect.Type 工作（供只能反射拿到类型的使用方，
// 如查询层给未注册的投影结构体做列路由）。rt 可为结构体或指向结构体的指针。
func AnalyzeType(rt reflect.Type) (*ModelMeta, error) {
	if rt != nil && rt.Kind() == reflect.Ptr {
		rt = rt.Elem()
	}
	if rt == nil || rt.Kind() != reflect.Struct {
		return nil, fmt.Errorf("fusion: model must be a struct, got %s", rt)
	}
	if tab := Lookup(rt); tab != nil {
		return tab.ModelMeta(), nil
	}
	return analyze(rt, snake(rt.Name()))
}

// buildTable 构建元数据、在原型实例上填充描述符，并装配 Table[T]。调用方持 registryMu 写锁。
func buildTable[T any](rt reflect.Type, name string) (*Table[T], error) {
	m, err := analyze(rt, name)
	if err != nil {
		return nil, err
	}
	t := &Table[T]{Meta: m}

	// 反射遍历字段，向原型实例的描述符填充元数据。
	proto := reflect.New(rt).Interface().(*T) // 原型实例（指针）
	rv := reflect.ValueOf(proto).Elem()
	for _, fm := range m.Fields {
		if d, ok := FieldByPath(rv, fm.IndexPath).Addr().Interface().(FieldDescriptor); ok {
			d.SetMeta(fm)
		}
	}
	t.Proto = rv.Interface().(T)
	return t, nil
}

// parseTag 解析 db tag（可选；默认零标签）。片段以逗号或空白分隔：
//
//	db:"user_name"    指定列名
//	db:"pk"           该字段为主键（列名仍取字段名蛇形化）
//	db:"user_id,pk"   指定列名且为主键（顺序可换；逗号或空白分隔）
//	db:"-"            不映射到任何列（非持久化字段）
//
// 返回 column 为空表示用字段名蛇形化；skip 为 true 表示忽略该字段。
func parseTag(tag, field string) (column string, pk, skip bool) {
	if tag == "" {
		return "", false, false
	}
	if tag == "-" {
		return "", false, true
	}
	for _, part := range strings.FieldsFunc(tag, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		part = strings.TrimSpace(part)
		switch {
		case part == "":
		case part == "-":
			skip = true
		case part == "pk":
			pk = true
		case column == "":
			column = part
		}
	}
	return column, pk, skip
}

// fieldCandidate 是 analyze 过程中的一个候选列字段。
type fieldCandidate struct {
	fm    FieldMeta
	depth int  // 嵌套深度：0 = 直接字段
	keep  bool // 未被浅层同名字段遮蔽
}

// analyze 反射模型类型，产出全部字段的元数据。
//
// 规则：
//   - 未导出字段、db:"-" 的字段忽略。
//   - 匿名嵌入的普通结构体（自身不是描述符/Scanner，即 mixin）递归展开，字段路径逐级累积。
//   - Go 字段名冲突时浅层优先（与 Go 的选择器规则一致），被遮蔽的深层字段忽略。
//   - 两个映射到同一列名的字段是模型错误，返回 error。
//   - 没有任何 db:"pk" 时，首个非关联字段约定为主键。
func analyze(rt reflect.Type, table string) (*ModelMeta, error) {
	var cands []fieldCandidate
	seen := make(map[string]bool) // 已产出字段名，用于去重
	var walk func(t reflect.Type, prefix []int, depth int) error
	walk = func(t reflect.Type, prefix []int, depth int) error {
		for i := 0; i < t.NumField(); i++ {
			sf := t.Field(i)
			// 未导出字段忽略。唯一例外是嵌入的未导出类型（type User struct { base; ... }）：
			// reflect 视其为未导出字段，但它的导出成员是可提升、可写的，作为 mixin 展开处理。
			isMixin := sf.Anonymous && sf.Type.Kind() == reflect.Struct && !isSingleColumnType(sf.Type)
			if !sf.IsExported() && !isMixin {
				continue
			}
			col, isPK, skip := parseTag(sf.Tag.Get("db"), sf.Name)
			if skip {
				continue
			}
			path := append(append([]int{}, prefix...), i)
			if isMixin {
				// mixin：展开嵌入结构体的内部字段（按值嵌入才支持）。
				if err := walk(sf.Type, path, depth+1); err != nil {
					return err
				}
				continue
			}
			if sf.Anonymous && sf.Type.Kind() == reflect.Ptr && sf.Type.Elem().Kind() == reflect.Struct && !isSingleColumnType(sf.Type) {
				return fmt.Errorf("field %s: embedded pointer to struct is not supported (embed %s by value)", sf.Name, sf.Type.Elem())
			}
			isRel := isRelationType(sf.Type)
			isSoft := isSoftDeleteType(sf.Type)
			if col == "" {
				col = snake(sf.Name)
			}
			if isSoft {
				// 软删除字段列名固定为 deleted_at（约定，忽略字段名与 tag）
				col = "deleted_at"
			}
			cands = append(cands, fieldCandidate{
				fm: FieldMeta{
					FieldName:    sf.Name,
					Column:       col,
					Table:        table,
					IsRelation:   isRel,
					IsPrimaryKey: isPK,
					IsSoftDelete: isSoft,
					IndexPath:    path,
				},
				depth: depth,
			})
		}
		return nil
	}
	if err := walk(rt, nil, 0); err != nil {
		return nil, err
	}

	// 浅层优先：按深度稳定排序后登记字段名，深层的同名（被遮蔽）字段丢弃。
	order := make([]int, len(cands))
	for i := range order {
		order[i] = i
	}
	// 稳定排序：深度浅的在前，同深度保持声明顺序。
	for i := 1; i < len(order); i++ {
		for j := i; j > 0 && cands[order[j]].depth < cands[order[j-1]].depth; j-- {
			order[j], order[j-1] = order[j-1], order[j]
		}
	}
	for _, idx := range order {
		name := cands[idx].fm.FieldName
		if !seen[name] {
			seen[name] = true
			cands[idx].keep = true
		}
	}

	m := &ModelMeta{Type: rt, Table: table, byName: make(map[string]*FieldMeta, len(cands)), byCol: make(map[string]*FieldMeta, len(cands))}
	for i := range cands {
		if !cands[i].keep {
			continue
		}
		fm := cands[i].fm
		if !fm.IsRelation {
			if prev := m.byCol[fm.Column]; prev != nil {
				return nil, fmt.Errorf("fields %s and %s both map to column %q (check db tags)", prev.FieldName, fm.FieldName, fm.Column)
			}
		}
		m.Fields = append(m.Fields, fm)
	}
	// 未显式标记主键时，首个非关联字段约定为主键。
	explicitPK := false
	for i := range m.Fields {
		if m.Fields[i].IsPrimaryKey {
			explicitPK = true
			break
		}
	}
	if !explicitPK {
		for i := range m.Fields {
			if !m.Fields[i].IsRelation {
				m.Fields[i].IsPrimaryKey = true
				break
			}
		}
	}
	for i := range m.Fields {
		fm := &m.Fields[i]
		m.byName[fm.FieldName] = fm
		if fm.IsRelation {
			continue
		}
		m.byCol[fm.Column] = fm
		m.Columns = append(m.Columns, *fm)
		if fm.IsPrimaryKey {
			m.pkCols = append(m.pkCols, fm.Column)
		}
		if fm.IsSoftDelete && m.softDelCol == "" {
			m.softDelCol = fm.Column
		}
	}
	return m, nil
}

// isSingleColumnType 报告类型是否应作为"一个列"整体处理（Col/Json/SoftDelete 等描述符，
// 或实现了 sql.Scanner 的类型如 sql.NullString），而不是展开为 mixin。
func isSingleColumnType(t reflect.Type) bool {
	pt := reflect.PointerTo(t)
	return pt.Implements(reflect.TypeOf((*FieldDescriptor)(nil)).Elem()) ||
		pt.Implements(reflect.TypeOf((*sqlScanner)(nil)).Elem()) ||
		isRelationType(t)
}

// checkRegisterName 校验同类型多次注册时 name 是否一致。
// 不一致直接 panic：暴露"同类型对应多张表"的编程错误（一个实体只对应一张表）。
func checkRegisterName(rt reflect.Type, cachedTable, wantName string) {
	if cachedTable != wantName {
		panic(fmt.Sprintf(
			"fusion: Register[%s] 表名冲突：cache 已锁定为 %q，本次传 %q。"+
				"同类型多次注册必须用一致表名。",
			typeQualifiedName(rt), cachedTable, wantName,
		))
	}
}

// Lookup 按 reflect.Type 查找已注册的 Table（返回非泛型接口）。
func Lookup(rt reflect.Type) TableOf {
	registryMu.RLock()
	defer registryMu.RUnlock()
	if t, ok := registry[rt]; ok {
		return t.(TableOf)
	}
	return nil
}

// LookupByName 按类型的字符串名查找已注册模型的 reflect.Type。
// 用于关联注册时从 Rel[T] 的类型参数名（如 "model.Post"）反查 reflect.Type。
// name 可以是 reflect.Type.String() 的形式，也可以是"包路径.类型名"。
// 找不到返回 nil。
func LookupByName(name string) reflect.Type {
	registryMu.RLock()
	defer registryMu.RUnlock()
	for rt := range registry {
		if typeQualifiedName(rt) == name || rt.String() == name || rt.Name() == name {
			return rt
		}
	}
	return nil
}

// LookupByTable 按数据库表名查找已注册模型的 reflect.Type。
// 用于反向迁移：从 schema 外键的引用表名（如 "posts"）反查对应 Go 类型。
// 多个模型映射同一表名时返回最先注册的一个（一般不应发生）。
// 找不到返回 nil。
func LookupByTable(tableName string) reflect.Type {
	registryMu.RLock()
	defer registryMu.RUnlock()
	for rt, tab := range registry {
		if tab.(TableOf).ModelMeta().Table == tableName {
			return rt
		}
	}
	return nil
}

// typeQualifiedName 返回类型的全名（包路径.类型名）。
func typeQualifiedName(rt reflect.Type) string {
	if rt.PkgPath() == "" {
		return rt.String()
	}
	return rt.PkgPath() + "." + rt.Name()
}

// isRelationType 判断字段类型是否为关联描述符（Rel/RelMany）。
//
// 实现方式：按类型名字符串前缀判断（"rel.Rel[" / "rel.RelMany["）。
// 不用接口 Implements 的原因：Rel/RelMany 的标记方法未导出，
// 跨包（meta vs rel）时 reflect.Implements 视为不同方法无法匹配。
// 字符串前缀法与 relation.resolveField 一致，且避免 meta 依赖 rel 包。
func isRelationType(t reflect.Type) bool {
	s := t.String()
	return strings.HasPrefix(s, "rel.Rel[") || strings.HasPrefix(s, "rel.RelMany[")
}

// isSoftDeleteType 判断字段类型是否为 col.SoftDelete（软删除字段）。
// 与 isRelationType 同套路：按类型名字符串判断，避免 meta 依赖 col 包。
func isSoftDeleteType(t reflect.Type) bool {
	return t.String() == "col.SoftDelete"
}

// FieldByPath 按 IndexPath 取结构体字段（支持嵌入结构体的多级路径）。
// v 必须是结构体的 reflect.Value。
func FieldByPath(v reflect.Value, path []int) reflect.Value {
	return v.FieldByIndex(path)
}

// fieldValuer 由 col.Col[T] 实现，供 DML 生成时反射收集字段值。
// meta 通过接口断言访问，避免依赖 col 包。
type fieldValuer interface {
	ColName() string
	IsSet() bool
	SQLValue() (any, error)
}

// ColEntry 是 CollectFields 返回的单个字段条目。
type ColEntry struct {
	// FieldIndex 是字段在结构体内的索引（嵌入字段为其最外层字段的索引）。
	//
	// Deprecated: 模型含嵌入结构体时单级索引不足以定位字段，请改用 IndexPath + FieldByPath。
	FieldIndex int
	// IndexPath 是字段在模型内的访问路径，用 meta.FieldByPath(rv, path) 取值。
	IndexPath []int
	// Column 是该字段的数据库列名（来自元数据，不依赖实例是否被 Register 填充）。
	Column string
	// IsPrimaryKey 报告该列是否为主键。
	IsPrimaryKey bool
	// Valuer 是字段的 FieldValuer 接口（可读 IsSet/SQLValue）。
	Valuer fieldValuer
}

// CollectFields 遍历实例 ptr（指向已注册模型），返回所有非关联字段的 ColEntry。
// ptr 必须是指向结构体的指针（nil 返回空切片）。
func (m *ModelMeta) CollectFields(ptr any) []ColEntry {
	rv := reflect.ValueOf(ptr)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct || !rv.CanAddr() {
		return nil
	}
	out := make([]ColEntry, 0, len(m.Columns))
	for _, fm := range m.Columns {
		fv := FieldByPath(rv, fm.IndexPath)
		if !fv.CanAddr() {
			continue
		}
		if v, ok := fv.Addr().Interface().(fieldValuer); ok {
			out = append(out, ColEntry{
				FieldIndex:   fm.IndexPath[0],
				IndexPath:    fm.IndexPath,
				Column:       fm.Column,
				IsPrimaryKey: fm.IsPrimaryKey,
				Valuer:       v,
			})
		}
	}
	return out
}

// snake 把驼峰命名转为蛇形（Name → name, CreatedAt → created_at, ID → id）。
func snake(s string) string {
	return Snake(s)
}

// Snake 是 snake 的导出版本，供 schema 等包复用，保证列名/字段名映射一致。
func Snake(s string) string {
	if s == "" {
		return ""
	}
	runes := []rune(s)
	out := make([]rune, 0, len(runes)+4)
	for i, r := range runes {
		if i > 0 && unicode.IsUpper(r) {
			// 前一个非大写，或下一个非大写（处理 IDCard → id_card 边界）
			prev := runes[i-1]
			if unicode.IsLower(prev) || unicode.IsDigit(prev) {
				out = append(out, '_')
			} else if i+1 < len(runes) && unicode.IsLower(runes[i+1]) {
				// 连续大写后跟小写：如 HTTPServer → http_server
				out = append(out, '_')
			}
		}
		out = append(out, unicode.ToLower(r))
	}
	return string(out)
}
