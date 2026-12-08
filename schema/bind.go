package schema

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/sth4me/fusion/meta"
)

// DiffKind 描述模型与数据库 schema 之间的差异类型。
type DiffKind string

const (
	// DiffTableMissing：模型对应的表在 Catalog 里找不到（没有内省，或库里确实没有）。
	DiffTableMissing DiffKind = "table_missing"
	// DiffMissingColumn：数据库有该列但模型没有（可能漏写字段或表新增了列）。
	DiffMissingColumn DiffKind = "missing_column"
	// DiffModelExtraColumn：模型有该字段但数据库没有（模型多写了字段或表缺列）。
	DiffModelExtraColumn DiffKind = "model_extra_column"
	// DiffPKMismatch：主键集合不一致（顺序或数量不同）。
	DiffPKMismatch DiffKind = "pk_mismatch"
	// DiffNullableMismatch：数据库列允许 NULL，模型却用非指针的 Col[T] 接收。
	// 读到 NULL 时字段被置为零值，与真实的零值无法区分。只在 Options.Nullable 开启时比对。
	DiffNullableMismatch DiffKind = "nullable_mismatch"
)

// Diff 描述一处模型与 schema 的不一致。
type Diff struct {
	Table  string // 表名
	Kind   DiffKind
	Detail string // 人类可读细节
	Model  string // 模型类型名（如 fusion_test.User）
	Column string // 涉及列名（适用时）
}

// Options 控制 Bind 的比对项。零值只做结构比对（列集合、主键），与历史行为一致。
type Options struct {
	// Nullable 开启可空性比对（DiffNullableMismatch）。
	//
	// 默认不开：业务上保证有值的可空列很常见，把它算进差异会让启动期的 MustBind 直接 panic。
	// 确实想抓“NULL 被静默读成零值”的模型时再打开，配合 BindWith / MustBindWith 使用。
	Nullable bool
}

// Bind 比较已注册模型（meta.TableOf）与数据库内省结果（Catalog），返回所有差异。
// 空 Diff 切片表示完全一致。表在 Catalog 中不存在返回一个 DiffTableMissing 差异。
//
// 用法：
//
//	cat, _ := fusion.LoadSchema(ctx, db, dialect.SQLiteDialect, "users")
//	diffs := schema.Bind(cat, Users)
//	if len(diffs) > 0 { /* 漂移，可选 panic / log */ }
func Bind(cat *Catalog, tab meta.TableOf) []Diff {
	return BindWith(cat, tab, Options{})
}

// BindWith 同 Bind，并按 opts 追加比对项（如可空性）。
func BindWith(cat *Catalog, tab meta.TableOf, opts Options) []Diff {
	mm := tab.ModelMeta()
	st := cat.Table(mm.Table)
	var diffs []Diff
	if st == nil {
		diffs = append(diffs, Diff{
			Table:  mm.Table,
			Kind:   DiffTableMissing,
			Detail: fmt.Sprintf("table %q not found in catalog (not introspected?)", mm.Table),
			Model:  mm.Type.String(),
		})
		return diffs
	}

	// 1. 模型字段 → 列；同时建 db 列集合用于反向检查
	dbCols := map[string]bool{}
	for _, c := range st.Columns {
		dbCols[c.Name] = true
	}
	for _, f := range mm.Fields {
		if f.IsRelation {
			continue // 关联字段不是物理列
		}
		if !dbCols[f.Column] {
			diffs = append(diffs, Diff{
				Table:  mm.Table,
				Kind:   DiffModelExtraColumn,
				Detail: fmt.Sprintf("model field %q maps to column %q which does not exist in DB", f.FieldName, f.Column),
				Model:  mm.Type.String(),
				Column: f.Column,
			})
		}
	}
	// 反向：DB 列 → 模型字段
	modelCols := map[string]bool{}
	for _, f := range mm.Fields {
		if f.IsRelation {
			continue
		}
		modelCols[f.Column] = true
	}
	for _, c := range st.Columns {
		if !modelCols[c.Name] {
			diffs = append(diffs, Diff{
				Table:  mm.Table,
				Kind:   DiffMissingColumn,
				Detail: fmt.Sprintf("DB column %q has no corresponding model field", c.Name),
				Model:  mm.Type.String(),
				Column: c.Name,
			})
		}
	}

	// 2. 主键集合比对
	modelPK := modelPrimaryKeySet(mm)
	if !sameStringSet(modelPK, st.PrimaryKey) {
		diffs = append(diffs, Diff{
			Table:  mm.Table,
			Kind:   DiffPKMismatch,
			Detail: fmt.Sprintf("model PK %v vs DB PK %v", modelPK, st.PrimaryKey),
			Model:  mm.Type.String(),
		})
	}

	// 3. 可空性（可选）：只报“有损”的方向——数据库列允许 NULL，模型却用非指针的 Col[T] 接收。
	//    反方向（模型用 *T、列 NOT NULL）无害，不报。
	if opts.Nullable {
		for i := range mm.Columns {
			f := &mm.Columns[i]
			if f.IsSoftDelete || f.IsPrimaryKey {
				// deleted_at：NULL 表示未删除，本来就该是可空列；
				// 主键不可能为 NULL（SQLite 的 INTEGER PRIMARY KEY 在 PRAGMA table_info 里 notnull=0，是假阳性）。
				continue
			}
			c := st.Column(f.Column)
			if c == nil || !c.Nullable {
				continue
			}
			if modelColumnNullable(mm.Type.FieldByIndex(f.IndexPath).Type) {
				continue
			}
			diffs = append(diffs, Diff{
				Table: mm.Table,
				Kind:  DiffNullableMismatch,
				Detail: fmt.Sprintf("DB column %q is nullable but model field %q is %s (NULL is read as the zero value; use col.Col[*T] to tell them apart)",
					f.Column, f.FieldName, mm.Type.FieldByIndex(f.IndexPath).Type.String()),
				Model:  mm.Type.String(),
				Column: f.Column,
			})
		}
	}

	return diffs
}

// modelColumnNullable 报告字段类型是否用指针表示可空（col.Col[*T]）。
// 只对 col.Col[…] 下结论；其它字段类型（如 col.Json）不参与比对。
func modelColumnNullable(t reflect.Type) bool {
	s := t.String()
	if !strings.HasPrefix(s, "col.Col[") {
		return true
	}
	return strings.HasPrefix(s, "col.Col[*")
}

// modelPrimaryKeySet 返回模型的所有 IsPrimaryKey 列名（保持声明顺序）。
func modelPrimaryKeySet(mm *meta.ModelMeta) []string {
	var out []string
	for _, f := range mm.Fields {
		if f.IsPrimaryKey {
			out = append(out, f.Column)
		}
	}
	return out
}

// sameStringSet 判断两切片是否含相同元素（顺序不敏感）。
func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := map[string]int{}
	for _, s := range a {
		set[s]++
	}
	for _, s := range b {
		set[s]--
		if set[s] < 0 {
			return false
		}
	}
	return true
}
