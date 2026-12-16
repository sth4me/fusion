# fusion

一个尽可能使用 Go 泛型、减少硬编码、不依赖代码生成的 ORM 库。

## 特性

- **全字段包装**：模型字段用 `col.Col[T]`，编译期类型安全 + 重命名安全，零字符串列名；支持**复合主键**（多 `db:"pk"`）
  和**嵌入结构体**（mixin：`ID`/`CreatedAt` 放在 `Base` 里按值嵌入）
- **关联**：belongs_to / has_one / has_many / many_to_many，Preload IN 批量预加载（避免 N+1），
  支持**点号嵌套**（`Preload("Posts.Comments")`，每层一次查询），或用回调声明（`PreloadRel`，写错字段名编译期报错）
- **写入护栏**：不带条件的 DELETE 被拦截；按主键写入前校验主键；事务只对属于同一个库的语句生效；
  配置错误（拼错的列名、未注册的关联、Valuer 报错）在发 SQL 之前返回 error，不静默置零
- **类型化 Upsert / 原子增减**：`OnConflictCols(...).DoUpdate(...)`、`SetExpr(col, expr)`、`ReturnAll()`
- **标量表达式**：`expr.Case` / `Func` / `Coalesce` / `Cast` / 算术 / 列与列比较，用在 SELECT、GROUP BY、
  HAVING、SET 和 WHERE 的任何位置；`Update` / `Delete` 的 `RETURNING`（`ReturnAll` / `ExecReturning`）、
  `ForUpdateSkipLocked`；没有通用写法的运算只留一小段 `RawExpr` / `RawPredicate`，操作数仍然是类型化的
- **反向迁移**：读数据库 schema 构建运行时元数据（`LoadSchema`），**Bind 校验模型漂移**，
  **从外键自动注册关联**（手动优先，无外键也能用）
- **Engine**：多库场景用 `fusion.New(db, opts...)` 创建独立 Engine（各自方言/logger/事务选项，互不干扰）；
  单库用全局 API 一样方便
- **灵活 JOIN**：类型安全 ON（`EqCol` 跨表）+ 投影结构体（不必 Register）
- **GROUP BY / 聚合 / HAVING / DISTINCT / 窗口函数 / CTE / UNION**：Count/Sum/Avg/Min/Max、
  `RowNumber/Rank/DenseRank/Lag/Lead` + `Over`、递归 CTE、集合复合查询
- **子查询**：EXISTS / NOT EXISTS / IN 子查询，自动 build，参数并入外层
- **事务**：savepoint 透明嵌套（部分回滚）+ reuse 模式；**隔离级别透传** + **死锁自动重试**
- **流式读取**：`Iterate` 逐行处理大结果集，内存中只保留当前行
- **多方言**：PostgreSQL / MySQL / SQLite，方言差异自动抹平；实库回归见下文「测试」
- **日志**：基于 `log/slog`，可桥接 zap/zerolog；QueryHook 拦截 SQL；**敏感字段自动脱敏**（password/token 等列的值在日志中替换为 `***`）
- **JSON 字段**：`col.Json[T]` 包装（jsonb / JSON）
- **Raw 兜底**：`fusion.Raw[T]` / `fusion.Exec` / `fusion.ExecReturning[T]` 原始 SQL，复用扫描器

## 安装

```bash
go get github.com/sth4me/fusion@latest
```

版本按 Go 模块的语义化版本打 tag（从 `v0.1.0` 起），变更记录见 [CHANGELOG.md](CHANGELOG.md)。
需要锁定版本时把 `@latest` 换成具体的 tag（如 `@v0.1.0`）。

## 快速开始

```go
package main

import (
    "context"
    "fmt"
    "log/slog"
    "os"
    "time"

    "github.com/sth4me/fusion"
    "github.com/sth4me/fusion/col"
    "github.com/sth4me/fusion/dialect"
    _ "modernc.org/sqlite"
)

type Base struct {
    ID        col.Col[int64]      // 声明在嵌入结构体里：展开为普通列 id
    CreatedAt col.Col[time.Time]
}

type User struct {
    Base
    Name  col.Col[string]
    Age   col.Col[int]
    Email col.Col[*string]  // 可空字段，nil = NULL
}

func main() {
    db, wrapped, err := fusion.Open("sqlite", ":memory:", dialect.SQLiteDialect)
    if err != nil { panic(err) }
    defer db.Close()
    db.Exec(`CREATE TABLE users (id INTEGER PRIMARY KEY, created_at TIMESTAMP, name TEXT, age INTEGER, email TEXT)`)

    // 看所有 SQL（开发期）
    fusion.SetLogger(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})))

    // 注册模型
    Users := fusion.Register[User]("users")

    // 插入：只写 Set 过的字段；自增主键回填
    u := &User{}
    u.Name.Set("alice")
    u.Age.Set(30)
    fusion.Insert(Users, wrapped, u).Exec(context.Background())
    fmt.Println("inserted ID:", u.ID.Get())

    // 类型安全查询
    users, _ := fusion.From(Users, wrapped).
        Where(Users.Proto.Age.Gt(18)).
        Where(Users.Proto.Name.Like("a%")).   // 多次 Where 按 AND 叠加
        OrderBy(Users.Proto.Age.Desc()).
        Limit(10).
        All(context.Background())

    // 局部更新（只改 Set 过的字段；未设 Where 时按主键）
    users[0].Age.Set(31)
    err = fusion.Update(Users, wrapped, &users[0]).ExpectAffected(1).Exec(context.Background())

    fmt.Println(users[0].Name.Get(), users[0].Age.Get())  // 显式 Get
}
```

## 推荐项目结构

真实项目里，模型类型和它的 `*meta.Table` 变量建议放专门的 `model` 包，`main` 只负责连接和调用注册。
这样业务层（service/handler）通过 `import model` 拿到全局 Table 变量，依赖单向、无循环。
完整示例见 `examples/crud`。

```
yourapp/
├── model/
│   ├── user.go        // type User struct { ... }
│   └── registry.go    // var Users *meta.Table[User] + func RegisterAll()
├── service/
│   └── user_service.go// import model; fusion.From(model.Users, db)
└── main.go            // model.RegisterAll() 启动时调一次
```

```go
// model/registry.go
package model

import (
    "github.com/sth4me/fusion"
    "github.com/sth4me/fusion/meta"
)

var (
    Users *meta.Table[User]
    Posts *meta.Table[Post]
)

// RegisterAll 注册所有模型与关联，main 启动时调用一次。
// 不放 init()：避免 import 副作用（任何 import model 都触发注册）；
// 集中注册便于控制顺序（先模型后关联）和按环境传表名。
func RegisterAll() {
    Users = fusion.Register[User]("users")
    Posts = fusion.Register[Post]("posts")
    // 关联注册在此：fusion.HasMany(...)。
}
```

```go
// service/user_service.go
package service

import (
    "context"

    "github.com/sth4me/fusion"

    "yourapp/model"
)

func GetUser(ctx context.Context, db fusion.DB, id int64) (*model.User, error) {
    return fusion.From(model.Users, db).Where(model.Users.Proto.ID.Eq(id)).One(ctx)
}
```

```go
// main.go
func main() {
    db, wrapped, _ := fusion.Open("sqlite", ":memory:", dialect.SQLiteDialect)
    model.RegisterAll()  // 全局 Table 变量就绪
    // ... 业务层用 model.Users 查询；db 可直接传 *sql.DB，也可传 wrapped
}
```

依赖方向单向：`service → model → fusion`，`model` 是叶子节点，任何上层 import 它拿 Table 变量，不会循环。

## 写入

```go
// Insert：只插 Set 过的列，自增主键回填进对象
u := &User{}
u.Name.Set("alice")
fusion.Insert(Users, db, u).Exec(ctx)

// ReturnAll：让数据库默认值/触发器维护的列也回填（PG/SQLite 走 RETURNING 全列，MySQL 按主键回读）
// 回填只写值，不改变 set 标志。MySQL 上未提供自增主键的 Upsert 也可以用（主键由语句带回，见下）
fusion.Insert(Users, db, u).ReturnAll().Exec(ctx)

// InsertBatch：各行按“已 Set 的列集合”分组，每组一条多行 INSERT；没 Set 的列由数据库默认值填充。
// 需要多条语句时整体在一个事务里，不会只成功一半。
fusion.InsertBatch(Users, db, []*User{u1, u2, u3}).Exec(ctx)

// Update：只更新 Set 过的字段；未设 Where 时按主键更新（主键为零值/NULL 直接报错，不会静默影响 0 行）
u.Age.Set(31)
fusion.Update(Users, db, u).ExpectAffected(1).Exec(ctx)
fusion.Update(Users, db, u).Where(Users.Proto.Age.Lt(18)).AllFields().Exec(ctx) // 全字段写回

// SetExpr：原子增减，不能在应用层先读后写
fusion.Update(Stocks, db, &s).
    Where(Stocks.Proto.Sku.Eq("a")).Where(Stocks.Proto.Qty.Gte(5)).
    SetExpr(Stocks.Proto.Qty, expr.Sub(expr.OwnCol(Stocks.Proto.Qty), expr.Literal(5))).
    ExpectAffected(1).Exec(ctx)   // 库存不足 → 影响 0 行 → 返回 fusion.ErrExpectAffectedMismatch

// ReturnAll（Update）：更新后把整行回填进 target——SetExpr 算出来的新值、触发器维护的字段。
// PG/SQLite 是一条 UPDATE … RETURNING；MySQL 没有 RETURNING，更新后按主键回读（target 上要带主键）。
// 用于更新单行；更新了多行时返回 error，要拿到所有被更新的行用 ExecReturning
u := &User{}
u.ID.Set(7)
fusion.Update(Users, db, u).
    SetExpr(Users.Proto.Status, expr.Case().                                    // CASE 条件赋值
        When(Users.Proto.Status.Eq("confirmed"), expr.Literal("paid")).
        Else(expr.OwnCol(Users.Proto.Status))).
    ReturnAll().ExpectAffected(1).Exec(ctx)                                     // u.Status.Get() == "paid"

// ExecReturning：返回所有被更新的行（PG/SQLite；MySQL 返回 error 且不发语句）
rows, err := fusion.Update(Orders, db, &Order{}).
    Where(Orders.Proto.Status.Eq("pending")).
    SetExpr(Orders.Proto.Status, expr.Literal("expired")).
    ExecReturning(ctx)

// 条件写在 WHERE 里的原子扣减：够才扣，不够影响 0 行
n, err := fusion.Update(Templates, db, &Template{}).
    Where(Templates.Proto.ID.Eq(tplID)).
    Where(expr.IsNull(expr.OwnCol(Templates.Proto.TotalQuota)).                              // 不限量；或者
        Or(expr.Lte(expr.Add(expr.OwnCol(Templates.Proto.IssuedCount), expr.Literal(n)),       // 发了 n 张之后不超额
            expr.OwnCol(Templates.Proto.TotalQuota)))).
    SetExpr(Templates.Proto.IssuedCount,
        expr.Add(expr.OwnCol(Templates.Proto.IssuedCount), expr.Literal(n))).
    ExecRows(ctx)       // 返回 0 → 额度不足，什么都没改；ExpectAffected(1) 同样适用

// Delete 的 RETURNING：拿回被删的行（软删除模型返回的是打上删除标记之后的行）；MySQL 返回 error
deleted, err := fusion.Delete(Jobs, db).Where(Jobs.Proto.Status.Eq("done")).ExecReturning(ctx)

// Delete：必须带条件
fusion.Delete(Users, db).Where(Users.Proto.ID.Eq(7)).Exec(ctx)
fusion.Delete(Users, db).Where(...).Unscoped().Exec(ctx)     // 软删除模型：物理删除
fusion.Delete(Users, db).AllRows().Exec(ctx)                 // 确实要清空整表：显式声明
fusion.DeleteByID(Users, db, 7).Exec(ctx)                    // 单列主键
fusion.DeleteByIDs(UserRoles, db, map[string]any{"user_id": 1, "role_id": 2}).Exec(ctx) // 复合主键：必须给全

// Upsert：冲突目标与更新列都用字段描述符，不用手写列名
fusion.Upsert(Users, db, u).
    OnConflictCols(Users.Proto.Email).          // 冲突目标
    DoUpdate(Users.Proto.Name, Users.Proto.Age).Exec(ctx)   // 冲突时覆盖

// 冲突时累加 / 冲突即忽略
fusion.Insert(Stocks, db, &s).
    OnConflictCols(Stocks.Proto.Sku).
    DoUpdateSet(builder.SetExprOf(Stocks.Proto.Qty,
        expr.Add(expr.OwnCol(Stocks.Proto.Qty), expr.ExcludedCol(Stocks.Proto.Qty)))).
    Exec(ctx)
fusion.Insert(Roles, db, &r).OnConflictCols(Roles.Proto.Code).DoNothing().Exec(ctx) // MySQL 不支持，返回 error
```

`ExecRows(ctx) (int64, error)` 在 `Exec` 的基础上返回受影响行数（`DO NOTHING` 时被跳过的行不计入）。

没提供自增主键的 Upsert 执行后，对象上的主键是这一行的真实主键——无论这次是插入新行还是更新了已有行，
三种库都一样。MySQL 靠的是语句里的 `` `id` = LAST_INSERT_ID(`id`) ``（只对整型自增主键追加，主键的值不变），
所以不受 DSN 里 `clientFoundRows` 开关的影响。MySQL 的 `ExecRows` 对 Upsert 返回的是数据库口径的受影响行数
（新插入 1、更新了已有行 2、值未变化 0；开了 `clientFoundRows` 时值未变化计 1），不等于行数。

MySQL 上 `Update(...).ReturnAll()` 要求 target 带主键（回读靠它）：主键是零值时在发出 UPDATE **之前**报错，
不会留下一句已经写出去、却无法回读的更新。`ExecReturning` / `Delete(...).ExecReturning` 在 MySQL 上直接返回 error、不发语句。

## 关联

```go
type Post struct {
    ID    col.Col[int64]
    UID   col.Col[int64]
    Title col.Col[string]
}

// 注册关联（回调式取字段，类型安全零字符串；字段可以声明在嵌入结构体里）
var Posts = fusion.Register[Post]("posts")
fusion.HasMany(
    func(u *User) any { return &u.Posts },
    func(p *Post) any { return &p.UID },
    func(u *User) any { return &u.ID },
)

// Preload（默认不查关联，显式才查）；支持点号嵌套，每一层一次 IN 批量（查询次数 = 路径长度 + 1）
users, _ := fusion.From(Users, db).
    Preload("Posts").               // 单层
    Preload("Posts.Comments").      // 嵌套：User→Posts→Comments
    Where(Users.Proto.ID.Eq(1)).
    All(ctx)
posts, _ := users[0].Posts.All()   // 未 Preload 返回 ErrNotLoaded

// 不想写关联名字符串：用回调声明，写错字段名编译期就报错
fusion.From(Users, db).
    PreloadRel(func(u *User) any { return &u.Posts }, func(p *Post) any { return &p.Comments }).
    All(ctx)
```

关联表是软删除模型时，预加载自动过滤已删除的行（与直接查询的可见性一致）；外键为 NULL 的父元素得到“已加载、无数据”。

## 灵活 JOIN + 聚合

```go
type Dept struct { ID col.Col[int64]; Name col.Col[string] }
var Depts = fusion.Register[Dept]("depts")

// 投影结构体不必 Register；普通 Go 字段和 col.Col 都能接收
type UserDeptView struct {
    UserName string  `db:"user_name"`
    DeptName *string `db:"dept_name"`  // LEFT JOIN 可能 NULL
}

// 类型安全 JOIN（有 JOIN 时主表的列自动用表名限定，避免与连接表同名列歧义）
var view []UserDeptView
fusion.From(Users, db).As("u").
    Join(fusion.InnerJoin, Depts, "d", Users.Proto.DeptID.EqCol(Depts.Proto.ID)).
    Select(Users.Proto.Name.As("user_name"), Depts.Proto.Name.As("dept_name")).
    AllInto(ctx, &view)

// GROUP BY + 聚合（Having 多次调用按 AND 叠加）
type DeptStat struct { DeptID int64 `db:"dept_id"`; Cnt int64 `db:"cnt"` }
var stats []DeptStat
fusion.From(Users, db).
    Select(Users.Proto.DeptID.As("dept_id"), fusion.Count[int64]().As("cnt")).
    GroupBy(Users.Proto.DeptID.GroupBy()).
    Having(col.CountGt(1)).
    AllInto(ctx, &stats)

// Count 的语义：普通查询返回行数；带 GROUP BY / DISTINCT 时返回组数 / 去重后的行数
groups, _ := fusion.From(Users, db).GroupBy(Users.Proto.DeptID.GroupBy()).Count(ctx)
```

## 标量表达式（CASE / 函数 / 条件聚合）

`expr.Scalar` 是“值”的表达式（历史名字 `expr.UpsertValue`，同一个类型）：列 `expr.OwnCol(col)`、参数
`expr.Literal(v)`、算术 `expr.Add / Sub / Mul`、函数 `expr.Func`、`expr.Coalesce`、`expr.Cast`、`expr.Case`，
以及兜底的 `expr.RawExpr`。它能出现在 SQL 里任何“值”的位置：SELECT 投影、GROUP BY / ORDER BY、聚合的参数、
`SetExpr` / Upsert 的 SET 右值、比较的两端。列引用仍然由 fusion 渲染——起不起别名、怎么加引号都不用管。

```go
o := Orders.Proto

// 投影 + 分组：聚合的参数是任意表达式；带参数的表达式要参与 GROUP BY / ORDER BY 时起别名（fusion 在这两处按别名引用）
day := fusion.Scalar(expr.Func("date", expr.OwnCol(o.CreatedAt))).As("day")
var rows []DayStat  // type DayStat struct { Day string `db:"day"`; Rev int64 `db:"rev"`; Buyers int64 `db:"buyers"` }
fusion.From(Orders, db).
    Select(day,
        fusion.SumOf(expr.Coalesce(expr.OwnCol(o.Amount), expr.Literal(0))).As("rev"),
        fusion.CountDistinct(o.CustomerID).As("buyers")).     // COUNT(DISTINCT customer_id)
    GroupBy(day).OrderBy(day.Asc()).
    AllInto(ctx, &rows)

// 条件聚合（仪表盘）：只统计满足条件的行。跨方言的写法——PostgreSQL 的 FILTER (WHERE …) 只有 PG 有
paid := fusion.SumOf(expr.Case().When(o.Status.Eq("paid"), expr.OwnCol(o.Amount)).Else(expr.Literal(0)))
var stats []ShopStat
fusion.From(Orders, db).
    Select(o.Shop.As("shop"), paid.As("paid_amount"),
        fusion.SumOf(expr.Case().When(o.Status.Eq("refunded"), expr.Literal(1)).Else(expr.Literal(0))).As("refund_cnt")).
    GroupBy(o.Shop.GroupBy()).
    Having(expr.Gt(expr.Func("SUM", expr.OwnCol(o.Amount)), expr.Literal(1000))).   // HAVING 里比较聚合值
    OrderBy(paid.Desc()).
    AllInto(ctx, &stats)

// 标量之间的比较、IS NULL：结果是布尔表达式，可以和列的条件任意 AND / OR / NOT
fusion.From(Orders, db).Where(
    o.Status.Eq("paid").And(expr.IsNotNull(expr.OwnCol(o.PaidAt))).And(
        expr.Gte(expr.Mul(expr.OwnCol(o.Amount), expr.Literal(2)), expr.Literal(2000))),
).All(ctx)

// 不区分大小写的模糊匹配：PostgreSQL 用 ILIKE；MySQL / SQLite 的 LIKE 本身不区分大小写，渲染成 LIKE
fusion.From(Users, db).Where(Users.Proto.Email.ILike("%gmail.com")).All(ctx)

// 简单 CASE：CASE status WHEN 'paid' THEN 'done' … ELSE 'other' END
kind := fusion.Scalar(expr.CaseOf(expr.OwnCol(o.Status)).
    WhenValue(expr.Literal("paid"), expr.Literal("done")).
    Else(expr.Literal("other"))).As("kind")

// 原始片段：只把没有通用写法的运算留成原文，操作数仍然是类型化的。
// 实参是表达式（列）时在占位符处原地渲染，列引用照常由 fusion 渲染；普通值仍然绑定成参数
tz := "Asia/Shanghai"
day = fusion.Scalar(expr.RawExpr("(? AT TIME ZONE ?)::date", expr.OwnCol(o.CreatedAt), tz)).As("day")
// → ("orders"."created_at" AT TIME ZONE $1)::date      （PostgreSQL：按门店时区切天）

// WHERE 里同理：一段原始谓词混着类型化的条件
fusion.From(Orders, db).Where(expr.RawPredicate("(? AT TIME ZONE ?)::date > (? AT TIME ZONE ?)::date",
    expr.OwnCol(o.CreatedAt), tz, expr.OwnCol(o.PaidAt), tz)).All(ctx)
```

原始片段（`RawExpr` / `RawPredicate` / CTE 体）的占位符规则：

- `?` 按出现顺序对应实参；字符串字面量、带引号的标识符、注释里的 `?` 不算。
- 片段里写了 `$1` / `$2` 就按 PostgreSQL 的位置风格处理：同一个 `$1` 可以出现多次，`?` 不再当占位符
  （jsonb 的 `?` 运算符因此可以直接写，如 `RawPredicate("tags ? $1", "go")`）。一个片段只能用一种风格。
- 占位符与实参个数对不上、实参是空表达式 → 构造时 panic，不用等数据库报错。不传实参时片段原样输出。
- 函数名、CAST 的类型名只接受标识符字符；`Func` / `Cast` / `Coalesce` / `Case` 的参数不合法时同样在构造时 panic。

PostgreSQL 上，函数的实参或 CASE 的结果**全是裸参数**时（`SUM(CASE WHEN … THEN $1 ELSE $2 END)`），fusion 按 Go 值的
类型给这些参数补 `CAST(… AS integer)`：PostgreSQL 推断不出这类参数的类型，会把整个表达式当成 text
（`function sum(text) does not exist`）。MySQL / SQLite 的驱动自带参数类型，SQL 保持原样。

## 子查询

```go
// 查有文章的用户（EXISTS 相关子查询，自动 build，零字符串）
subQ := fusion.From(Posts, db).Where(Posts.Proto.UID.EqCol(Users.Proto.ID))
users, _ := fusion.From(Users, db).
    Where(fusion.Exists(subQ)).
    All(ctx)

// IN 子查询 + SKIP LOCKED：一条语句认领一条队列任务（PostgreSQL）
// UPDATE "jobs" SET "owner_id" = $1 WHERE "id" IN (SELECT "id" FROM "jobs" WHERE … LIMIT $2 FOR UPDATE SKIP LOCKED) RETURNING …
free := fusion.From(Jobs, db).Select(Jobs.Proto.ID.As("id")).
    Where(Jobs.Proto.OwnerID.IsNull()).OrderBy(Jobs.Proto.ID.Asc()).Limit(1).ForUpdateSkipLocked()
claimed, err := fusion.Update(Jobs, db, &Job{}).
    Where(fusion.InSubquery("jobs.id", free)).      // 稳定的列引用 "表名.列名"
    SetExpr(Jobs.Proto.OwnerID, expr.Literal(workerID)).
    ExpectAffected(1).
    ExecReturning(ctx)
```

MySQL 不允许在 UPDATE 的子查询里引用被更新的表（错误 1093），认领请用「事务」里“先 `SELECT … FOR UPDATE SKIP LOCKED` 再 UPDATE”的写法。

## 事务

```go
u := &User{}
u.Name.Set("in-tx")
s := &Stock{}
s.Sku.Set("a")
fusion.Tx(ctx, db, func(ctx context.Context) error {
    // 传裸 *sql.DB 或 fusion.Open/WrapDB 的句柄都可以：用回调给的 ctx 就走同一个事务
    fusion.Insert(Users, db, u).Exec(ctx)
    fusion.Update(Stocks, db, s).
        Where(Stocks.Proto.Sku.Eq("a")).
        SetExpr(Stocks.Proto.Qty, expr.Sub(expr.OwnCol(Stocks.Proto.Qty), expr.Literal(1))).Exec(ctx)
    if err := doSomething(); err != nil {
        return err  // 返回 error 自动回滚
    }
    return nil  // 返回 nil 自动提交
})
// 嵌套事务用 savepoint（默认），支持部分回滚
```

ctx 里带着 A 库的事务却用 B 库执行时，语句不会被发到 A 的事务连接上，而是返回
`fusion.ErrTxCrossDatabase`。需要在同一事务连接上执行 fusion 没有覆盖的原生语句（如 PostgreSQL 的
`SET LOCAL app.store_id = $1`）时，用 `fusion.TxRunner(ctx)` 拿到当前事务（事务外为 nil）。

隔离级别与死锁重试（函数式选项，仅顶层事务生效）：

```go
fusion.TxWith(ctx, db,
    func(ctx context.Context) error { /* ... */ },
    fusion.WithIsolation(sql.LevelSerializable),                   // 隔离级别
    fusion.WithReadOnly(),                                         // 只读
    fusion.WithRetry(3, 5*time.Millisecond, 100*time.Millisecond), // 死锁指数退避重试
)
// 重试仅针对可重试错误（PG 40P01/40001、MySQL 1213/1205 等）；fn 必须幂等。
```

队列认领——`ForUpdateSkipLocked`：已经被别的事务锁住的行直接跳过，不等待，多个 worker 并发执行同一条
`LIMIT 1` 的查询各拿到不同的行（PostgreSQL 8.1+ / MySQL 8.0+ / MariaDB 10.6+；SQLite 没有行锁，返回 error）：

```go
fusion.Tx(ctx, db, func(ctx context.Context) error {
    jobs, err := fusion.From(Jobs, db).
        Where(Jobs.Proto.OwnerID.IsNull()).
        OrderBy(Jobs.Proto.ID.Asc()).Limit(1).
        ForUpdateSkipLocked().All(ctx)          // SELECT … LIMIT $1 FOR UPDATE SKIP LOCKED
    if err != nil || len(jobs) == 0 {
        return err                              // 队列空
    }
    err = fusion.Update(Jobs, db, &Job{}).
        Where(Jobs.Proto.ID.Eq(jobs[0].ID.Get())).
        SetExpr(Jobs.Proto.OwnerID, expr.Literal(workerID)).
        Exec(ctx)
    return err
})
```

PostgreSQL 还能一条语句完成（子查询里先锁住再更新，见「子查询」）。

## Engine（多库）

单库用全局 API（最易用）；多库用 `fusion.New` 创建独立 Engine，各自方言/logger/事务选项互不干扰：

```go
pgEngine := fusion.New(pgDB, fusion.WithDialect(dialect.PostgresDialect))
cacheEngine := fusion.New(cacheDB, fusion.WithDialect(dialect.SQLiteDialect))

// 各自查询（Go 1.27 泛型方法）
pgEngine.From(Users).Where(...).All(ctx)
cacheEngine.Insert(CacheItems, &item).Exec(ctx)

// 各自 logger / 慢阈值 / 事务默认；日志配置跟着 Engine 走，不需要再包一层 ctx
auditEngine := fusion.New(db,
    fusion.WithDialect(dialect.PostgresDialect),
    fusion.WithLogger(auditLogger),
    fusion.WithSlowThreshold(500*time.Millisecond),
    fusion.WithTxIsolation(sql.LevelSerializable),
)
auditEngine.Tx(ctx, func(c context.Context) error {
    _, err := auditEngine.From(Users).Where(...).One(c)
    return err
})
```

## 流式读取

```go
// 大结果集逐行处理，内存中只保留当前行；查询出错以 error 返回，不会静默少几行
err := fusion.From(Events, db).OrderBy(Events.Proto.ID.Asc()).Iterate(ctx, func(e Event) error {
    sink.Write(e)
    if sink.Full() {
        return fusion.ErrStopIterate   // 或 io.EOF：正常提前结束，Iterate 返回 nil
    }
    return nil                        // 返回其它 error：停止迭代并原样返回
})
```

迭代期间结果集占着一个连接。`Iterate` 不能与 `Preload` 同时使用（流式读取无法边读边回填关联，调用直接返回 error）；
需要关联请用 `All`，或去掉 `Preload` 后按主键分段（`Where(pk > last).Limit(n)`）自己驱动。
从同一个基础查询派生多条查询时用 `Clone()`，避免互相追加条件。

## 集合查询（UNION/CTE/窗口）

```go
// UNION（尾部 ORDER BY 作用于整体）
q1 := fusion.From(Active, db).Where(Active.Proto.State.Eq("on"))
q2 := fusion.From(Archived, db).Where(Archived.Proto.State.Eq("off"))
all, _ := fusion.Union(q1, q2).OrderBy(/* ... */).All(ctx)
// 也支持 fusion.UnionAll / Intersect / Except

// CTE / WITH（递归：评论楼中楼）。CTE 体里的 ? / $N 占位符自动重写，参数并入外层
fusion.From(Comments, db).
    With("tree", `SELECT ... UNION ALL SELECT ... JOIN tree ON ...`,
        []any{rootID}, true /*recursive*/).
    Where(Comments.Proto.ID.Eq(1)).All(ctx)
// 递归 CTE 引用（FROM tree）走 fusion.Raw 最干净（builder FROM 固定模型表）

// 窗口函数（按部门排名）
fusion.From(Emps, db).Select(
    Emps.Proto.ID.As("id"),
    fusion.RowNumber().Over([]string{"dept"}, []string{"salary DESC"}).As("rn"),
).AllInto(ctx, &view)
// 也支持 fusion.Rank / DenseRank / Lag(col) / Lead(col) / Sum(col).Over(...)
```

## 安全护栏一览

这些行为会把以前“静默出错”的路径变成明确的 error（下游升级时请留意）：

| 场景 | 行为 |
|---|---|
| `Delete` 不带条件（含条件链里是空表达式） | `fusion.ErrMissingWhereClause`，不发语句；全表删除须显式 `.AllRows()` |
| 复合主键上 `DeleteByID` / `DeleteByIDs` 缺列、多出未知列、值为 nil | 报错，不会退化成更大范围的删除 |
| 按主键 `Update` 时主键为零值且未 `Set`，或为 NULL | 报错（以前生成 `WHERE id = 0`，静默影响 0 行） |
| ctx 里的事务属于另一个 `*sql.DB` | `fusion.ErrTxCrossDatabase` |
| Upsert 缺动作 / 列名拼错 / 传了别的表的列 / PG 缺冲突目标 | 发 SQL 之前报错 |
| 自定义 `Valuer` 返回 error | 写入失败（以前批量路径会吞掉后写成 NULL） |
| `In(空列表)` | `IN ()` 不再是语法错误：`IN` 恒假、`NOT IN` 恒真 |
| `Iterate` 与 `Preload` 同时使用 | 报错（以前静默忽略，关联停在“未加载”） |
| SQLite 上 `ForUpdate()` / `ForUpdateSkipLocked()` | 报错说明（以前发给 SQLite 拿回一句语法错误） |
| 用手工 `new` 出来的实例上的字段构造表达式 | panic 并指向 `Users.Proto.Xxx`（以前生成 `"" = $1`） |
| MySQL 上 `ExecReturning`（Update / Delete） | 报错且不发语句；单行用 `ReturnAll()`，多行先查出来再更新 |
| MySQL 上 `Update(...).ReturnAll()` 但 target 主键是零值 | 报错且不发语句（回读靠主键；以前会先更新、再回读不到） |
| `RawExpr` / `RawPredicate` 的占位符与实参个数不一致、实参是空表达式 | 构造时 panic（以前生成占位符错位的 SQL 交给数据库报错） |
| `Func` / `Cast` 的名字含标识符以外的字符、`Coalesce` 少于两个参数、`Case` 没有 `When` | 构造时 panic |

MySQL 按默认的“实际变化行数”报告受影响行数：`UPDATE` 写入了相同的值时 `RowsAffected` 为 0，
`ExpectAffected(1)` 会判为不符。需要按“匹配到的行数”计数时在 DSN 里加 `clientFoundRows=true`。
这个开关不影响 Upsert 的主键回填（见「写入」）。

## 敏感字段脱敏

日志中敏感列的参数值自动替换为 `***`（默认含 password/token/api_key 等常见名）：

```go
fusion.AddSensitiveColumn("ssn", "credit_card")            // 追加
fusion.SetSensitiveColumns([]string{"password", "token"})   // 覆盖
fusion.SetRedactionEnabled(false)                           // 关闭（默认开）
// 覆盖 WHERE / SET / ON 里的 col = ?、col IN (...)、col BETWEEN ... AND ...、col [NOT] LIKE / ILIKE ?，
// 以及 INSERT ... VALUES (...) 的列位置映射（多行 VALUES 按列循环）。带引号的标识符（fusion 生成的 SQL）同样识别。
```

## 日志

```go
// 用 slog 看所有 SQL
fusion.SetLogger(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
    Level: slog.LevelDebug,
})))

// 看可直接粘贴进 SQL 工具的完整语句
fusion.SetLogger(slog.New(fusion.NewDebugSQLHandler(os.Stdout, slog.LevelDebug)))

// 桥接 zap: fusion.SetLogger(slog.New(zapslog.New(zapLogger.Core())))

// 拦截所有查询做审计（语句执行完之后触发；钩子返回的 error 只记一条 Warn，不会让调用方误以为语句失败）
fusion.AddQueryHook(func(ctx context.Context, info fusion.QueryInfo) error {
    auditLog(info.Op, info.SQL, info.Duration, info.RowsAffected)
    return nil
})
```

默认 logger 是 Level=Warn 的 stderr text logger：记慢查询和错误，SQL 需设 Debug 级才看。

## 测试

```bash
# 默认套件：SQLite，不需要任何外部依赖
go test ./...

# PostgreSQL / MySQL 实库套件：本机有 Docker 即可，不需要预先起容器，也不占用固定端口
go test -tags postgres -run 'TestPG_|TestRealPG_' .
go test -tags mysql   -run 'TestMySQL_|TestRealMySQL_' .

# 已有数据库时用环境变量指定 DSN（CI 的 service 容器走这条路）
TEST_PG_DSN="host=localhost port=5432 user=fusion password=fusion dbname=fusion_test sslmode=disable" \
  go test -tags postgres -run 'TestPG_' .
TEST_MYSQL_DSN="root:fusion@tcp(localhost:3306)/fusion_test?parseTime=true&multiStatements=true" \
  go test -tags mysql -run 'TestMySQL_' .
```

没设 DSN 时，测试进程会按需启动一个**一次性容器**：

- 端口发布到回环地址的**临时端口**（`docker -p 127.0.0.1::5432`），由 Docker 挑空闲端口，
  不抢 5432/3306，也不会和本机已在运行的容器/服务冲突；实际端口通过 `docker port` 读取。
- 优先用本机已有的镜像（`TEST_PG_IMAGE` / `TEST_MYSQL_IMAGE` 可指定），都没有才拉取默认镜像。
- 数据目录挂 tmpfs（挂载点跟随镜像声明的卷，PostgreSQL 17 与 18 的路径不同）、带内存/CPU 上限；
  每个测试进程启动一次，`TestMain` 退出（含 Ctrl-C）时删除。
- 没有 Docker 也没设 DSN：相关用例 `t.Skip`，默认套件照常通过。
- Docker 在、容器却起不来（镜像拉不下来、挂载点不对……）：用例直接失败并说明原因，不会悄悄跳过。
- 进程被强杀留下孤儿容器时：`docker rm -f $(docker ps -aq --filter label=fusion-itest=1)`。
  调试时设 `FUSION_ITEST_KEEP=1` 可保留现场。

## 设计文档

详见 [docs/DESIGN.md](docs/DESIGN.md)：9 项核心设计决策的完整推理、「十、加固决策」里回归修复确定下来的行为，
以及「十一、标量表达式」里 CASE / 函数 / 原始片段 / RETURNING / SKIP LOCKED 的取舍。变更记录见 [CHANGELOG.md](CHANGELOG.md)。

> 代码生成 CLI（`fusion/cmd/fusion-gen`）为**远期可选项**：反向迁移的运行时路线
> （`LoadSchema` + `Bind` + `AutoRegisterRelations`）已覆盖核心能力，CLI 仅在需要
> 静态模型/DAO 脚手架时另作独立工具，不进核心库。

## 反向迁移（DB → 元数据）

fusion 不生成 `.go` 源码、不做正向迁移（Model → DDL）。原因是 `Col[T]` 不携带 SQL
类型/长度/约束信息，正向生成有损且需大量人介入。**反向路线则确定且互补**：数据库是真理，
读它构建运行时 `schema.Catalog`，与 `meta.ModelMeta`（反射侧）拼出完整图景。

三个核心能力：

```go
// 1) 内省数据库 schema → Catalog（缓存列/主键/外键/索引，三方言）
cat, _ := fusion.LoadSchema(ctx, db, dialect.SQLiteDialect, "users", "posts")

// 2) Bind：校验模型 vs 数据库是否漂移（启动期 fail-fast）
fusion.MustBind(cat, Users)  // 列缺失/多余/主键不一致 → panic 报具体差异
// 可选：把“库列允许 NULL、模型却用非指针 Col[T] 接收”（NULL 会被读成零值）也当作漂移
fusion.MustBindWith(cat, Users, fusion.BindOptions{Nullable: true})

// 3) AutoRegisterRelations：从外键自动注册 belongs_to + has_many（手动优先）
fusion.AutoRegisterRelations(cat)
// 等价于：扫到 posts.user_id → users.id，自动注册
//   relation.BelongsTo(Post.Dept, ...) + relation.HasMany(User.Posts, ...)
// 之后可直接 Preload，无需手写任何 HasMany/BelongsTo。
```

**关联注册双轨制（重要）**：fusion 同时支持手写和外键自动发现，二者并存：

- **有外键**：`AutoRegisterRelations` 扫外键自动注册，零样板代码。
- **无外键**（分库分表、性能、应用层管完整性的常见实践）：函数 no-op，完全靠手写
  `fusion.HasMany/BelongsTo/...`，和之前一样。
- **手动优先**：已手写注册的关联**不被**自动注册覆盖。

命名约定（自动注册匹配字段名）：
- belongs_to 字段：FK 列去 `_id` 后缀 PascalCase（`dept_id` → `Dept`），须为 `rel.Rel[T]`。
- has_many 字段：子模型类型名复数化（`Post` → `Posts`），须为 `rel.RelMany[T]`。
- 约定不符 / 复合外键 / 子模型未注册 → 跳过并 Debug log（用户可手写补充）。

完整示例见 `examples/reverse`。

## 支持的 Go 版本

Go 1.27+（Engine 的查询/写入入口是泛型方法）。

## License

MIT（见 [LICENSE](LICENSE)）。
