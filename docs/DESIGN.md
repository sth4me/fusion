# fusion — 泛型 ORM 设计文档

> 状态：已实施（阶段 0–3、5 落地；阶段 4 改为反向路线；加固决策见「十」）
> 最后更新：2026-12-07
> Go 版本：1.27（go.mod `go 1.27.0`；Engine 的查询/写入入口是泛型方法）

---

## 一、项目目标与约束

### 目标
- 尽可能使用 Go 泛型，减少硬编码
- 尽量不使用代码生成
- 最终兜底允许 Raw SQL
- 支持 PostgreSQL / MySQL / SQLite（抽象需满足三者，未来可扩充）

### 硬约束（Go 泛型方法边界）
- **Go 1.27**：具体类型可以有泛型方法——`engine.From(Users)`、`engine.Insert(Users, &u)` 都是方法，取代了 Go 1.26 时期的 `EFrom/EInsert/…` 顶层函数（已移除）
- **interface 仍不能声明泛型方法**。这意味着承载泛型方法的 builder（`Query[T]`、`Inserter[T]`…）必须是具体类型，不能放进 interface 定义；可抽象的是它们共用的执行器接口（`query.QueryExecer`）与列描述符接口（`expr.ColumnRef`）

---

## 二、核心设计决策（经多轮权衡确定）

### 决策 1：字段方案 — 全字段包装（X 方案）

**结论**：所有字段用 `orm.Col[T]`，关联用 `orm.Rel[T]`/`orm.RelMany[T]`。字段即带元数据的描述符。

#### 决策推理过程

经过对四个方案的对比，最终选择全字段包装。核心论据：

| 维度 | 全包装 X | 只包装关联 Y | 全普通结构体 Z | Column内嵌(早期方案) |
|---|---|---|---|---|
| 模型负担 | 字段全包装 | 普通+关联混合 | 纯结构体 | 字段全包装 |
| 读写税 | Get/Set（赋值/比较/运算/传参） | 仅关联 Get | 零 | Get/Set |
| 关联 nil 二义 | 根治（状态入类型） | 根治 | 靠侧表+Loaded() | 根治 |
| 忘 Preload panic | 根治（明确错误） | 根治 | Debug 警告 | 根治 |
| 值类型空壳陷阱 | 根治（结构消除） | 根治 | 靠纪律强制指针 | 根治 |
| 字段引用样板 | 显著简化（字段即描述符） | 关联简化 | var u/Ref[T]() | 显著简化 |
| 关联声明隐式 | 根治（类型可见） | 根治 | 翻注册文件 | 根治 |
| 元数据基础设施 | 字段即元数据 | 混合 | 指针→偏移→查表+侧表 | 字段即元数据 |
| JSON/sql/序列化 | 全自动透明 | 普通+关联透明 | 无需 | 全自动透明 |

#### 关键认知修正
- 早期否定 Column[T] 的论证"主流 ORM 都不用"是诉诸权威，无效。真实原因是那些 ORM 诞生在泛型之前。
- Column[T] 的弱点里，**JSON/sql/序列化/打印可通过实现标准接口全自动透明**；真正不可弥补的只有 **Get/Set**（赋值/比较/运算/传参）。
- Get/Set 本质是把 Java/C# 的 getter/setter 显式化，不是额外负担。
- 全包装用 Get/Set 一个代价，换掉了 Z 方案的 4 个痛点 + 2 块复杂基础设施（侧表、偏移查表），工程上更干净。

#### X 方案根除的痛点
1. 关联 nil 二义（未加载 vs 无关联）→ 状态入类型，`Loaded()`/`IsNil()` 明确区分
2. 忘 Preload 直接用关联 → `Get()` 返回 `ErrNotLoaded`，明确错误而非 panic
3. 值类型空壳陷阱 → 包装类型让"关联必须是包装"成为唯一可能
4. 字段引用样板 → 字段即描述符，无需 `var u User` / `orm.Ref[T]()`
5. 关联声明隐式 → `orm.Rel[T]` 类型签名即可见，无需翻注册文件

#### X 方案消灭的基础设施（Z 方案需要）
- 指针→偏移→元数据查表
- 侧表 `map[偏移]bool` 管理加载状态

### 决策 2：WHERE — 仅接受表达式

**结论**：`Where` 只接受 `Expr`；多次调用按 **AND 叠加**（等价于 `Where(c1.And(c2))`）。布尔逻辑（OR/优先级）由表达式构建器负责，AND/OR 优先级由表达式树结构显式表达。

**推理**：`Where(c1).Where(c2)` 的调用形式与主流 ORM（GORM/ent）一致，符合"条件式叠加过滤"的心智模型。若多次调用是"覆盖"语义，链式叠加会静默丢条件（不报错、无警告，结果集悄悄变宽）——2026-08 挂单列表因此返回了非 held 状态的行。OR 等复杂逻辑仍需显式 `Expr.Or` 表达，防止隐式 AND 与 OR 混用产生歧义。

> 待深入讨论（用户提出）：表达式树如何判定优先级、自动加括号。见「待讨论事项」#1。

### 决策 3：字段引用 — 字段即描述符方法链

**结论**：字段本身就是描述符，`Users.Name.Eq("x")` 方法链。原型 `var Users = orm.Register[User]()` 全局一次。

### 决策 4：灵活 Join — 字段描述符做 ON + 投影

**结论**：
- ON 条件：`Users.Proto.DeptID.EqCol(Depts.Proto.ID)`（字段方法，类型安全，编译期校验列类型一致）
- 投影：`Users.Proto.Name.As("user_name")`（字段方法），别名对应投影结构体的列名（蛇形字段名或 `db` tag）
- 结果承载：投影结构体（普通 Go 字段或带 Col，**不必 Register**），不污染原模型
- 同名列消歧：别名由调用方在 `.As(...)` 里显式给出；有 JOIN 时主表即使没起别名也用表名限定列引用（`"users"."id"`），避免与连接表同名列歧义；自连接用 `Users.As("u")` 的别名视图引用
- WHERE/ON 共用 Expr 机制

**职责边界**：通用 Join 只做投影；整模型加载由关联 Preload 覆盖。

### 决策 5：关联声明 — 指针注册（0 tag）

**结论**：用类型安全函数注册关联，模型零 tag，字段名自由。

**三个方案对比**：
- tag 字符串：每关联写 tag，重命名不安全，违反"少用 tag"
- 命名约定（XxxID→外键）：零 tag 但字段名被规则绑定（隐式硬编码）
- **指针注册（选定）**：零 tag、字段名自由、重命名编译报错，代价是每关联一行注册函数

### 决策 6：关联状态 — 状态入类型

**结论**：`orm.Rel[T]`/`orm.RelMany[T]` 携带 `loaded bool` + `val`。
- `Loaded()` 显式查加载状态
- `Get()` 未加载返回 `ErrNotLoaded`
- `IsNil()` 区分"加载了但无关联"vs"未加载"

### 决策 7：默认不查关联

**结论**：不 Preload 绝不多发 SQL。与声明方式无关的独立默认行为。Preload 用 IN 批量策略避免 N+1。

### 决策 8：元数据初始化 — 显式 Register

**结论**：`orm.Register[T]("table")` 显式注册。X 方案下注册是字段描述符生效的前提，故为推荐前置。Register 同时承担表名定制、命名策略、启动 Schema 校验、预热。

### 决策 9：方言 — Dialect 接口抽象

**结论**：`Dialect` 接口（占位符/RETURNING/UPSERT/LIMIT/类型映射/标识符引用）。先 PostgreSQL，MySQL/SQLite 同接口。

---

## 三、字段描述符核心类型设计

```go
// 普通字段描述符
type Col[T any] struct {
    meta *FieldMeta   // 列名、表别名、类型信息（注册时填充）
    val  T            // 实际值（实例数据）
    set  bool         // 是否被赋值过（用于 UPDATE 局部更新）
}
// 比较/排序方法（返回 Expr/Order）：Eq/Gt/Lt/Gte/Lte/Ne/In/Like/IsNull/EqCol/Asc/Desc
// 透明接口：MarshalJSON/UnmarshalJSON、sql.Scanner/driver.Valuer、Stringer/GoStringer
// 访问：Get() T、Set(v T)、IsZero() bool

// 单值关联描述符
type Rel[T any] struct {
    meta   *RelMeta   // 关系类型、外键、引用键
    val    *T         // 加载后的值
    loaded bool       // 是否被 Preload 加载
}
// 方法：Loaded() bool、IsNil() bool、Get() (*T, error)、MustGet() *T

// 集合关联描述符
type RelMany[T any] struct {
    meta   *RelMeta
    val    []T
    loaded bool
}
// 方法：Loaded() bool、All() ([]T, error)、Len() int
```

---

## 四、完整 API 形态示例

```go
// ===== 模型：字段全包装（列可以声明在嵌入的普通结构体里）=====
type Base struct {
    ID        col.Col[int64]
    CreatedAt col.Col[time.Time]
}
type User struct {
    Base                         // mixin：ID / CreatedAt 展开为普通列
    Name      col.Col[string]
    Nickname   col.Col[*string]  // 可空：nil = NULL
    DeptID    col.Col[int64]
    Dept      rel.Rel[Dept]
    Posts     rel.RelMany[Post]
}

// ===== 注册（全局一次；同一类型多次注册必须用一致的表名）=====
var Users = fusion.Register[User]("users")
var Depts = fusion.Register[Dept]("depts")
var Posts = fusion.Register[Post]("posts")

// ===== 关联声明（回调式取字段，类型安全，集中可见）=====
func init() {
    fusion.BelongsTo(
        func(u *User) any { return &u.Dept },   // 关联字段
        func(u *User) any { return &u.DeptID },  // 外键（在父表）
        func(d *Dept) any { return &d.ID })      // 引用键
    fusion.HasMany(
        func(u *User) any { return &u.Posts },
        func(p *Post) any { return &p.UID },     // 外键（在子表）
        func(u *User) any { return &u.ID })
}

// ===== 查询 =====
users, _ := fusion.From(Users, db).
    Where(Users.Proto.Name.Eq("alice")).     // 多次 Where 按 AND 叠加
    Where(Users.Proto.Age.Gt(18)).
    OrderBy(Users.Proto.Age.Desc()).
    Limit(10).
    Preload("Dept").                         // 默认不查关联，显式才查
    Preload("Posts.Comments").               // 嵌套：每一层一次 IN 批量
    All(ctx)
fmt.Println(users[0].Name.Get())             // 显式 Get

// ===== 写入 =====
u := &User{}
u.Name.Set("bob")
fusion.Insert(Users, db, u).Exec(ctx)         // 只插 Set 过的列；自增主键回填进 u.ID
users[0].Age.Set(20)
fusion.Update(Users, db, &users[0]).ExpectAffected(1).Exec(ctx)   // 未设 Where → 按主键更新

// ===== 灵活 Join + 投影 =====
type UserDeptView struct {
    UserName string  `db:"user_name"`
    DeptName *string `db:"dept_name"`        // LEFT JOIN 可能为 NULL
}
var view []UserDeptView                       // 投影结构体不必 Register
fusion.From(Users, db).As("u").
    Join(fusion.LeftJoin, Depts, "d", Users.Proto.DeptID.EqCol(Depts.Proto.ID)).
    Select(Users.Proto.Name.As("user_name"), Depts.Proto.Name.As("dept_name")).
    AllInto(ctx, &view)

// ===== JSON 透明 =====
b, _ := json.Marshal(users[0])                // {"ID":1,"Name":"alice",...}

// ===== Raw 兜底 =====
var raw []User
fusion.Raw(&raw, ctx, db, "SELECT * FROM users WHERE age > $1", 18)
```

---

## 五、Go 版本边界

- **Go 1.27（当前，go.mod `go 1.27.0`）**：具体类型可以有泛型方法。`Engine` 的查询/写入入口因此是方法（`engine.From(Users).Where(...).All(ctx)`），早期 Go 1.26 时期的 `EFrom/EInsert/ETx/…` 顶层函数已移除。
- **interface 仍不能声明泛型方法**：`Query[T]`、`Inserter[T]` 等 builder 都是具体类型，不进 interface；跨类型复用的是执行器接口（`query.QueryExecer`，`fusion.DB` 是它的别名）和列描述符接口（`expr.ColumnRef` / `expr.ColumnNamer`）——类型化的 Upsert、SetExpr、PreloadRel 都靠这两个接口落地，不需要泛型方法。
- 仍是远期可选项：投影多列的元组返回（`Pick2[A,B]`）、带过滤条件的类型安全 Preload（见 §八.8）。

---

## 六、包架构与目录结构

```
fusion/
├── go.mod                          (module github.com/sth4me/fusion, go 1.27.0)
├── fusion.go                       顶层入口：Register[T]、From/Insert/Update/Delete、Raw[T]、Tx、Hook、日志
├── engine.go                       Engine：多库场景的独立引擎（泛型方法：engine.From/Insert/Tx…）
├── ctxexec.go                      事务感知执行器：裸 *sql.DB 自动包装、句柄自带方言与日志配置
├── errors.go                       re-export 的错误哨兵（ErrMissingWhereClause、ErrTxCrossDatabase…）
├── col/                            Col[T]/Json[T]/SoftDelete：字段描述符 + 透明序列化 + 严格扫描
├── rel/                            Rel[T]/RelMany[T]：关联描述符 + Loaded/Get/All + 状态
├── meta/                           FieldMeta(含 IndexPath)/ModelMeta + Register 反射填充 + 缓存 + Analyze
├── expr/                           Expr 节点树(Leaf/And/Or/Not)：同类扁平 + 跨类括号 render
├── query/
│   ├── query.go                    Query[T]：Where/OrderBy/Join/Preload/All/One/Count/Iterate
│   ├── dml.go                      Inserter/Updater/Deleter（Upsert、SetExpr、护栏、批量分组）
│   └── compound.go                 UNION/INTERSECT/EXCEPT
├── builder/                        Expr + Query → (SQL, args)，方言感知渲染（别名映射、软删除过滤）
├── scan/                           rows → []T：按列名路由到字段（支持嵌入结构体）、流式游标
├── dialect/                        Dialect 接口 + postgres/mysql/sqlite 三个实现
├── relation/                       HasMany/BelongsTo/… 注册 + Preload（IN 批量、逐层嵌套）
├── schema/                         反向路线：内省(information_schema/PRAGMA) + Bind 漂移校验 + 外键自动关联
├── tx/                             ctx 事务 + savepoint/reuse 嵌套 + 死锁重试 + 事务感知执行器
├── hook/                           Before/After Create/Update/Delete 回调
├── logging/                        slog 门面 + QueryHook + 敏感列脱敏 + 可粘贴 SQL 的 Debug handler
└── examples/                       各模块端到端示例
```

依赖方向自上而下：`fusion → query/relation/schema → builder/scan → meta/expr/dialect`；`col`/`rel` 只依赖 `meta`/`expr`。没有 `migrate` 包（不做正向迁移，见 §八.5），也没有独立的 `raw` 包（`Raw[T]` 在顶层，复用 scan 层）。

---

## 七、分阶段实施路线

- **阶段 0 — 地基** ✅：col + meta + expr + builder + scan + dialect/postgres + 顶层 Register/From/Raw。
- **阶段 1 — DML 与事务** ✅：Inserter/Updater/Deleter（PG RETURNING + Col.set 局部更新 + Upsert）+ tx + hook。
- **阶段 2 — 方言扩展** ✅：mysql + sqlite，三方言共用同一 Dialect 抽象，实库回归见根包的 `TestRealPG_*` / `TestRealMySQL_*`。
- **阶段 3 — 关联与灵活 Join** ✅：rel + relation（四种关联 + Preload IN + 加载状态）+ query 的 Join/EqCol/投影扫描。
- **阶段 4 — 迁移** ↩ 改道：不做正向迁移（meta→DDL），改为**反向路线**——`schema.Load` 内省 + `Bind` 漂移校验 + `AutoRegisterRelations`（见 §八.5）。
- **阶段 5 — 1.27 增强** ✅ 部分：Engine 泛型方法已启用；Upsert 冲突列类型化已落地（走 `expr.ColumnRef` 接口，不需要泛型方法）。`Pick2[A,B]`、`PreloadFilter` 仍是远期可选项。

---

## 八、待讨论事项（后续接着聊）

> 以下点已确认方向但尚未深入展开，留待后续讨论细化。

### 1. 表达式树优先级与自动括号 —— 已定：同类扁平 + 跨类括号 ✅

**结论**：render 采用**"同类扁平 + 跨类括号"**策略，输出接近手写 SQL 且**完全不依赖 SQL 运算符优先级**，无漏洞。

**节点类型与优先级**（数值仅用于 render 决策，不参与运算）：
| 节点 | 优先级 | 说明 |
|---|---|---|
| `Or` | 1 | 结合最松 |
| `And` | 2 | 比 Or 紧 |
| `Not` | 3 | 一元 |
| `Leaf`（比较/Isnull 等） | 4 | 叶节点 |

**render 规则（两条，无漏洞）**：
1. **同类扁平**：子节点与父节点同类（Or/Or、And/And）→ 不加括号，结合律保证等价
2. **跨类括号**：子节点与父节点不同类，且子节点是组合节点（And/Or）→ 加括号
3. **Not**：操作数为 Leaf → 不括号（`NOT D`）；操作数为组合 → 括号（`NOT (A AND B)`）

**为什么无漏洞**：
- 同类扁平依赖结合律（`(A AND B) AND C ≡ A AND (B AND C)`），数学上严格等价
- 跨类一律括号 → **不依赖 SQL 默认优先级**（AND>OR），每个 And 子树都被括号保护，无论 SQL 引擎优先级如何都不改变语义
- Not 一元运算符与组合操作数的组合，括号消除歧义

**验证示例**：
```
输入树：Or{ And{A,B}, And{C, Not{D} }, E }
输出：  (A AND B) OR (C AND NOT D) OR E
       └同类Or扁平┘ └And跨类括号┘    └Leaf┘
```

| 输入树结构 | 输出 SQL |
|---|---|
| `And{A,B,C,D}`（同类多层） | `A AND B AND C AND D`（扁平无括号） |
| `Or{And{A,B}, C}` | `(A AND B) OR C`（And 跨类括号） |
| `And{A, Or{B,C}}` | `A AND (B OR C)`（Or 跨类括号） |
| `Not{And{A,B}}` | `NOT (A AND B)`（Not+组合括号） |
| `Not{D}` | `NOT D`（Not+Leaf 无括号） |

**用户收益**：构建表达式时**永远不用背诵 AND>OR 优先级**，结构怎么组合，输出就怎么括号化，零思考、零歧义。

**render 实现草案**：
```go
func render(n node, parentKind kind) (sql string, args []any) {
    k := nodeKind(n)
    s, a := renderChildren(n, k)        // 递归子节点，传当前 kind 作为父
    if isCompound(k) && k != parentKind {
        s = "(" + s + ")"               // 跨类组合节点 → 括号
    }
    return s, a
}
```

### 2. Col[T] 取底层值的适配 —— 已定：全局注册 + 字段指针定位 ✅

**结论**：关联用**全局注册函数**，参数为**字段指针**（`*orm.Col[T]` / `*orm.RelMany[T]`），框架反射算偏移定位字段、解析列名与外键关系，元数据存入 Register 时建立的 ModelMeta，**热路径零反射**。

**决策推理**：经多轮探索（注册函数取值 / 模型实现接口 / Table 嵌入 proto / C() 访问器 / FieldRef / 字段类型自带元数据 / tag / 命名约定），确认一个核心矛盾：

> **「模型内声明 + 类型安全 + 无 tag」在 Go 1.26 + 无代码生成下，物理上不可同时满足。**
> - 模型内声明 → 只能用 tag / 命名约定 / 类型参数
> - tag、命名约定均被否决（前者字符串不安全，后者隐式硬编码）
> - 类型参数 Go 1.26 不支持字符串字面量（无法用 `FK["DeptID"]`）
> - 故唯一出路是**脱离模型、全局显式注册**

**已排除的方案**：
- 模型实现 `Relations()` 接口：跨表字段（has_many/m2m 的子表外键）在模型方法体内无法访问；且方法签名绕不开泛型方法限制（1.26 无泛型方法，1.27 不能进 interface）
- Table 嵌入 proto / C() / FieldRef：这些是"字段访问语法"层面的优化，与"声明步骤"这一核心诉求无关，属于技术自嗨，已摒弃

**注册 API 形态（已落地）**：
```go
var Users = fusion.Register[User]("users")
var Posts = fusion.Register[Post]("posts")

// 回调式取字段（一次性，非热路径）
fusion.HasMany(
    func(u *User) any { return &u.Posts },  // 集合字段
    func(p *Post) any { return &p.UID },    // 子表外键
    func(u *User) any { return &u.ID })     // 父主键
fusion.BelongsTo(
    func(u *User) any { return &u.Dept },
    func(u *User) any { return &u.DeptID },
    func(d *Dept) any { return &d.ID })
// 框架调回调拿字段地址 → 按偏移定位字段路径 → 解析列名 + 关系 → 存入 RelMeta
// 子模型、外键所在模型此时可以还没 Register（列名按 db tag / 蛇形字段名解析，子类型从 Rel[T] 的方法签名读出）
```

**已落地的形态**：注册函数的参数是**取字段的回调**，不是字段指针——`fusion.HasMany(func(u *User) any { return &u.Posts }, func(p *Post) any { return &p.UID }, func(u *User) any { return &u.ID })`。框架调用回调拿到字段地址，再在类型上按偏移定位**字段路径**（`FieldMeta.IndexPath`）。回调写的是真实的字段选择器，所以字段可以声明在嵌入的普通结构体（mixin）里，提升字段也能定位。核心原则不变：注册是一次性配置，不在热路径。

### 3. UPDATE 局部更新 —— 已定：set 标志 + Col[*T] 表达 NULL ✅

**结论**：
1. **局部更新靠 `Col.set bool` 标志**：只有被 `.Set()` 过的字段进 SET 子句，避免全量更新误清零值
2. **NULL 用 `Col[*T]` 表达**：nil 即 NULL，非空用 `Col[T]`，类型即语义，底层框架包办转换

#### 决策推理

**局部更新三个陷阱的解法**：

| 陷阱 | 解法 |
|---|---|
| 查出来的实例被误全量更新 | 扫描走**内部路径**（直接写 val，不置 set 标志）；只有用户 `.Set()` 才置 set |
| 零值该不该更新 | **由 set 标志决定，不由值决定**。`.Set(0)` 与 `.Set(18)` 一视同仁（全包装相对普通结构体的优势——能区分"0 是没赋值"还是"赋了 0"） |
| NULL 语义 | `Col[*T]` 表达 NULL |

**NULL 语义的关键决策**：经确认，Go 类型系统**无法阻止**用户定义 `Col[*T]` 指针类型。既然阻止不了，则**拥抱它**——让 `Col[*T]` 成为表达 NULL 的官方方式，框架原生支持。

选型为**哲学 1（NULL 是字段的类型属性，不是值的操作）**：
- `Col[T]` 非空，永远不能 NULL
- `Col[*T]` 可空，nil 即 NULL
- 两者都是 `Col[?]`，API 体验完全统一（都走 Get/Set）
- 精确匹配 SQL 的列约束语义（NULL 约束是 schema 属性）

排除的方案：
- 值类型 `Col[T]` + `SetNull()`：非空字段也带 null 标志位（冗余），Get 无法区分零值与 NULL，与 SQL 列约束语义冲突
- 专用 `Null[T]`：字段类型不统一（Col[T] vs Null[T]）

#### API 形态

```go
type User struct {
    Name     orm.Col[string]    // 非空
    Age      orm.Col[int]       // 非空
    Nickname orm.Col[*string]   // 可空，nil=NULL
}

// 局部更新（只改被 Set 的字段）
u := &users[0]
u.Name.Set("bob")
orm.Update(u).Where(Users.ID.Eq(u.ID.Get())).Exec(ctx)
// SQL: UPDATE users SET name=$1 WHERE id=$2

// 零值也更新（靠 set 标志）
u.Age.Set(0)
orm.Update(u).Exec(ctx)            // 包含 SET age=0

// NULL（Col[*T]）
u.Nickname.Set(nil)
orm.Update(u).Exec(ctx)            // SET nickname=NULL

// 扫描行为：DB NULL → 框架填 nil；DB "bob" → 填 &"bob"
if u.Nickname.Get() != nil { ... } // 用户判 nil 即知是否 NULL
```

**脏标志的完整语义**（`set` 标志只由 `Set`/`MarkSet` 置位，`Reset` 清除）：

| 操作 | 值 | set 标志 |
|---|---|---|
| `Set(v)` | 写入 | ✅ |
| `MarkSet()` | 不变 | ✅（值不是经 Set 写入、却需要参与局部更新时用） |
| `Reset()` | 不变 | ❌（复用对象、撤销某字段的 dirty） |
| 从数据库扫描 / `ReturnAll` 回填 | 写入 | ❌（“加载 ≠ 已修改”） |
| `json.Unmarshal` | 写入 | ❌（“解码 ≠ 已修改”：请求体/缓存解码出的模型默认是干净的，要保存哪些字段由调用方 `MarkSet`） |

`Col[T]` 非指针类型读到 NULL 时被置为**零值**（与真实零值无法区分）。这是有损方向，`BindModelWith(..., BindOptions{Nullable: true})` 可以把这种“库列可空、模型非指针”的漂移报出来。

#### 全量更新（可选）

若用户需要全量更新（如批量覆盖），提供显式开关：
```go
fusion.Update(Users, db, u).AllFields().Exec(ctx)   // 忽略 set 标志，全字段写回（主键除外）
```

#### 按主键更新的前置校验

未设 `Where` 时按 target 的主键更新。主键是零值（且没有显式 `Set`）或 NULL 时直接报错——
这种 UPDATE 以前会生成 `WHERE id = 0`，“成功”却影响 0 行，保存丢失得毫无声息。

#### 表达式赋值（原子增减）

```go
// qty = qty - 3，不能在应用层先读后写
fusion.Update(Stocks, db, &s).
    Where(Stocks.Proto.Sku.Eq("a")).
    SetExpr(Stocks.Proto.Qty, expr.Sub(expr.OwnCol(Stocks.Proto.Qty), expr.Literal(3))).
    ExpectAffected(1).Exec(ctx)
```

软删除模型的 UPDATE 自动追加 `WHERE deleted_at IS NULL`（已软删除的行不可见，需要时 `Unscoped()`）。

### 4. 多方言的 UPSERT/RETURNING 差异 —— 已定：API 统一 + Dialect 抹平 ✅

**结论**：
1. **API 层统一**：Insert 回填主键，Upsert 用字段描述符表达冲突目标与更新列，用户感知不到三方差异
2. **Dialect 抹平底层差异**：UPSERT 语法、RETURNING 支持与否由方言渲染决定

#### 决策推理

**问题 A：MySQL 没有 RETURNING 的姿态** → 选**主键回填走 LastInsertId，需要整行时按主键回读**
- 默认只回填主键：PG/SQLite 用 `RETURNING "id"`；MySQL 用 `LastInsertId()`
- 需要数据库生成的其它列（默认值、触发器维护的字段）时显式 `.ReturnAll()`：PG/SQLite `RETURNING` 全列，MySQL 插入后按主键回读
- 批量插入在 MySQL 上如果要逐行回填自增主键，自动退化为逐行插入（多行 INSERT 只拿得到首个自增 ID）
- MySQL 的 Upsert 没有 RETURNING 可用，而 `ON DUPLICATE KEY UPDATE` 的 `LastInsertId` 只有“插入新行”时才等于
  这一行的主键。按受影响行数区分（1 新插入 / 2 更新 / 0 值未变化）又会被 DSN 的 `clientFoundRows=true`
  打乱（值未变化也计 1）。所以**让语句自己带上答案**：没提供整型自增主键时，更新子句最前面追加
  `` `id` = LAST_INSERT_ID(`id`) ``——主键的值不变，但 `LastInsertId` 在三种结果下都等于这一行的主键，
  回填不再依赖受影响行数，`ReturnAll()` + 未提供主键的 Upsert 也因此可用。
  只对整型主键做（`LAST_INSERT_ID(expr)` 遇到字符串主键会直接报错），且调用方的冲突更新给主键赋了值时不追加
  （同一列不能赋值两次，这时退回到按受影响行数判断）。`Dialect` 接口不变，由可选的 `dialect.LastInsertIDPker`
  提供，自定义方言不实现也能工作。

**问题 B：UPSERT 冲突目标与更新列的 API 表达** → 选**字段描述符**
- 冲突目标、更新列都用字段引用（类型安全、零字符串）
- 更新列的值由框架从实体自动取（`col = excluded.col` / `col = VALUES(col)`），用户不关心各方差异
- 需要累加/条件更新时用表达式赋值（`builder.SetExprOf` + `expr.OwnCol` / `expr.ExcludedCol`）

#### 三方差异矩阵

| 能力 | PostgreSQL | MySQL | SQLite |
|---|---|---|---|
| UPSERT 语法 | `ON CONFLICT (col) DO UPDATE` | `ON DUPLICATE KEY UPDATE col=VALUES(col)` | `ON CONFLICT (col) DO UPDATE` |
| 冲突目标 | 必须显式指定 | 隐式（唯一键/主键自动），传入的列只做存在性校验 | 必须显式指定 |
| 冲突即忽略 | `ON CONFLICT DO NOTHING` | ❌ 不支持（`INSERT IGNORE` 语义不等价，调用即报错） | `ON CONFLICT DO NOTHING` |
| RETURNING | ✅ 原生 | ❌ 全系无（MariaDB 10.5+ 有：`dialect.NewMySQL(true)`） | ✅ 3.35+ |
| 占位符 | `$1` | `?` | `?` |

#### API 形态

```go
// Insert：回填自增主键
u := &User{}
u.Name.Set("alice")
fusion.Insert(Users, db, u).Exec(ctx)

// 让数据库默认值/触发器维护的列也回填进实体（只写值，不置 set 标志）
fusion.Insert(Users, db, u).ReturnAll().Exec(ctx)

// Upsert：冲突目标与更新列都用字段描述符
fusion.Upsert(Users, db, &u).
    OnConflictCols(Users.Proto.Email).            // 冲突目标
    DoUpdate(Users.Proto.Name, Users.Proto.Age).  // 冲突时覆盖
    Exec(ctx)

// 表达式赋值（累加）与冲突即忽略
fusion.Insert(Stocks, db, &s).
    OnConflictCols(Stocks.Proto.Sku).
    DoUpdateSet(builder.SetExprOf(Stocks.Proto.Qty,
        expr.Add(expr.OwnCol(Stocks.Proto.Qty), expr.ExcludedCol(Stocks.Proto.Qty)))).
    Exec(ctx)
fusion.Insert(Roles, db, &r).OnConflictCols(Roles.Proto.Code).DoNothing().Exec(ctx) // MySQL 下返回错误
```

`OnConflictCols` 之后必须接一个动作（`DoUpdate` / `DoUpdateSet` / `DoNothing`），否则 Exec 报错。
列名拼错、传了别的表的列、PG 下没给冲突目标，都在发 SQL 之前报出来——MySQL 的 `ON DUPLICATE KEY`
根本不写冲突列，拼错的列名数据库看不见，只能在框架侧拦。

**三方渲染示例**：
- PG：`INSERT INTO users (...) VALUES (...) ON CONFLICT ("email") DO UPDATE SET "name" = excluded."name", "age" = excluded."age"`
- SQLite：同 PG
- MySQL：`INSERT INTO users (...) VALUES (...) ON DUPLICATE KEY UPDATE `name` = VALUES(`name`)`（冲突目标不渲染）。
  没提供自增主键时更新子句最前面多一句 `` `id` = LAST_INSERT_ID(`id`) ``（见问题 A）

**回填规则**（拿不到可靠主键就不回填）：
- `DO NOTHING` 被冲突跳过的行没有返回行：该对象主键保持零值。批量时为了对上“哪一行被跳过”，这种批次会逐行执行
- MySQL 的 Upsert：语句带了 `LAST_INSERT_ID(pk)` 时三种结果（新插入 / 更新 / 值未变化）都回填真实主键；
  没带（调用方的冲突更新给主键赋了值）时只有受影响行数为 1 才回填
- 复合主键里只回填“本次 INSERT 没有提供的、且恰好唯一”的那一列；多个主键列都没提供时无从判断，保持零值
- `LastInsertId` 是一个整数，只回填进整型主键：字符串 / uuid 主键、或表里另有自增列时，它说明的不是主键
- MySQL 上 `ReturnAll` + Upsert 依赖上面的主键回填：语句没带 `LAST_INSERT_ID(pk)` 且没提供主键时，Exec 直接报错

#### Dialect 接口形态

```go
type Dialect interface {
    Placeholder(i int) string                                    // PG:$1  MySQL/SQLite:?
    QuoteIdent(name string) string                               // PG/SQLite:"x"  MySQL:`x`
    QuoteTable(name string) string                               // 可含 schema 前缀
    SupportsReturning() bool                                     // PG/SQLite:true  MySQL:false
    UpsertOnConflict(conflictCols, updateCols []string) string   // ON CONFLICT … DO UPDATE / ON DUPLICATE KEY UPDATE
    UpsertDoNothing(conflictCols []string) string                // ON CONFLICT DO NOTHING；MySQL 返回空串
    ConflictTarget(cols []string) string
    ExcludedRef(col string) string                               // excluded."col" / VALUES(`col`)
}
```

`SupportsReturning()` 决定 Insert 的主键回填路径：true → RETURNING 子句；false → `LastInsertId`（整行回读只在 `ReturnAll` 时做一次）。

接口之外还有一个**可选能力** `dialect.LastInsertIDPker`（`PrependLastInsertID(clause, pk string) string`，由 `*MySQL` 实现）：
`Dialect` 接口本身不变，自定义方言不实现它也能工作，只是 Upsert 的主键回填退回到按受影响行数判断。
接口里没有为它加方法，是因为给接口加方法会让下游自定义的方言实现编译失败。

### 5. 迁移的 schema 比对策略 —— 已定：不做正向迁移，改走反向路线；计划-执行分离的设计存档 ✅

> **状态更新（2026-12）**：正向迁移（Model → DDL）确定**不做**——`Col[T]` 不携带 SQL 类型/长度/约束信息，
> 正向生成有损且需大量人工介入。取而代之的**反向路线已落地**：`fusion.LoadSchema`（内省数据库 → Catalog）
> → `fusion.BindModel` / `MustBind`（模型漂移校验，可选可空性比对）→ `fusion.AutoRegisterRelations`
> （从外键自动注册关联）。数据库是真理：schema 由项目自己的迁移工具管理，fusion 只负责读它、校验模型没漂。
> 下面是当初为正向迁移写下的设计，保留作存档（其中 5.3 的“schema 读取”已在 `schema` 包实现）。

**结论**：迁移采用**计划-执行分离**模式（生成计划 → 用户审核 → 决定执行）。**MVP 不实现迁移**，本节为完整设计计划 + 待决点记录，留待核心模块（查询/关联/DML）完成后再做。

**产品定位**：显式 API 调用或命令行管理（二选一或都做，见待决点 #5.3）。

#### 5.1 设计：计划-执行分离（Plan-Apply）

```go
// 第一步：算 diff，生成计划（不执行）
plan := orm.MigratePlan(db, Users, Posts /* ...所有注册的模型 */)
for _, stmt := range plan.Statements {
    fmt.Println(stmt.Kind)    // Safe / Dangerous / Risk（风险提示）
    fmt.Println(stmt.SQL)     // 将要执行的 SQL
    fmt.Println(stmt.Reason)  // 原因，如 "User 缺少列 Email"
}

// 第二步：用户决定
plan.WriteFile("001_init.sql")              // 只导出脚本，不执行
plan.Apply(ctx)                              // 执行安全项
plan.Apply(ctx, orm.WithDangerous())         // 显式 opt-in 才执行危险项
```

**操作分级**：
- **Safe**：加列、加索引、加表 → 自动进计划，Apply 默认执行
- **Dangerous**：删列、改类型、删表 → 进计划但标记，需 `WithDangerous()` 才执行
- **Risk**：加唯一索引等高风险（可能因脏数据失败）→ 自动插入风险提示步骤

#### 5.2 设计：数据清洗钩子（Before/After）

针对"加唯一索引前需去重"等 DDL 前需 DML 清洗的场景：

```go
plan := orm.MigratePlan(db, Users)

// 在特定步骤前插入自定义清洗逻辑
plan.Before("users_email_unique", func(ctx context.Context, db orm.DB) error {
    _, err := db.ExecContext(ctx, `
        DELETE FROM users WHERE id NOT IN (
            SELECT MIN(id) FROM users GROUP BY email)`)
    return err
})

plan.Apply(ctx)   // 先跑清洗，再建索引
```

**三层架构**：
1. **自动 diff 生成计划**（框架）：安全操作直接进计划，危险操作标记，高风险操作插风险提示
2. **用户介入钩子**（用户）：Before/After 插入自定义 DML（清洗），可跳过/重命名/修改步骤
3. **审核执行**（用户决定）：打印/导出脚本，显式 Apply，危险项 opt-in

#### 5.3 待决点（实现时再定）

1. **管理入口**：显式 API 调用（`orm.MigratePlan(...).Apply()`）vs 命令行工具（`fusion migrate`）vs 两者都做
   - 命令行需额外的脚本版本化机制（编号/时间戳/状态表）
2. **diff 算法的 schema 读取**：需 Dialect 暴露读取实际 schema 的能力
   - PG/MySQL：`information_schema`
   - SQLite：`sqlite_master` / `PRAGMA table_info`
3. **脚本版本化**：若支持版本化，状态记录在哪（专用 `_migrations` 表？），如何处理回滚
4. **类型映射的 diff 判定**：model 的 `Col[int64]` 对应 DB 的 `BIGINT`，类型映射表如何定义，类型不一致是否算 diff（避免 `INT` vs `INTEGER` 这种等价差异误判）
5. **回滚支持**：是否生成 down migration，还是只做单向迁移
6. **改名检测**：删列+加列 vs 改名列（改名应保留数据，diff 算法需提示词匹配）

#### 5.4 实施时机

已由反向路线取代（见本节开头）。若将来确实需要正向迁移，核心模块（查询/关联/DML/事务）仍然优先。

### 6. 事务嵌套（savepoint）的 API 形态 —— 已定：默认模式 + 可覆盖 ✅

**结论**：`orm.Tx` 通过**全局默认事务模式**控制嵌套行为，支持单次调用覆盖。

#### 两种事务模式

| 场景 | TxModeSavepoint | TxModeReuse |
|---|---|---|
| 无外层事务 | BEGIN/COMMIT/ROLLBACK | BEGIN/COMMIT/ROLLBACK（一致） |
| 有外层事务 | SAVEPOINT/RELEASE/ROLLBACK TO（部分回滚） | 复用外层，提交/回滚是 no-op |
| 内层 error | 立即 ROLLBACK TO 当前 savepoint（撤销该单元操作，外层继续） | 不回滚（依赖外层 return err 整体回滚） |

**模式本质**："嵌套时是否支持部分回滚"的策略。savepoint 支持部分回滚，reuse 不支持但更简单。顶层事务两者行为一致。

#### 决策推理

- 用户提供"可设置默认模式，实际执行根据模式来"——即默认模式 + 可覆盖
- savepoint 透明嵌套是最优雅的（API 语义统一为"可独立提交/回滚的工作单元"），但需要用户明确选择（内层失败是否立即撤销），故做成模式
- reuse 模式是最简单常见的（sqlx/GORM 做法），适合不需要部分回滚的场景

#### API 形态

```go
// 1. 设置默认模式（初始化时）
orm.SetDefaultTxMode(orm.TxModeSavepoint)   // 推荐 savepoint 为默认

// 2. 标准调用（用默认模式）
orm.Tx(ctx, func(ctx context.Context) error {
    // ... 业务逻辑
    return nil   // nil→提交/RELEASE，error→回滚/ROLLBACK TO
})

// 3. 单次覆盖（特殊场景）
orm.TxWithMode(ctx, orm.TxModeReuse, func(ctx context.Context) error { ... })
```

#### 部分回滚示例（savepoint 模式）

```go
orm.Tx(ctx, func(ctx) error {              // BEGIN
    err := orm.Tx(ctx, func(ctx) error {   // SAVEPOINT sp1
        orm.Insert(&profile).Exec(ctx)
        return errors.New("oops")
    })                                     // ROLLBACK TO sp1（profile 撤销，事务还活着）
    if err != nil {
        log.Error(err)
        // 外层可选择继续
    }
    orm.Insert(&log).Exec(ctx)
    return nil                             // COMMIT（log 保留，profile 已回滚）
})
```

#### 实现要点

- 事务状态通过 `context.Context` 传递（`orm.Tx` 往 ctx 注入当前事务 + savepoint 计数器）
- 内层 `orm.Tx` 检测 ctx 中已有事务：无 → 开新事务；有 → 按模式决定（SAVEPOINT 或复用）
- savepoint 命名用计数器保证唯一（`sp1, sp2, ...`）

### 7. ManyToMany 的连接表元数据如何提供 —— 已定：连接表强制建模（B）✅

**结论**：m2m 的连接表**强制建模为独立模型**（`orm.Register[JoinModel]`），即使纯 m2m（连接表无额外字段）也建一个只含两个外键的模型。保持 #2 的"字段指针、零字符串"一致性。

**决策推理**：
- m2m 路径是两段：`User ——(左外键)—— JoinTable ——(右外键)—— Post`，比 belongs_to/has_many 多"连接表 + 第二个外键"
- 若连接表用纯表名（思路 A），外键列名必然是字符串（`"user_id"`），破坏 #2 的类型安全原则
- 强制建模（思路 B）是 A 的超集：纯 m2m 时连接表模型只有两个外键字段，带属性时加额外字段；且连接表可独立查询/操作

**注册 API 形态（与 belongs_to/has_many 同构）**：
```go
type UserPost struct {
    UserID orm.Col[int64]
    PostID orm.Col[int64]
    // 纯 m2m 到此为止；带属性时加 Role/CreateAt 等
}
var UserPosts = orm.Register[UserPost]("user_posts")

fusion.ManyToMany(
    func(u *User) any { return &u.Posts },         // 集合字段（回填位置）
    func(j *UserPost) any { return &j.UserID },    // 连接表指向父的外键
    func(j *UserPost) any { return &j.PostID },    // 连接表指向子的外键
    func(u *User) any { return &u.ID },            // 父主键
    func(p *Post) any { return &p.ID },            // 子主键
)
```

**四种关联形态统一**：
| 关联 | 签名模式（每个参数都是 `func(*T) any` 回调） |
|---|---|
| BelongsTo | `(关联字段, 外键[在父表], 引用键)` |
| HasOne | `(关联字段, 外键[在子表], 引用键)` |
| HasMany | `(集合字段, 外键[在子表], 引用键)` |
| ManyToMany | `(集合字段, 连接表左外键, 连接表右外键, 父主键, 子主键)` |

前三个是三元组，m2m 是两个三元组共用集合字段，完全零字符串。

**Preload SQL 形态（IN 批量，避免 N+1）**：
```sql
① SELECT * FROM users WHERE id IN (1,2,3)            -- 主查询（收集全部父 ID）
② SELECT "user_id", "post_id" FROM user_posts
   WHERE "user_id" IN (1,2,3)                        -- 经连接表拿 父ID → 子ID 映射
③ SELECT * FROM posts WHERE "id" IN (10,20,30)       -- 一次查回全部子记录
④ 按 user_id → post_id 组装进对应 user.Posts
```
键超过一批上限（500）时自动分批；连接表/子表是软删除模型时自动过滤已删除行。
嵌套路径（`Preload("Posts.Comments")`）**每一层**只做一次批量：把上一层全部已加载的子对象汇总后查下一层，
查询次数 = 路径长度 + 1，与父元素个数无关。

**额外红利**：连接表建模后，步骤②可用连接表模型做复杂查询（如带 Role 过滤的 m2m），纯表名方案做不到。

### 8. 1.27 泛型方法的增强点 —— 已定：Engine 泛型方法已启用，其余为远期可选项 ✅

**结论**：Go 1.27 已是项目的基线版本，**Engine 的查询/写入入口是泛型方法**（`engine.From(Users)`、
`engine.Insert(Users, &u)`、`engine.Delete(Users)`…），取代了早期 Go 1.26 时期的 `EFrom/EInsert/…` 顶层函数。
当初评估的另外两个增强点里，Upsert 冲突列类型化已经靠 `expr.ColumnRef` 接口落地（不需要泛型方法）；
投影元组与带过滤的 Preload 仍是远期可选项。

#### 决策推理

| 增强点 | 状态 | 理由 |
|---|---|---|
| Engine 入口泛型方法 | ✅ 已落地 | 多库场景不必再写 `EFrom(engine, Users)`，读写入口与全局 API 同形 |
| UPSERT 冲突列类型化引用 | ✅ 已落地 | `OnConflictCols(Users.Proto.Email).DoUpdate(Users.Proto.Name)`——参数类型是 `expr.ColumnRef` / `expr.ColumnNamer` 接口，字段描述符自带类型，不依赖泛型方法 |
| Preload 关联的类型安全声明 | ✅ 已落地 | `PreloadRel(func(u *User) any { return &u.Posts })`：关联名由字段名推出，多个回调依次声明嵌套路径；写错字段名编译期就报错 |
| 投影 SELECT 类型化多列返回（`Select2[A,B]`→`Tuple[A,B]`） | 远期可选 | 自定义结构体（带 `db` 标签）已覆盖投影需求且不必 Register，Tuple 边际收益小；`Select2/3/…N` 需为每个 N 写方法 |
| Preload 带过滤条件的类型安全（`PreloadFilter(field, func(*Child) Expr)`） | 远期可选 | 当前 Preload 无过滤条件；有需求时再做 |

#### 仍然成立的约束

1. **interface 不能声明泛型方法**：`Query[T]`、`Inserter[T]` 是具体类型，不进 interface；可抽象的是执行器接口
   `query.QueryExecer`（`fusion.DB`），mock/测试桩实现它即可
2. 列描述符走接口（`expr.ColumnRef` / `expr.ColumnNamer`），新 API 优先用接口参数而不是泛型方法，避免把 builder 逼成具体类型

#### 升级时机判断标准（针对仍在远期的两项）

- 出现现有 API 无法优雅覆盖的真实需求
- 确认不破坏可测试性（interface 设计不依赖泛型方法）

---

## 十、加固决策（2026-12 回归修复）

这一轮对库做了一次系统性回归，修掉了一批“静默出错”的缺陷，并补了若干护栏。原则：
**只有“以前必然是 bug”的路径才改为默认报错；可能有合法用途的行为做成显式开关**，保证下游项目升级平滑。

1. **DELETE 护栏**：不带条件的 `Delete` 返回 `ErrMissingWhereClause`，不发语句。确实要删全表须显式 `.AllRows()`
   （软删除模型同样受保护——否则一条 `UPDATE … SET deleted_at = now()` 就把全表标记删除了）。
2. **按主键写入的前置校验**：`DeleteByIDs` 必须给全全部主键列（缺列、多出未知列名、值为 nil 都报错）；
   复合主键模型上用 `DeleteByID` 只给首列会报错而不是多删。按主键 UPDATE 时主键为零值/NULL 报错
   （以前生成 `WHERE id = 0`，静默影响 0 行）。
3. **事务归属**：ctx 里的事务记住它属于哪个 `*sql.DB`。传给 `From/Insert/…` 的裸 `*sql.DB` 会被自动包装，
   在 `fusion.Tx` 回调里用同一个 ctx 就走事务（以前裸 `*sql.DB` 的写入会落到事务之外）；事务属于另一个库时
   返回 `ErrTxCrossDatabase`，不会把语句发到别的库的事务连接上。自定义执行器保持原样，事务语义由它自己负责。
4. **批量插入 = N 次单条插入的语义**：各行按“已 Set 的列集合”分组，每组一条多行 INSERT，没 Set 的列由数据库
   默认值填充（以前取并集填 NULL，行里缺一个 `NOT NULL DEFAULT` 列就整批失败）。需要多条语句时整体包在
   事务里（已在事务中则 SAVEPOINT），不会只成功一半。注意：各行列集合不一致时，自增主键按分组顺序分配，
   不再严格等于输入顺序。
5. **Upsert 回填只在可靠时进行**：见 §八.4“回填规则”。MySQL 的 Upsert 没提供整型自增主键时给语句带上
   `LAST_INSERT_ID(pk)`，新插入 / 更新已有行 / 值未变化三种结果都回填这一行的真实主键，不再依赖受影响行数
   （以前更新已有行时主键保持 0；按行数判断在 DSN 开了 `clientFoundRows` 时并不成立）。
6. **Count 的语义**：普通查询返回行数；带 `GROUP BY` / `DISTINCT` 的查询返回组数/去重后的行数
   （以前把投影换成 `COUNT(*)`，返回的是第一组的行数）。
7. **Having 多次调用按 AND 叠加**，与 `Where` 一致（以前是覆盖）。
8. **关联的可见性 = 直接查询的可见性**：关联表是软删除模型时，Preload 自动过滤已删除行；嵌套 Preload 每层一次
   IN 批量（以前对每个父元素各查一遍，是 N+1）；键为 NULL 的父元素得到“已加载、无数据”。
9. **脏标志语义**：见 §八.3 的表格——加载、解码、`ReturnAll` 回填都不置脏。
10. **失败不静默**：自定义 `Valuer` 报错、扫描时的有损转换、构造期的配置错误（未注册的关联名、拼错的列名、
    SQLite 上的 `FOR UPDATE`、`Iterate` 与 `Preload` 同时使用）都返回 error，不再置零、吞掉、静默忽略或发出
    必然失败的 SQL。`[]byte` 列扫描时克隆（驱动的读缓冲会被复用，多行结果的二进制列会互相串数据）。
11. **二进制字段原样存取**：`Col[[]byte]` 写入时原样交给驱动（BLOB / VARBINARY / BYTEA）。以前落到
    “slice → JSON”的兜底分支，写成带引号的 base64 文本，而读回时按原始字节接收——写进去和读回来对不上。
    其它切片 / 映射 / 结构体仍然走 JSON。
12. **日志**：脱敏识别带引号的标识符（fusion 自己生成的 SQL 全是这种形态，以前敏感列的值会明文进日志），
    `INSERT … VALUES` 按列位置映射；QueryHook 的 error 记 Warn 而不是让调用方误以为语句失败；
    Engine 的 logger/慢阈值跟着执行器走，不必再调 `engine.Ctx(ctx)`。
13. **嵌入结构体（mixin）**：模型可以用按值嵌入的普通结构体组织字段（`Base` 里放 `ID`/`CreatedAt`，关联也可以
    放在 mixin 里），框架按字段路径（`FieldMeta.IndexPath`）定位。以指针形式嵌入（`*Base`）不支持，注册时 panic。
14. **opt-in 项**（默认行为不变）：可空性比对 `BindModelWith(…, BindOptions{Nullable: true})`；
    流式读取 `Iterate`；查询副本 `Clone`。

---

## 十一、标量表达式（0.1.1）

下游项目把能收敛的 SQL 都收敛到 fusion 之后，剩下写不出来的集中在几类：条件聚合（`SUM(CASE WHEN …)`）、
按时区分桶（`start_at AT TIME ZONE ?`）、JOIN 导出里的 `COALESCE` / `CASE`、`SET x = CASE …`、带条件的原子扣减、
`UPDATE / DELETE … RETURNING`、`FOR UPDATE SKIP LOCKED`。这一轮把表达式的另一半补齐——**值**的表达式。

### 决策 10：Scalar 与 Expr 分工，Scalar 复用 UpsertValue

**结论**：`expr.Scalar` 是“值”的表达式（类型别名，就是原来的 `UpsertValue`），`expr.Expr` 是“布尔”的表达式。
Scalar 能出现在任何值的位置：投影、GROUP BY / ORDER BY、聚合参数、SET 右值、比较的两端；
`expr.Eq / Ne / Lt / Lte / Gt / Gte / IsNull / IsNotNull` 比较两个 Scalar，得到 Expr。

**推理**：
- `UpsertValue` 从一开始就是“SET 右值的表达式”，接口（`RenderUpsert`）与渲染方式（参数经 Renderer 收集、
  列引用走 `QuoteCol`）和“值的位置”完全一致，只是最初只用在 UPSERT 的 SET 里。换一个正式名字、保留旧名，
  不新增第二套机制。
- 不做链式的运算 API（`.Plus(x).Cast(t)`）：Go 没有运算符重载，函数式的 `expr.Add(a, b)`、`expr.Func("…")`
  与既有的 `expr.Add / Sub / Mul` 一致，也更接近 SQL 的形状。
- `CASE` 用构建器（`Case().When(cond, then).Else(v)` / `CaseOf(operand).WhenValue(v, then)`），因为分支数量不定；
  构建器是值语义的，追加分支返回新值。两种 CASE 不能混用、一个 `When` 都没有就结束 → 构造期 panic。
- 函数名、CAST 的类型名只接受标识符字符；拼 SQL 进名字里在构造期就拦下。

### 决策 11：列引用只在渲染时解析——标量表达式因此与别名无关

**结论**：`expr.OwnCol(col)` 存的是稳定的 `表名.列名`，渲染时才由 builder 的 renderer 换成别名、加引号。
同一个表达式值可以用在任意别名映射下（`From(O).As("o").Join(…, "c", …)`），不需要知道查询起了什么别名。

**推理**：这是决策 1 / 3 的延续——表达式值不可变、与具体查询解耦。实库回归里同一段 JOIN 导出表达式在
“不起别名（表名限定）”和“起别名 o / c”两种映射下结果一致。

### 决策 12：原始片段只留“运算”，操作数仍然类型化

**结论**：`expr.RawExpr(sql, args...)`（值）/ `expr.RawPredicate(sql, args...)`（布尔）是一小段原文。
**实参是表达式时在占位符处原地渲染**（不绑定成参数），普通值仍然绑定成参数：

    expr.RawExpr("(? AT TIME ZONE ?)::date", expr.OwnCol(Apts.Proto.StartAt), tz)
      → ("apts"."start_at" AT TIME ZONE $1)::date

占位符规则：`?` 按顺序；写了 `$N` 就按 PostgreSQL 的位置风格（同一个 `$1` 可重复，`?` 不再当占位符——jsonb 的
`?` 运算符可以直接写）；跳过字符串字面量、带引号的标识符、注释；个数对不上、实参是空表达式 → 构造期 panic。

**推理**：`AT TIME ZONE`、`::`、`->>`、`make_interval(mins => 5)` 这类运算没有跨库的通用写法，为每一种都加一个
类型化构造函数不划算。而整条语句退回 raw SQL 的代价太大——表、别名、JOIN、事务、日志都脱离了 fusion。
“只留运算符本身是原文”把原文压到最小，列引用仍然经过 renderer（别名、引号由 fusion 负责）。

0.1.0 的 `RawExpr` 是逐个替换第一个 `?`：会把字符串字面量里的 `?` 也换掉，`$N` 重复出现时参数错位，个数对不上
要等到执行时才由数据库报错。这一版统一走 `RewritePlaceholders`（CTE 体用的是同一段代码）。

### 决策 13：PostgreSQL 的裸参数补类型；带别名的表达式按别名参与 GROUP BY / ORDER BY

两条都是实库回归里踩出来的 PostgreSQL 行为：

1. `SUM(CASE WHEN status = $1 THEN $2 ELSE $3 END)` 报 `function sum(text) does not exist`：PostgreSQL 推断不出
   “周围没有已知类型”的参数的类型，把整个表达式当成 text（写成 `THEN amount ELSE $2` 就没事）。
   **结论**：函数的实参 / CASE 的结果**全是裸参数**时，按 Go 值的类型逐个补 `CAST(… AS integer)`
   （方言实现可选的 `dialect.ParamTyper`，目前只有 PostgreSQL 实现；MySQL / SQLite 的驱动自带参数类型，SQL 不变）。
   不把 `Literal(1)` 内联成 SQL 字面量：内联会让语句文本随参数值变化，破坏驱动的预编译语句缓存。
2. `SELECT (start_at AT TIME ZONE $1)::date … GROUP BY (start_at AT TIME ZONE $2)::date` 报 42803：PostgreSQL 按
   **语法**判断 SELECT 里的表达式有没有出现在 GROUP BY 里，同一个表达式渲染两次参数编号不同，就不算同一个。
   **结论**：带别名的表达式项在 GROUP BY / ORDER BY 里按别名引用（`GROUP BY day`），三种数据库都支持；
   没起别名时照旧渲染表达式本身（不带参数的表达式不受影响）。只对标量表达式项这么做，普通列 / 聚合的渲染不变。

### 决策 14：RETURNING 能用就用，不能用就明确拒绝

**结论**：`Updater.ReturnAll()`、`Updater.ExecReturning`、`Deleter.ExecReturning` 在三种数据库上是同一套 API：

| | PostgreSQL / SQLite | MySQL |
|---|---|---|
| `Update(...).ReturnAll()` | `UPDATE … RETURNING` 全列，一条语句 | 更新后按主键回读；target 必须带主键，是零值时**在发出 UPDATE 之前**报错 |
| `Update(...).ExecReturning` | 返回所有被更新的行 | 返回 error，不发语句 |
| `Delete(...).ExecReturning` | 返回所有被删的行（软删除是 `UPDATE … RETURNING`） | 返回 error，不发语句 |

**推理**：MySQL 没有办法用一条语句拿回多行，与其静默退化成多次查询（并发下读到的未必还是自己写的那一行），
不如让调用方明确选择。`ReturnAll` 只回填 target 这一行，更新了多行时返回 error（要所有行用 `ExecReturning`）——
否则调用方以为拿到的是“被更新的那一行”，实际是不确定的一行。

### 决策 15：FOR UPDATE SKIP LOCKED

**结论**：`Query.ForUpdateSkipLocked()` 渲染 `FOR UPDATE SKIP LOCKED`（LIMIT 之后）。PostgreSQL 8.1+ /
MySQL 8.0+ / MariaDB 10.6+；SQLite 没有行锁，沿用既有的校验返回 error。
PostgreSQL 上配合 `InSubquery` 可以一条语句认领队列任务：
`UPDATE … WHERE id IN (SELECT … LIMIT 1 FOR UPDATE SKIP LOCKED) RETURNING …`；MySQL 不允许在 UPDATE 的子查询里
引用被更新的表（错误 1093），用“先 `SELECT … FOR UPDATE SKIP LOCKED` 再 UPDATE”。

**推理**：队列认领是下游项目剩余 raw SQL 里“原子子查询”一类的全部；`SKIP LOCKED` 让并发的 worker 各拿到不同的行
而互不等待，这是应用层加锁 / 乐观重试都做不到的。版本要求写进文档而不做运行时探测——方言对象不知道服务器版本
（MySQL 的 `SupportsReturning` 也是同样的处理）。
