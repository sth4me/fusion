package relation

import (
	"reflect"
	"strings"
	"testing"

	"github.com/sth4me/fusion/col"
	"github.com/sth4me/fusion/meta"
	"github.com/sth4me/fusion/rel"
)

// 本文件是回归测试：字段指针可以落在嵌入结构体（mixin）里，按“字段路径”定位；
// 关联注册不再依赖子模型/外键列是否已 Register。

type rjBase struct {
	ID col.Col[int64]
}

type rjRels struct {
	Posts rel.RelMany[tPost]
}

type rjUser struct {
	rjBase
	rjRels
	Name string // 普通字段：不是列，但同样是结构体字段
}

// rjUnregistered 故意不 Register：验证列名解析与子类型推断都不依赖注册表。
type rjUnregistered struct {
	ID   col.Col[int64]
	UID  col.Col[int64] `db:"owner_id"`
	Tags rel.RelMany[rjTag]
}

// rjTag 同样不 Register。
type rjTag struct {
	ID col.Col[int64]
}

// TestResolveFieldThroughMixin：picker 返回提升字段的指针，解析出的路径要穿过嵌入结构体。
func TestResolveFieldThroughMixin(t *testing.T) {
	owner := reflect.TypeOf(rjUser{})
	cases := []struct {
		name string
		pick any
		want string
		path []int
	}{
		{"column in first mixin", func(u *rjUser) any { return &u.ID }, "ID", []int{0, 0}},
		{"relation in second mixin", func(u *rjUser) any { return &u.Posts }, "Posts", []int{1, 0}},
		{"plain field", func(u *rjUser) any { return &u.Name }, "Name", []int{2}},
		{"embedded struct itself", func(u *rjUser) any { return &u.rjRels }, "rjRels", []int{1}},
	}
	for _, c := range cases {
		ref, err := ResolveField(c.pick)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if ref.Name != c.want || ref.OwnerType != owner {
			t.Errorf("%s: got %s.%s, want %s.%s", c.name, ref.OwnerType, ref.Name, owner, c.want)
		}
		if !reflect.DeepEqual(ref.Path, c.path) {
			t.Errorf("%s: path = %v, want %v", c.name, ref.Path, c.path)
		}
		// 路径必须真的指回那个字段
		if ft := owner.FieldByIndex(ref.Path).Type; ft != ref.FieldType {
			t.Errorf("%s: FieldType %s does not match the field at the path (%s)", c.name, ft, ref.FieldType)
		}
	}
}

// TestResolveFieldErrors：不合法的 picker 返回 error（ResolveField）而不是 panic。
func TestResolveFieldErrors(t *testing.T) {
	cases := map[string]any{
		"not a func":        42,
		"nil":               nil,
		"non-pointer param": func(u tUser) any { return &u.Dept },
		"two params":        func(u *tUser, x int) any { return &u.Dept },
		"no return":         func(u *tUser) {},
		"returns nil":       func(u *tUser) any { return nil },
		"returns value":     func(u *tUser) any { return u.DeptID },
		"returns nil ptr":   func(u *tUser) any { var p *col.Col[int64]; return p },
		"foreign pointer":   func(u *tUser) any { x := 1; return &x },
		"returns the model": func(u *tUser) any { return u },
	}
	for name, pick := range cases {
		if _, err := ResolveField(pick); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// TestRegisterWithoutPriorRegistration：关联注册时子模型、外键所在模型都还没 Register 也能解析出
// 列名与子类型（以前子类型靠“类型名反查注册表”，没注册就是 nil，Preload 到运行期才炸）。
func TestRegisterWithoutPriorRegistration(t *testing.T) {
	ut := reflect.TypeOf(rjUnregistered{})
	if tab := meta.Lookup(ut); tab != nil {
		t.Fatalf("precondition: %s must not be registered in this test", ut)
	}
	rm := HasMany(
		func(u *rjUnregistered) any { return &u.Tags },
		func(g *rjTag) any { return &g.ID },
		func(u *rjUnregistered) any { return &u.UID },
	)
	if rm.ChildType != reflect.TypeOf(rjTag{}) {
		t.Errorf("ChildType = %v, want rjTag (resolved without registration)", rm.ChildType)
	}
	if rm.FKCol != "id" || rm.RefCol != "owner_id" {
		t.Errorf("columns: fk=%q ref=%q, want id / owner_id (db tag honoured)", rm.FKCol, rm.RefCol)
	}
	if !reflect.DeepEqual(rm.RefPath, []int{1}) || !reflect.DeepEqual(rm.FieldPath, []int{2}) {
		t.Errorf("paths: ref=%v field=%v, want [1] / [2]", rm.RefPath, rm.FieldPath)
	}
}

// TestRegisterPanicsOnNonColumnKey：外键/引用键的 picker 必须指向 Col 字段，否则注册期 panic
// （列名解析不出来，这条关联不可能工作）。
func TestRegisterPanicsOnNonColumnKey(t *testing.T) {
	cases := map[string]func(){
		"key points at a relation": func() {
			HasMany(func(u *tUser) any { return &u.Posts }, func(p *tPost) any { return &p.UID }, func(u *tUser) any { return &u.Dept })
		},
		"rel field is a column": func() {
			HasMany(func(u *tUser) any { return &u.DeptID }, func(p *tPost) any { return &p.UID }, func(u *tUser) any { return &u.ID })
		},
		"m2m join key is not a column": func() {
			ManyToMany(func(u *tUser) any { return &u.Posts }, func(j *tUserPost) any { return &j.UserID }, func(j *tUserPost) any { return j }, func(u *tUser) any { return &u.ID }, func(p *tPost) any { return &p.ID })
		},
	}
	for name, fn := range cases {
		func() {
			defer func() {
				r := recover()
				if r == nil {
					t.Errorf("%s: expected a panic at registration", name)
				} else if msg, _ := r.(string); !strings.HasPrefix(msg, "fusion:") {
					t.Errorf("%s: panic message should explain the problem, got %v", name, r)
				}
			}()
			fn()
		}()
	}
}
