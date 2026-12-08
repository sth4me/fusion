package relation

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"reflect"
	"time"

	"github.com/sth4me/fusion/builder"
	"github.com/sth4me/fusion/dialect"
	"github.com/sth4me/fusion/expr"
	"github.com/sth4me/fusion/logging"
	"github.com/sth4me/fusion/meta"
	"github.com/sth4me/fusion/scan"
)

// Execer 是 Preload 执行关联查询所需的接口（与 query.QueryExecer 一致）。
type Execer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// inChunkSize 是 IN (...) 每批的键数上限：SQLite 单条语句最多 32766 个绑定变量，
// PostgreSQL 65535 个，按 500 分批对三种库都留足余量。
const inChunkSize = 500

// Preload 执行关联预加载（IN 批量策略，避免 N+1）。
//
// 对 parent 切片的每个元素，按 rel 的 RelMeta 查询关联数据并回填到关联字段。
// execer 复用查询的执行器（自动事务感知）；d 为方言。
//
// 流程（has_many User→Posts 为例）：
//  1. 收集所有 user 的 RefCol 值（如 user.ID）→ [1,2,3]
//  2. SELECT * FROM <关联表> WHERE <FKCol> IN (1,2,3) → []Post
//  3. 按 post.uid 分组 → map[uid][]Post
//  4. 回填每个 user.Posts（RelMany.SetLoad）
//
// belongs_to 走“反向”：收集父表外键值，查引用表主键 IN，回填单值 Rel。
// m2m 走连接表两段查询。
//
// 关联表是软删除模型时自动过滤已删除行（与直接查询的可见性一致）。
// 键为 NULL 的父元素/子行不参与匹配（NULL = NULL 不成立），对应关联回填为“已加载、无数据”。
//
// parent 必须是切片（[]T 或 *[]T），rel 必须是已注册的 RelMeta。
func Preload(ctx context.Context, execer Execer, d dialect.Dialect, parent any, rm *RelMeta) error {
	rv, err := sliceOf(parent)
	if err != nil {
		return err
	}
	if rv.Type().Elem() != rm.ParentType {
		return fmt.Errorf("fusion: Preload: relation belongs to %s but the slice holds %s", rm.ParentType, rv.Type().Elem())
	}
	if rv.Len() == 0 {
		return nil
	}

	switch rm.Kind {
	case KindHasMany:
		return preloadHasMany(ctx, execer, d, rv, rm)
	case KindHasOne:
		return preloadHasOne(ctx, execer, d, rv, rm)
	case KindBelongsTo:
		return preloadBelongsTo(ctx, execer, d, rv, rm)
	case KindManyToMany:
		return preloadManyToMany(ctx, execer, d, rv, rm)
	}
	return fmt.Errorf("fusion: unknown relation kind %v", rm.Kind)
}

// PreloadPath 按点号路径逐层预加载（如 ["Posts","Comments"] 等价 Preload("Posts.Comments")）。
//
// 每一层把上一层的全部已加载子对象汇总成一个切片，整层只做一次 IN 批量查询——
// 嵌套层数再多，查询次数也只等于路径长度（不是“每个父元素各查一遍”的 N+1）。
//
// 单值关联（Rel[T]）的子对象是散落的指针，这一层会先把它们拷进临时切片、预加载完
// 更深的路径后再整体拷回原对象，对调用方不可见。
func PreloadPath(ctx context.Context, execer Execer, d dialect.Dialect, parent any, path []string) error {
	if len(path) == 0 {
		return nil
	}
	cur, err := sliceOf(parent)
	if err != nil {
		return err
	}
	if cur.Len() == 0 {
		return nil
	}

	var writeBacks []func()
	for i, name := range path {
		elemType := cur.Type().Elem()
		rm := Lookup(elemType, name)
		if rm == nil {
			return fmt.Errorf("fusion: Preload: relation %q not registered on %s", name, elemType)
		}
		if err := Preload(ctx, execer, d, cur.Interface(), rm); err != nil {
			return err
		}
		if i == len(path)-1 {
			break
		}
		next, writeBack := gatherChildren(cur, rm)
		writeBacks = append(writeBacks, writeBack)
		if !next.IsValid() || next.Len() == 0 {
			break
		}
		cur = next
	}
	// 自底向上拷回：深层回填先落到的临时切片，再落到上一层，最后落回调用方的对象。
	for k := len(writeBacks) - 1; k >= 0; k-- {
		writeBacks[k]()
	}
	return nil
}

// gatherChildren 把 cur 各元素上刚回填的关联子对象汇总成一个切片，供下一层批量预加载。
// 返回的 writeBack 把（被更深路径修改过的）切片元素拷回各自的原位置。
func gatherChildren(cur reflect.Value, rm *RelMeta) (reflect.Value, func()) {
	noop := func() {}
	if rm.ChildType == nil {
		return reflect.Value{}, noop
	}
	tmp := reflect.MakeSlice(reflect.SliceOf(rm.ChildType), 0, 8)
	var origs []reflect.Value
	for i := 0; i < cur.Len(); i++ {
		relField := meta.FieldByPath(cur.Index(i), rm.FieldPath).Addr()
		if rm.FieldIsRelMany {
			res := relField.MethodByName("LoadedSliceAddr").Call(nil)
			if res[0].IsNil() {
				continue
			}
			ps := res[0].Elem() // []T，元素可写
			for j := 0; j < ps.Len(); j++ {
				tmp = reflect.Append(tmp, ps.Index(j))
				origs = append(origs, ps.Index(j))
			}
			continue
		}
		res := relField.MethodByName("LoadedPtr").Call(nil)
		if res[0].IsNil() {
			continue
		}
		p := res[0].Elem() // *T 解引用，可写
		tmp = reflect.Append(tmp, p)
		origs = append(origs, p)
	}
	if len(origs) == 0 {
		return tmp, noop
	}
	return tmp, func() {
		for k, orig := range origs {
			orig.Set(tmp.Index(k))
		}
	}
}

// sliceOf 把 parent（切片或指向切片的指针）解成切片 Value（元素可寻址、可写）。
func sliceOf(parent any) (reflect.Value, error) {
	rv := reflect.ValueOf(parent)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return reflect.Value{}, fmt.Errorf("fusion: Preload requires a slice, got nil")
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Slice {
		return reflect.Value{}, fmt.Errorf("fusion: Preload requires a slice, got %s", rv.Kind())
	}
	return rv, nil
}

// tableOf 取关联涉及模型的注册元数据，未注册给出明确错误。
func tableOf(rt reflect.Type, role string) (meta.TableOf, error) {
	if rt == nil {
		return nil, fmt.Errorf("fusion: Preload: %s model type is not resolved", role)
	}
	tab := meta.Lookup(rt)
	if tab == nil {
		return nil, fmt.Errorf("fusion: Preload: %s model %s not registered (call fusion.Register first)", role, rt)
	}
	return tab, nil
}

// sqlValuer 是 col.Col 等字段描述符的取值接口（与 meta.fieldValuer 一致，本地声明避免依赖 col 包）。
type sqlValuer interface {
	SQLValue() (any, error)
}

// colValue 读取结构体 str 上 path 所指列字段的 SQL 值（nil 表示 NULL）。
func colValue(strct reflect.Value, path []int) (any, error) {
	fv := meta.FieldByPath(strct, path)
	if !fv.CanAddr() {
		return nil, fmt.Errorf("fusion: Preload: column at path %v on %s is not addressable", path, strct.Type())
	}
	sv, ok := fv.Addr().Interface().(sqlValuer)
	if !ok {
		return nil, fmt.Errorf("fusion: Preload: field at path %v on %s is not a col.Col field", path, strct.Type())
	}
	return sv.SQLValue()
}

// keyOf 是 colValue + 归一化：返回可作 map key 的值，NULL 返回 nil。
func keyOf(strct reflect.Value, path []int) (any, error) {
	v, err := colValue(strct, path)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	return normalizeKey(v), nil
}

// collectKeys 读取切片每个元素上 path 所指列的值，去重后作为 IN 的参数（NULL 跳过）。
func collectKeys(rv reflect.Value, path []int) ([]any, error) {
	seen := map[any]bool{}
	out := make([]any, 0, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		v, err := colValue(rv.Index(i), path)
		if err != nil {
			return nil, err
		}
		if v == nil {
			continue
		}
		k := normalizeKey(v)
		if !seen[k] {
			seen[k] = true
			out = append(out, v)
		}
	}
	return out, nil
}

// normalizeKey 把键值归一化为可比较的 map key：父侧的键来自 Col[T].SQLValue()（Go 类型），
// 子侧/连接表的键可能来自驱动（int32/int64/[]byte…），两边必须落到同一种表示才能对上。
func normalizeKey(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int:
		return int64(x)
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case uint:
		return uintKey(uint64(x))
	case uint8:
		return int64(x)
	case uint16:
		return int64(x)
	case uint32:
		return int64(x)
	case uint64:
		return uintKey(x)
	case float32:
		return float64(x)
	case float64:
		return x
	case []byte:
		return string(x)
	case string, bool, time.Time:
		return x
	}
	return fmt.Sprintf("%T:%v", v, v)
}

func uintKey(u uint64) any {
	if u <= math.MaxInt64 {
		return int64(u)
	}
	return u
}

// preloadHasMany：has_many（如 User→Posts）。
func preloadHasMany(ctx context.Context, execer Execer, d dialect.Dialect, rv reflect.Value, rm *RelMeta) error {
	childTab, err := tableOf(rm.ChildType, "child")
	if err != nil {
		return err
	}
	parentKeys, err := collectKeys(rv, rm.RefPath)
	if err != nil {
		return err
	}
	if len(parentKeys) == 0 {
		markMany(rv, rm)
		return nil
	}
	children, err := queryIN(ctx, execer, d, childTab, rm.FKCol, parentKeys)
	if err != nil {
		return err
	}
	// 按子表外键分组
	groups := map[any][]reflect.Value{}
	for i := 0; i < children.Len(); i++ {
		c := children.Index(i)
		k, err := keyOf(c, rm.FKPath)
		if err != nil {
			return err
		}
		if k == nil {
			continue
		}
		groups[k] = append(groups[k], c)
	}
	for i := 0; i < rv.Len(); i++ {
		elem := rv.Index(i)
		k, err := keyOf(elem, rm.RefPath)
		if err != nil {
			return err
		}
		setLoadMany(meta.FieldByPath(elem, rm.FieldPath).Addr(), groups[k])
	}
	return nil
}

// preloadHasOne：has_one（如 User→Profile，外键在 profile）。
func preloadHasOne(ctx context.Context, execer Execer, d dialect.Dialect, rv reflect.Value, rm *RelMeta) error {
	childTab, err := tableOf(rm.ChildType, "child")
	if err != nil {
		return err
	}
	parentKeys, err := collectKeys(rv, rm.RefPath)
	if err != nil {
		return err
	}
	if len(parentKeys) == 0 {
		markSingle(rv, rm)
		return nil
	}
	children, err := queryIN(ctx, execer, d, childTab, rm.FKCol, parentKeys)
	if err != nil {
		return err
	}
	byKey := map[any]reflect.Value{}
	for i := 0; i < children.Len(); i++ {
		c := children.Index(i)
		k, err := keyOf(c, rm.FKPath)
		if err != nil {
			return err
		}
		if k == nil {
			continue
		}
		if _, exists := byKey[k]; !exists {
			byKey[k] = c
		}
	}
	for i := 0; i < rv.Len(); i++ {
		elem := rv.Index(i)
		k, err := keyOf(elem, rm.RefPath)
		if err != nil {
			return err
		}
		setLoadSingle(meta.FieldByPath(elem, rm.FieldPath).Addr(), rm.ChildType, byKey[k])
	}
	return nil
}

// preloadBelongsTo：belongs_to（如 User→Dept，外键在父表 user.dept_id）。
func preloadBelongsTo(ctx context.Context, execer Execer, d dialect.Dialect, rv reflect.Value, rm *RelMeta) error {
	refTab, err := tableOf(rm.RefOwner, "reference")
	if err != nil {
		return err
	}
	parentKeys, err := collectKeys(rv, rm.FKPath)
	if err != nil {
		return err
	}
	if len(parentKeys) == 0 {
		markSingle(rv, rm)
		return nil
	}
	children, err := queryIN(ctx, execer, d, refTab, rm.RefCol, parentKeys)
	if err != nil {
		return err
	}
	byKey := map[any]reflect.Value{}
	for i := 0; i < children.Len(); i++ {
		c := children.Index(i)
		k, err := keyOf(c, rm.RefPath)
		if err != nil {
			return err
		}
		if k == nil {
			continue
		}
		byKey[k] = c
	}
	for i := 0; i < rv.Len(); i++ {
		elem := rv.Index(i)
		k, err := keyOf(elem, rm.FKPath)
		if err != nil {
			return err
		}
		setLoadSingle(meta.FieldByPath(elem, rm.FieldPath).Addr(), rm.RefOwner, byKey[k])
	}
	return nil
}

// preloadManyToMany：m2m（User→Posts 经 user_posts 连接表）。
func preloadManyToMany(ctx context.Context, execer Execer, d dialect.Dialect, rv reflect.Value, rm *RelMeta) error {
	if rm.JoinMeta == nil {
		return fmt.Errorf("fusion: m2m Preload: missing JoinMeta")
	}
	childTab, err := tableOf(rm.ChildType, "child")
	if err != nil {
		return err
	}
	joinTab, err := tableOf(rm.JoinMeta.JoinType, "join")
	if err != nil {
		return err
	}
	parentKeys, err := collectKeys(rv, rm.RefPath)
	if err != nil {
		return err
	}
	if len(parentKeys) == 0 {
		markMany(rv, rm)
		return nil
	}
	// 1. 连接表：parentKey → []rightKey
	leftToRights, err := queryJoinMap(ctx, execer, d, joinTab, rm, parentKeys)
	if err != nil {
		return err
	}
	// 2. 右键去重后查子表
	rightSet := map[any]bool{}
	var rightKeys []any
	for _, rights := range leftToRights {
		for _, rk := range rights {
			if !rightSet[rk] {
				rightSet[rk] = true
				rightKeys = append(rightKeys, rk)
			}
		}
	}
	byKey := map[any]reflect.Value{}
	if len(rightKeys) > 0 {
		children, err := queryIN(ctx, execer, d, childTab, rm.RefCol, rightKeys)
		if err != nil {
			return err
		}
		for i := 0; i < children.Len(); i++ {
			c := children.Index(i)
			k, err := keyOf(c, rm.RefPath)
			if err != nil {
				return err
			}
			if k == nil {
				continue
			}
			byKey[k] = c
		}
	}
	// 3. 回填：每个父的 RelMany = 其 rightKeys 对应的子记录
	for i := 0; i < rv.Len(); i++ {
		elem := rv.Index(i)
		k, err := keyOf(elem, rm.RefPath)
		if err != nil {
			return err
		}
		var group []reflect.Value
		for _, rk := range leftToRights[k] {
			if c, ok := byKey[rk]; ok {
				group = append(group, c)
			}
		}
		setLoadMany(meta.FieldByPath(elem, rm.FieldPath).Addr(), group)
	}
	return nil
}

// markMany 把切片里所有元素的集合关联标记为“已加载、无数据”。
func markMany(rv reflect.Value, rm *RelMeta) {
	for i := 0; i < rv.Len(); i++ {
		setLoadMany(meta.FieldByPath(rv.Index(i), rm.FieldPath).Addr(), nil)
	}
}

// markSingle 把切片里所有元素的单值关联标记为“已加载、无关联”。
func markSingle(rv reflect.Value, rm *RelMeta) {
	for i := 0; i < rv.Len(); i++ {
		setLoadSingle(meta.FieldByPath(rv.Index(i), rm.FieldPath).Addr(), rm.ChildType, reflect.Value{})
	}
}

// setLoadMany 调用 RelMany[T].SetLoad：group 为 nil 时回填“已加载的空集合”。
// relField 必须是 *RelMany[T]（已取址）。
func setLoadMany(relField reflect.Value, group []reflect.Value) {
	mv := relField.MethodByName("SetLoad")
	if !mv.IsValid() {
		return
	}
	slice := reflect.MakeSlice(mv.Type().In(0), len(group), len(group))
	for i, c := range group {
		slice.Index(i).Set(c)
	}
	mv.Call([]reflect.Value{slice})
}

// setLoadSingle 调用 Rel[T].SetLoad：child 无效值时回填“已加载、无关联”（nil）。
// childType 是子模型类型（Rel.SetLoad 的参数是 *T）。relField 必须是 *Rel[T]（已取址）。
func setLoadSingle(relField reflect.Value, childType reflect.Type, child reflect.Value) {
	mv := relField.MethodByName("SetLoad")
	if !mv.IsValid() {
		return
	}
	if !child.IsValid() {
		mv.Call([]reflect.Value{reflect.Zero(mv.Type().In(0))})
		return
	}
	ptr := reflect.New(childType)
	ptr.Elem().Set(child)
	mv.Call([]reflect.Value{ptr})
}

// queryIN 执行 SELECT <全部列> FROM <表> WHERE <col> IN (…)，返回 []元素类型。
// 键超过一批上限时分多次查询后合并；软删除模型自动过滤已删除行。
func queryIN(ctx context.Context, execer Execer, d dialect.Dialect, tab meta.TableOf, col string, keys []any) (reflect.Value, error) {
	cm := tab.ModelMeta()
	out := reflect.MakeSlice(reflect.SliceOf(cm.Type), 0, len(keys))
	for start := 0; start < len(keys); start += inChunkSize {
		end := min(start+inChunkSize, len(keys))
		where := expr.LeafMulti(col, "IN", keys[start:end]).And(builder.SoftDeleteFilter(cm))
		sqlStr, args := builder.BuildSELECT(cm, builder.SelectQuery{Where: where}, d)
		part, err := runSelect(ctx, execer, sqlStr, args, cm)
		if err != nil {
			return reflect.Value{}, err
		}
		out = reflect.AppendSlice(out, reflect.ValueOf(part))
	}
	return out, nil
}

// rawCol 是只投影单列的投影项（连接表查询只要两列）。
type rawCol string

func (c rawCol) RenderSelect(r expr.Renderer) string { return r.QuoteCol(string(c)) }

// queryJoinMap 查连接表，返回 parentKey → []rightKey（两侧都已归一化）。
func queryJoinMap(ctx context.Context, execer Execer, d dialect.Dialect, joinTab meta.TableOf, rm *RelMeta, parentKeys []any) (map[any][]any, error) {
	cm := joinTab.ModelMeta()
	out := map[any][]any{}
	for start := 0; start < len(parentKeys); start += inChunkSize {
		end := min(start+inChunkSize, len(parentKeys))
		logStart := time.Now()
		where := expr.LeafMulti(rm.JoinMeta.LeftFKCol, "IN", parentKeys[start:end]).And(builder.SoftDeleteFilter(cm))
		sqlStr, args := builder.BuildSELECT(cm, builder.SelectQuery{
			SelectCols: []builder.SelectItem{rawCol(rm.JoinMeta.LeftFKCol), rawCol(rm.JoinMeta.RightFKCol)},
			Where:      where,
		}, d)
		rows, err := execer.QueryContext(ctx, sqlStr, args...)
		if err != nil {
			logging.LogQuery(ctx, logging.QueryInfo{Op: "SELECT", SQL: sqlStr, Args: args, Duration: time.Since(logStart), Err: err})
			return nil, fmt.Errorf("fusion: Preload join query: %w (sql=%s)", err, sqlStr)
		}
		n := 0
		for rows.Next() {
			var lv, rv any
			if err := rows.Scan(&lv, &rv); err != nil {
				rows.Close()
				logging.LogQuery(ctx, logging.QueryInfo{Op: "SELECT", SQL: sqlStr, Args: args, Duration: time.Since(logStart), RowsAffected: int64(n), Err: err})
				return nil, fmt.Errorf("fusion: Preload join query: %w", err)
			}
			n++
			l, r := normalizeKey(lv), normalizeKey(rv)
			if l == nil || r == nil {
				continue
			}
			out[l] = append(out[l], r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			logging.LogQuery(ctx, logging.QueryInfo{Op: "SELECT", SQL: sqlStr, Args: args, Duration: time.Since(logStart), RowsAffected: int64(n), Err: err})
			return nil, fmt.Errorf("fusion: Preload join query: %w", err)
		}
		rows.Close()
		logging.LogQuery(ctx, logging.QueryInfo{Op: "SELECT", SQL: sqlStr, Args: args, Duration: time.Since(logStart), RowsAffected: int64(n)})
	}
	return out, nil
}

// runSelect 执行一条 SELECT 并扫描进 []cm.Type；无论成败都记一条查询日志。
func runSelect(ctx context.Context, execer Execer, sqlStr string, args []any, cm *meta.ModelMeta) (any, error) {
	start := time.Now()
	rows, err := execer.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		logging.LogQuery(ctx, logging.QueryInfo{Op: "SELECT", SQL: sqlStr, Args: args, Duration: time.Since(start), Err: err})
		return nil, fmt.Errorf("fusion: Preload query: %w (sql=%s)", err, sqlStr)
	}
	part, scanErr := scan.AllRaw(rows, cm, cm.Type)
	_ = rows.Close()
	var n int
	if part != nil {
		n = reflect.ValueOf(part).Len()
	}
	logging.LogQuery(ctx, logging.QueryInfo{Op: "SELECT", SQL: sqlStr, Args: args, Duration: time.Since(start), RowsAffected: int64(n), Err: scanErr})
	if scanErr != nil {
		return nil, fmt.Errorf("fusion: Preload query: %w (sql=%s)", scanErr, sqlStr)
	}
	return part, nil
}
