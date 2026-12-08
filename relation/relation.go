// Package relation 提供关联关系注册（belongs_to/has_one/has_many/many_to_many）。
//
// 注册采用「全局注册 + 字段指针定位」（文档 #2）：传入回调函数取字段地址，
// 反射算出字段在结构体内的路径、列名，建立 RelMeta 存进 registry。
// Preload 时按 RelMeta 执行 IN 批量查询并回填。
//
// 回调式取字段（func(u *User) any { return &u.Posts }）完全类型安全、零字符串，
// 且能可靠拿到字段路径（回调内 u 是真实结构体指针）。字段可以声明在嵌入的
// 普通结构体里（mixin），路径会逐级记录（见 meta.FieldMeta.IndexPath）。
//
// 详见 docs/DESIGN.md 决策 5、6、#2、#7。
package relation

import (
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/sth4me/fusion/meta"
)

// Kind 是关联类型。
type Kind int

const (
	KindBelongsTo Kind = iota
	KindHasOne
	KindHasMany
	KindManyToMany
)

// String 返回关联类型名。
func (k Kind) String() string {
	switch k {
	case KindBelongsTo:
		return "BelongsTo"
	case KindHasOne:
		return "HasOne"
	case KindHasMany:
		return "HasMany"
	case KindManyToMany:
		return "ManyToMany"
	}
	return "Unknown"
}

// fieldInfo 是回调取字段后的解析结果。
type fieldInfo struct {
	ownerType reflect.Type // 字段所属结构体类型（元素类型）
	name      string       // 字段名
	index     int          // 字段在结构体内的首级索引（见 path）
	path      []int        // 字段访问路径；字段在嵌入结构体里时不止一级
	colName   string       // 列名（若字段是 Col[T]，否则空）
	isCol     bool         // 是否为 Col[T]（普通字段）
	isRel     bool         // 是否为 Rel[T]
	isRelMany bool         // 是否为 RelMany[T]
}

// FieldRef 是回调式取字段的公开解析结果（见 ResolveField）。
type FieldRef struct {
	// OwnerType 是字段所属的结构体类型（picker 参数的元素类型）。
	OwnerType reflect.Type
	// Name 是字段名。
	Name string
	// Path 是字段在 OwnerType 内的访问路径（字段在嵌入结构体里时不止一级）。
	Path []int
	// FieldType 是字段类型，如 rel.Rel[Post]、col.Col[int64]。
	FieldType reflect.Type
}

// ResolveField 执行 picker（形如 func(u *User) any { return &u.Posts }）并解析出它指向的字段。
// 不修改任何注册表；供 PreloadRel 这类需要在运行期解析字段名的入口使用。
// picker 不合法、或返回的不是它参数所指结构体的字段地址时返回 error。
func ResolveField(picker any) (FieldRef, error) {
	fi, err := resolveFieldErr(picker)
	if err != nil {
		return FieldRef{}, err
	}
	return FieldRef{OwnerType: fi.ownerType, Name: fi.name, Path: fi.path, FieldType: fi.ownerType.FieldByIndex(fi.path).Type}, nil
}

// resolveField 执行回调拿到字段指针并反射定位；不合法直接 panic（关联注册发生在 init 期，fail-fast）。
func resolveField(picker any) fieldInfo {
	fi, err := resolveFieldErr(picker)
	if err != nil {
		panic(err.Error())
	}
	return fi
}

func resolveFieldErr(picker any) (fieldInfo, error) {
	pv := reflect.ValueOf(picker)
	if !pv.IsValid() || pv.Kind() != reflect.Func {
		return fieldInfo{}, errors.New("fusion: relation picker must be a func(*T) any")
	}
	pt := pv.Type()
	if pt.NumIn() != 1 || pt.In(0).Kind() != reflect.Ptr || pt.IsVariadic() || pt.NumOut() != 1 {
		return fieldInfo{}, errors.New("fusion: relation picker must be a func(*T) any")
	}
	ownerType := pt.In(0).Elem()
	if ownerType.Kind() != reflect.Struct {
		return fieldInfo{}, fmt.Errorf("fusion: relation picker parameter must be *struct, got %s", pt.In(0))
	}
	// 构造一个 ownerType 实例，调 picker 拿字段指针
	inst := reflect.New(ownerType)
	out := pv.Call([]reflect.Value{inst})
	if len(out) != 1 || !out[0].IsValid() {
		return fieldInfo{}, errors.New("fusion: relation picker returned invalid value")
	}
	got := out[0]
	for got.Kind() == reflect.Interface {
		if got.IsNil() {
			return fieldInfo{}, errors.New("fusion: relation picker returned a nil value")
		}
		got = got.Elem()
	}
	if got.Kind() != reflect.Ptr || got.IsNil() {
		return fieldInfo{}, errors.New("fusion: relation picker must return a field pointer")
	}
	// got 是指向 ownerType 某字段的指针。按相对偏移在类型上定位字段路径。
	if got.Pointer() < inst.Pointer() {
		return fieldInfo{}, errors.New("fusion: relation picker returned a pointer outside its argument")
	}
	path := locateField(ownerType, got.Type().Elem(), got.Pointer()-inst.Pointer())
	if path == nil {
		return fieldInfo{}, fmt.Errorf(
			"fusion: relation picker must return a pointer to a field of %s (got %s)",
			ownerType, got.Type())
	}
	f := ownerType.FieldByIndex(path)
	fi := fieldInfo{
		ownerType: ownerType,
		name:      f.Name,
		index:     path[0],
		path:      path,
	}
	// 判断字段类型（按类型字符串前缀，避免导入 col/rel 包循环）
	typeStr := f.Type.String()
	switch {
	case hasPrefix(typeStr, "col.Col["):
		fi.isCol = true
		fi.colName = lookupColumn(ownerType, f.Name)
	case hasPrefix(typeStr, "rel.Rel["):
		fi.isRel = true
	case hasPrefix(typeStr, "rel.RelMany["):
		fi.isRelMany = true
	}
	return fi, nil
}

// locateField 在结构体类型 t 上按（字段类型, 相对偏移）定位字段的访问路径。
// 字段可能是嵌入结构体里提升上来的，所以每命中一个嵌入结构体就带着修正后的偏移递归进去。
// 找不到返回 nil。
func locateField(t reflect.Type, target reflect.Type, offset uintptr) []int {
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if sf.Type == target && sf.Offset == offset {
			return []int{i}
		}
		if sf.Anonymous && sf.Type.Kind() == reflect.Struct && offset >= sf.Offset {
			if p := locateField(sf.Type, target, offset-sf.Offset); p != nil {
				return append([]int{i}, p...)
			}
		}
	}
	return nil
}

// lookupColumn 取字段的列名（蛇形或 db tag）。模型已注册用注册元数据，否则现场分析。
func lookupColumn(ownerType reflect.Type, fieldName string) string {
	var mm *meta.ModelMeta
	if tab := meta.Lookup(ownerType); tab != nil {
		mm = tab.ModelMeta()
	} else if m, err := meta.AnalyzeType(ownerType); err == nil {
		mm = m
	}
	if mm == nil {
		return ""
	}
	if fm := mm.FieldByName(fieldName); fm != nil {
		return fm.Column
	}
	return ""
}

// RelMeta 描述一个关联关系。Preload 时据此执行查询与回填。
type RelMeta struct {
	Kind           Kind
	ParentType     reflect.Type // 父模型元素类型（如 User）
	ChildType      reflect.Type // 子模型元素类型（如 Post）
	FieldPath      []int        // 关联字段（Rel/RelMany）在父结构体内的访问路径
	FieldIsRelMany bool         // true=RelMany（has_many/m2m）

	// 外键：belongs_to 时 FK 在父表（FKOwner=ParentType）；has_* 时在子表（FKOwner=ChildType）
	FKIsOnChild bool         // 外键是否在子表（has_one/has_many=true，belongs_to=false）
	FKOwner     reflect.Type // 外键所在结构体类型
	FKCol       string       // 外键列名
	FKPath      []int        // 外键字段在 FKOwner 结构体内的访问路径
	RefOwner    reflect.Type // 引用键所在结构体类型
	RefCol      string       // 引用键列名
	RefPath     []int        // 引用键字段在 RefOwner 结构体内的访问路径

	// 以下单级索引字段保留向后兼容；字段在嵌入结构体里时不足以定位，请改用上面的 *Path。
	FieldIndex int // Deprecated: 改用 FieldPath。
	FKIndex    int // Deprecated: 改用 FKPath。
	RefIndex   int // Deprecated: 改用 RefPath。

	// m2m 额外
	JoinMeta *JoinMeta
}

// JoinMeta 描述多对多连接表信息（文档 #7 强制建模 B）。
type JoinMeta struct {
	JoinType    reflect.Type // 连接表元素类型
	LeftFKCol   string       // 连接表指向父的外键列
	LeftFKPath  []int
	RightFKCol  string // 连接表指向子的外键列
	RightFKPath []int

	LeftFKIdx  int // Deprecated: 改用 LeftFKPath。
	RightFKIdx int // Deprecated: 改用 RightFKPath。
}

type regKey struct {
	parent reflect.Type
	field  string
}

var (
	mu       sync.RWMutex
	registry = make(map[regKey]*RelMeta)
)

// HasMany 注册一对多关联。
//   - relField: func(u *User) any { return &u.Posts } —— 父集合字段
//   - childFK:  func(p *Post) any { return &p.UID } —— 子表外键字段
//   - parentRef: func(u *User) any { return &u.ID } —— 父主键字段
func HasMany(relField, childFK, parentRef any) *RelMeta {
	return doRegister(KindHasMany, relField, childFK, parentRef)
}

// HasOne 注册一对一关联。
func HasOne(relField, childFK, parentRef any) *RelMeta {
	return doRegister(KindHasOne, relField, childFK, parentRef)
}

// BelongsTo 注册多对一关联。
//   - relField:  func(u *User) any { return &u.Dept }
//   - parentFK:  func(u *User) any { return &u.DeptID } —— 父表外键字段
//   - ref:       func(d *Dept) any { return &d.ID } —— 引用表主键
func BelongsTo(relField, parentFK, ref any) *RelMeta {
	rm := doRegister(KindBelongsTo, relField, parentFK, ref)
	rm.FKIsOnChild = false // 覆盖：belongs_to 的 FK 在父表
	return rm
}

// doRegister 三元组注册（relField, fkField, refField）。
// 默认 FKIsOnChild=true（has_one/has_many）；belongs_to 调用后覆盖。
func doRegister(kind Kind, relField, fkField, refField any) *RelMeta {
	rf := resolveField(relField)
	fk := mustCol(fkField)
	ref := mustCol(refField)
	if !rf.isRel && !rf.isRelMany {
		panic(fmt.Sprintf("fusion: relation picker must point to a rel.Rel/rel.RelMany field, got %s", rf.ownerType.FieldByIndex(rf.path).Type))
	}

	rm := &RelMeta{
		Kind:           kind,
		ParentType:     rf.ownerType,
		ChildType:      inferChildType(rf),
		FieldPath:      rf.path,
		FieldIndex:     rf.index,
		FieldIsRelMany: rf.isRelMany,
		FKIsOnChild:    true, // 默认；belongs_to 覆盖
		FKOwner:        fk.ownerType,
		FKCol:          fk.colName,
		FKPath:         fk.path,
		FKIndex:        fk.index,
		RefOwner:       ref.ownerType,
		RefCol:         ref.colName,
		RefPath:        ref.path,
		RefIndex:       ref.index,
	}

	mu.Lock()
	registry[regKey{rf.ownerType, rf.name}] = rm
	mu.Unlock()
	return rm
}

// mustCol 解析一个必须指向 Col 字段的 picker；否则 panic（列名解析不出来，关联无法工作）。
func mustCol(picker any) fieldInfo {
	fi := resolveField(picker)
	if !fi.isCol || fi.colName == "" {
		panic(fmt.Sprintf("fusion: relation key picker must point to a col.Col field of a model, got %s",
			fi.ownerType.FieldByIndex(fi.path).Type))
	}
	return fi
}

// ManyToMany 注册多对多关联（文档 #7 强制建模 B）。
//   - relField:    func(u *User) any { return &u.Posts }
//   - joinLeftFK:  func(j *UserPost) any { return &j.UserID } —— 连接表指向父的外键
//   - joinRightFK: func(j *UserPost) any { return &j.PostID } —— 连接表指向子的外键
//   - parentRef:   func(u *User) any { return &u.ID }
//   - childRef:    func(p *Post) any { return &p.ID }
func ManyToMany(relField, joinLeftFK, joinRightFK, parentRef, childRef any) *RelMeta {
	rf := resolveField(relField)
	if !rf.isRel && !rf.isRelMany {
		panic(fmt.Sprintf("fusion: relation picker must point to a rel.Rel/rel.RelMany field, got %s", rf.ownerType.FieldByIndex(rf.path).Type))
	}
	lf := mustCol(joinLeftFK)
	rt := mustCol(joinRightFK)
	pr := mustCol(parentRef)
	cr := mustCol(childRef)

	rm := &RelMeta{
		Kind:           KindManyToMany,
		ParentType:     rf.ownerType,
		ChildType:      inferChildType(rf),
		FieldPath:      rf.path,
		FieldIndex:     rf.index,
		FieldIsRelMany: rf.isRelMany,
		FKCol:          lf.colName, // Preload 用连接表左外键收集父 ID
		FKPath:         lf.path,
		FKIndex:        lf.index,
		RefOwner:       cr.ownerType,
		RefCol:         cr.colName,
		RefPath:        cr.path,
		RefIndex:       cr.index,
		JoinMeta: &JoinMeta{
			JoinType:    lf.ownerType,
			LeftFKCol:   lf.colName,
			LeftFKPath:  lf.path,
			LeftFKIdx:   lf.index,
			RightFKCol:  rt.colName,
			RightFKPath: rt.path,
			RightFKIdx:  rt.index,
		},
	}
	_ = pr
	mu.Lock()
	registry[regKey{rf.ownerType, rf.name}] = rm
	mu.Unlock()
	return rm
}

// inferChildType 从 rel 字段的类型参数提取子模型类型。
// 直接读描述符的方法签名（Rel[T].LoadedPtr() *T、RelMany[T].All() []T），
// 不依赖子模型是否已注册——关联可以先于子模型 Register。
func inferChildType(rf fieldInfo) reflect.Type {
	ft := rf.ownerType.FieldByIndex(rf.path).Type
	pt := reflect.PointerTo(ft)
	if m, ok := pt.MethodByName("LoadedPtr"); ok {
		return m.Type.Out(0).Elem()
	}
	if m, ok := pt.MethodByName("All"); ok {
		return m.Type.Out(0).Elem()
	}
	return nil
}

// Lookup 查询某父类型 + 字段名的 RelMeta。
func Lookup(parentType reflect.Type, fieldName string) *RelMeta {
	mu.RLock()
	defer mu.RUnlock()
	return registry[regKey{parentType, fieldName}]
}

// AllRelations 返回某父类型的全部关联（用于 Preload 嵌套）。
func AllRelations(parentType reflect.Type) []*RelMeta {
	mu.RLock()
	defer mu.RUnlock()
	var out []*RelMeta
	for k, v := range registry {
		if k.parent == parentType {
			out = append(out, v)
		}
	}
	return out
}

// 辅助
func hasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}
