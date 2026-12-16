# Changelog

本文件记录 fusion 的显著变更，格式参照 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)。
fusion 自研自用、多个下游项目依赖，因此**行为变化单独列出**并给出升级说明。

## [Unreleased]

## [0.1.1] - 2026-12-16

这一版补齐“值的表达式”，把下游项目里最后一批只能写 raw SQL 的语句收敛进来：条件聚合、按时区分桶、
JOIN 导出里的 `COALESCE` / `CASE`、`SET x = CASE …`、带条件的原子扣减、`UPDATE / DELETE … RETURNING`、
`FOR UPDATE SKIP LOCKED`。全部是新增能力；行为变化只有下面几条“以前必然出错 / 必然漏脱敏”的路径。
设计取舍见 `docs/DESIGN.md`「十一、标量表达式」，用法见 README「标量表达式」。

### ⚠️ 行为变化（升级前请过一遍）

- **`expr.RawExpr` 的占位符处理变了**：
  - 字符串字面量、带引号的标识符、注释里的 `?` 不再被当成占位符（以前逐个替换第一个 `?`，
    `'a?b' || ?` 这样的片段会被改坏）；
  - 片段里写了 `$1` / `$2` 时按 PostgreSQL 的位置风格处理：同一个 `$1` 可以出现多次
    （以前第二次出现会错配给下一个实参），`?` 不再当占位符（jsonb 的 `?` 运算符可以直接写）；
  - 占位符与实参个数对不上 → 构造时 panic（以前生成占位符错位的 SQL，等到数据库报错）。不传实参时片段原样输出（与以前一致）。
  *排查*：对 `RawExpr` 生成的 SQL 文本做精确断言的测试。
- **原始片段的实参是表达式时原地渲染**：`expr.RawExpr` / `expr.RawPredicate` 的实参如果是 `expr.Scalar`
  （`RawPredicate` 里也可以是 `expr.Expr`），在占位符处渲染成 SQL，而不是绑定成参数。以前把表达式当实参传进去，
  驱动会报“不支持的参数类型”，没有既有的合法用法受影响。
- **带别名的表达式投影在 GROUP BY / ORDER BY 里按别名引用**：`Select(day).GroupBy(day).OrderBy(day.Asc())`
  生成 `GROUP BY day ORDER BY day ASC`，不再把表达式重复渲染一遍。只影响 `Scalar` / `SumOf` 这类表达式投影
  （本版新增），普通列和 `Count / Sum / Avg / Min / Max` 的渲染不变。
- **日志脱敏识别 `ILIKE`**：`"password" ILIKE $1` 的参数以前明文进日志，现在替换为 `***`。
- **实库测试环境**：一次性容器起不来时用例直接失败并说明原因（以前悄悄 `t.Skip`，整轮显示通过）；
  容器的数据目录挂载点跟随镜像声明的卷，`postgres:18` 镜像可以用了（17 的挂载点下 18 的容器直接退出）。

### 新增

- **标量表达式**：`expr.Scalar` 是“值”的表达式——就是原来的 `expr.UpsertValue`，两个名字同一个类型。
  - 构造：`expr.Func(name, args...)`、`expr.FuncDistinct`、`expr.Coalesce`、`expr.Cast`、
    `expr.Case().When(cond, then).Else(v)`（搜索 CASE）、`expr.CaseOf(v).WhenValue(x, then)`（简单 CASE），
    以及既有的 `OwnCol / Literal / Add / Sub / Mul / Excluded`；
  - 比较：`expr.Eq / Ne / Lt / Lte / Gt / Gte / IsNull / IsNotNull` 比较两个标量，结果是布尔表达式，
    可以和列的条件任意 `And / Or / Not`（“发了 n 张之后不超额”：`expr.Lte(expr.Add(OwnCol(Issued), Literal(n)), OwnCol(Quota))`）；
  - 原始片段：`expr.RawPredicate(sql, args...)` 是一段原始谓词；`expr.RawExpr` 现在可以用在任何值的位置。
    两者都只把“没有通用写法的运算”留成原文，实参是列 / 表达式时原地渲染——
    `expr.RawExpr("(? AT TIME ZONE ?)::date", expr.OwnCol(Apts.Proto.StartAt), tz)` → `("apts"."start_at" AT TIME ZONE $1)::date`；
  - 能出现的位置：SELECT 投影、GROUP BY / ORDER BY、聚合的参数、`SetExpr` / Upsert 的 SET 右值、WHERE / HAVING / ON。
- **表达式投影与聚合**：`col.Scalar(v)` / `fusion.Scalar(v)`（须 `.As("别名")`，`AllInto` 按别名对字段）、
  `CountDistinct(col)`、`CountOf` / `SumOf` / `AvgOf` / `MinOf` / `MaxOf`（参数是任意表达式）。
  条件聚合的跨方言写法：`SumOf(expr.Case().When(cond, expr.Literal(1)).Else(expr.Literal(0)))`。
  **PostgreSQL 上**，函数的实参或 CASE 的结果全是裸参数时，按 Go 值的类型补 `CAST(… AS integer)`：
  `SUM(CASE WHEN "status" = $1 THEN CAST($2 AS integer) ELSE CAST($3 AS integer) END)`——PostgreSQL 推断不出
  这类参数的类型，否则报 `function sum(text) does not exist`。只对整型 / 浮点 / 布尔参数生效，
  MySQL / SQLite 的 SQL 不变（方言实现可选的 `dialect.ParamTyper`，`Dialect` 接口不变）。
- **`Col.ILike` / `Col.NotILike`**：不区分大小写的模糊匹配。PostgreSQL 渲染 `ILIKE`；MySQL / SQLite 的 `LIKE`
  本身不区分大小写，渲染成 `LIKE`。
- **`Update` 的 `RETURNING`**：
  - `Updater.ReturnAll()`：更新后把整行回填进 target（`SetExpr` 算出来的新值、触发器维护的字段）。PostgreSQL / SQLite
    是一条 `UPDATE … RETURNING`；MySQL 没有 RETURNING，更新后按主键回读，所以 target 上要带主键——主键是零值时
    在发出 UPDATE **之前**报错。更新了多行时返回 error（要拿到所有行用 `ExecReturning`）。回填不改变 set 标志。
  - `Updater.ExecReturning(ctx) ([]T, error)`：返回所有被更新的行。
- **`Deleter.ExecReturning(ctx) ([]T, error)`**：返回被删的行；软删除模型返回打上删除标记之后的行
  （语句是 `UPDATE … RETURNING`）。MySQL 返回 error、不发语句。
- **`Query.ForUpdateSkipLocked()`**：`SELECT … FOR UPDATE SKIP LOCKED`，已经被别的事务锁住的行直接跳过。
  PostgreSQL 8.1+ / MySQL 8.0+ / MariaDB 10.6+；SQLite 返回 error。
- **`fusion.InSubquery(column, sub)` / `fusion.NotInSubquery`**：`IN (子查询)`。PostgreSQL 上配合
  `ForUpdateSkipLocked` 可以一条语句认领队列任务：
  `UPDATE … WHERE id IN (SELECT … LIMIT 1 FOR UPDATE SKIP LOCKED) RETURNING …`。

### 修复

- `expr.RawExpr` 会改坏字符串字面量里的 `?`；`$N` 重复出现时参数错位；占位符个数对不上要到执行时才由数据库报错。
- 日志脱敏不识别 `ILIKE`，`Col.ILike` 的参数明文进日志。
- 实库测试的一次性容器在 `postgres:18` 镜像上起不来（18 的数据目录挂载点变了），而容器起不来时用例被悄悄跳过。

### 测试与工程

- 不依赖数据库的回归：`expr`（标量构造、CASE、比较、原始片段的占位符规则与原地渲染、方言感知的 ILIKE、
  PostgreSQL 的裸参数补类型）、`col`（表达式投影 / 聚合 / 窗口、按别名参与 GROUP BY）、`builder`（标量投影的
  参数编号、UPDATE / DELETE 的 RETURNING、锁子句）、`query`（ReturnAll / ExecReturning 发出的语句与 MySQL 的拒绝路径、
  SKIP LOCKED）、`logging`（ILIKE 脱敏）。
- SQLite 端到端回归 `TestSX_*`：条件聚合与 HAVING、窗口、按天分桶、JOIN 导出、CASE 条件赋值 + `ReturnAll`、
  多行 `ExecReturning`、配额扣减、Upsert 里的 CASE、硬删除 / 软删除的 `ExecReturning`、ILike / RawPredicate、
  SQLite 对 SKIP LOCKED 的拒绝。
- 实库回归：两库共用的 `TestReal*_Common/ScalarExpressions`，PostgreSQL 专属的 `TestRealPG_ScalarTimezone`
  （按门店时区分桶、`$N` 重复出现）与 `TestRealPG_ClaimJobSkipLocked`（两个连接并发认领各拿到不同的行、
  一条语句认领）。本机在 PostgreSQL 17.6 / 18、MySQL 8.0.44 上全部通过。
- 文档：README（「标量表达式」章节、`Update` / `Delete` 的 RETURNING、SKIP LOCKED、护栏表）、
  `docs/DESIGN.md`「十一、标量表达式」、`docs/PROJECT_ARCHITECTURE.md` §14.10。

## [0.1.0] - 2026-12-08

首个打 tag 的版本。这一版同时是一次系统性回归：修复一批“静默出错”的缺陷并补上护栏。原则是——只有
“以前必然是 bug”的路径才改成默认报错；可能有合法用途的行为做成显式开关。设计层面的取舍见
`docs/DESIGN.md`「十、加固决策」。

> 从更早的提交升级时，主干上此前已合入、但从未随版本发布过的变更同样适用：`EFrom`/`ETx` 等 E 前缀顶层函数
> 改为 Engine 泛型方法（需要 Go 1.27）；`Where` 多次调用按 AND 叠加；移除了 `ErrNotFound`/`ErrNoRows` 别名
> （`One` 直接返回 `sql.ErrNoRows`）和 `logging.SetRenderSQL`/`WithRenderSQL`。

### ⚠️ 行为变化（升级前请过一遍）

- **不带条件的 `Delete` 返回 `fusion.ErrMissingWhereClause`，不再发出语句。** 确实要清空整表请显式调用
  `.AllRows()`。软删除模型同样受保护（以前一条不带条件的 `Delete` 会把整表标记为已删除）。
  *排查*：全局搜索 `.Delete(` 后没有紧跟 `.Where(` / `DeleteByID` 的调用点。
- **按主键删除/更新的前置校验**：
  - 复合主键模型上调用 `DeleteByID`（只按首列匹配）→ 报错，改用 `DeleteByIDs` 给全全部主键列；
  - `DeleteByIDs` 缺主键列、含非主键列名、值为 `nil` → 报错（以前条件会少一项，删除范围变大）；
  - 按主键 `Update` 时主键为零值且未 `Set`，或为 `NULL` → 报错（以前生成 `WHERE id = 0`，静默影响 0 行）。
    显式 `ID.Set(0)` 视为有意为之，照常执行。
- **事务绑定来源库**：ctx 里的事务现在记住它属于哪个 `*sql.DB`。
  - 传给 `From/Insert/Update/Delete` 的**裸 `*sql.DB` 会被自动包装**，在 `fusion.Tx` 回调里用回调给的 ctx
    就走事务（以前裸 `*sql.DB` 的写入会落到事务之外，回滚时不生效）；
  - ctx 里带着 A 库的事务却用 B 库执行 → `fusion.ErrTxCrossDatabase`，语句不会发到 A 的事务连接上；
  - 自定义执行器（实现了 `QueryExecer` 的测试桩等）保持原样，事务语义由它自己负责。
- **`Count` 的语义**：带 `GROUP BY` / `DISTINCT` 的查询返回组数 / 去重后的行数（以前把投影换成 `COUNT(*)`，
  返回的是第一组的行数）；`Distinct().Count()` 以前返回的是总行数。
- **`Having` 多次调用按 AND 叠加**（与 `Where` 一致；以前是覆盖）。
- **批量插入的语义 = N 次单条插入**：各行按“已 Set 的列集合”分组，每组一条多行 INSERT，没 Set 的列由
  数据库默认值填充（以前取所有行列的并集、缺的填 NULL，行里缺一个 `NOT NULL DEFAULT` 列就整批失败）。
  需要多条语句时整体包在事务里（已在事务中则用 SAVEPOINT）。*注意*：各行的列集合不一致时，自增主键按
  分组顺序分配，不再严格等于输入顺序；需要严格按输入顺序时请保证各行 Set 的列集合一致。
- **Upsert 的校验更严格**：`OnConflictCols` 之后没接 `DoUpdate` / `DoUpdateSet` / `DoNothing`、列名拼错、
  传了别的表的列、PG/SQLite 下 `DO UPDATE` 没给冲突目标，都在发 SQL 之前报错
  （MySQL 的 `ON DUPLICATE KEY` 不写冲突列，拼错的列名数据库根本看不到）。
- **Upsert 的主键回填只在可靠时进行；MySQL 的 Upsert 执行后主键总是可用的**：
  - MySQL 上没提供整型自增主键的 Upsert，`ON DUPLICATE KEY UPDATE` 的最前面会多一句
    `` `id` = LAST_INSERT_ID(`id`) ``（主键的值不变）：无论这次是新插入、更新了已有行还是值未变化，对象上
    拿到的都是这一行的真实主键（以前只有新插入时回填，更新已有行时主键保持 0）。回填不再依赖受影响行数，
    所以 DSN 里的 `clientFoundRows=true` 不影响它。*排查*：对生成的 SQL 文本做精确断言的测试；
    用“主键是否为 0”判断“这次是不是更新”的代码（请改用 `ExecRows` 的返回值）。
  - `DO NOTHING` 被冲突跳过的行主键保持零值；
  - 复合主键只回填“本次没提供的、且恰好唯一”的一列（以前会把自增 id 写进所有主键字段，覆盖调用方给的值）；
  - `LastInsertId` 只回填进整型主键（字符串 / uuid 主键保持零值；表里另有自增列时以前会被写成那一列的值）。
- **`col.Col[[]byte]` 按二进制原样存取**（BLOB / VARBINARY / BYTEA）。以前写入时被当成 JSON 序列化，落库的
  是带引号的 base64 文本（`"aGVsbG8="`），读回来却是这串 ASCII——二进制字段写进去和读回来对不上。
  *排查*：模型里有 `col.Col[[]byte]` 且经 fusion 写入的表。升级前写入的旧行里存的是 base64 文本，
  读取行为没有变化；如需统一成二进制，要自己做一次数据迁移。其它切片 / 映射 / 结构体仍然走 JSON。
- **批量 `DO NOTHING` 逐行执行**：被跳过的行不返回 `RETURNING`，为了对上“哪一行被跳过”，需要回填主键的
  这种批次会拆成逐行 INSERT（结果仍是原子的）。
- **预加载的可见性与直接查询一致**：关联表是软删除模型时，`Preload` 自动过滤已删除行；嵌套 Preload
  改为每一层一次 IN 批量（以前对每个父元素各查一遍）。
- **关联注册的键必须是列**：`HasMany/BelongsTo/…` 的外键、引用键 picker 必须指向 `col.Col` 字段，
  否则注册时 panic（列名解析不出来，这条关联不可能工作）。
- **SQLite 上的 `ForUpdate()` 返回明确的错误**（以前把带 `FOR UPDATE` 的语句发给 SQLite，拿回一句语法错误）。
- **`Iterate` 与 `Preload` 同时使用返回 error**（以前静默忽略，关联停在“未加载”）。需要关联请用 `All`。
- **`In(空列表)`** 渲染为 `1 = 0`（`NOT IN` 为 `1 = 1`），不再是 `IN ()` 语法错误。
- **用手工 `new` 出来的实例上的字段构造表达式会 panic** 并指向正确用法（`Users.Proto.Xxx`），
  以前生成 `WHERE "" = $1` 这样的非法 SQL。

### 新增

- **执行器**：`tx.Execer`（事务感知执行器，`tx.WrapDB` / `tx.WrapRunner`）、`tx.RunnerFor`、`tx.Owner`、
  `tx.ErrNilDB`、`tx.ErrTxCrossDatabase`；`fusion.TxRunner(ctx)` 取当前事务（PG `SET LOCAL` 等 RLS 语句用）。
- **句柄自带方言与日志配置**：`fusion.Open` 返回的 `DB` 句柄自带方言，之后改全局默认方言不影响它；
  Engine 的 logger/慢阈值跟着它交给查询层的执行器走，`engine.From(...).All(ctx)` 不必再调 `engine.Ctx(ctx)`。
  `Engine.Execer()` 返回这个句柄。
- **写入**：`Inserter.OnConflictCols(...).DoUpdate(...) / DoUpdateSet(...) / DoNothing()`（字段描述符声明
  Upsert）、`Inserter.ReturnAll()`（回填数据库生成的列：PG/SQLite `RETURNING` 全列，MySQL 按主键回读，
  未提供自增主键的 Upsert 也可以用）、`Inserter.ExecRows`、`Updater.SetExpr(col, expr)`（原子增减）、
  `Updater.Unscoped()`、`Updater.ExecRows`、`Deleter.AllRows()` / `Unscoped()` / `ExpectAffected(n)` / `ExecRows`。
- **查询**：`Query.Iterate(ctx, fn)`（流式逐行，`fusion.ErrStopIterate` / `io.EOF` 正常提前结束）、
  `Query.Clone()`、`Query.PreloadRel(pickers...)`（回调声明关联路径）、`AllInto` 支持未注册的投影结构体。
- **嵌入结构体（mixin）**：模型可以按值嵌入普通结构体来组织列和关联（`Base` 里放 `ID`/`CreatedAt`），
  框架按字段路径定位（`meta.FieldMeta.IndexPath`、`meta.FieldByPath`、`RelMeta.*Path`）。
  `db` tag 支持 `db:"user_id,pk"`（列名 + 主键）与 `db:"-"`。
- **元数据**：`meta.Analyze[T]` / `meta.AnalyzeType`（不写注册表，`Raw[T]` 用它，不再占用“类型→表名”槽位）、
  `meta.Table.As(alias)`（自连接用的别名视图）、`ModelMeta.PrimaryKeyFields`、`scan.Cursor`（流式游标）。
- **表达式 / builder**：`expr.ColumnRef`、`expr.ColumnNamer`、`expr.ExcludedCol`、`expr.OwnCol`、
  `builder.SetCol`、`builder.SetExprOf`、`builder.SoftDeleteFilter`、`builder.InsertQuery.LastInsertIDPK`、
  `dialect.LastInsertIDPker`（可选的方言能力，`Dialect` 接口不变）；JOIN 时主表即使没起别名也用表名限定
  列引用（避免与连接表同名列歧义）；CTE 体的 `$N` 位置参数按位置映射（同一个 `$1` 出现多次不再错配）。
- **字段**：`Col.MarkSet()`（不改值、只标记 dirty：`json.Unmarshal` 解码出的模型默认是干净的）。
- **schema**：`schema.Options` / `BindWith`、`fusion.BindOptions` / `BindModelWith` / `MustBindWith`
  （可选的可空性比对：库列允许 NULL、模型却用非指针 `Col[T]` 接收时报告 `nullable_mismatch`；
  默认不开，避免让启动期的 `MustBind` 突然 panic）；新增 `DiffTableMissing` 常量。
- **日志**：`logging.Override` / `logging.Overrider` / `logging.CtxFrom`。
- **错误哨兵**（`errors.go` 集中 re-export）：`fusion.ErrMissingWhereClause`、`fusion.ErrTxCrossDatabase`、
  `fusion.ErrNilDB`、`fusion.ErrStopIterate`。
- **nil 的 Table 变量在构造处就 panic 并指出原因**（`From/Insert/Update/Delete` 拿到还没 `Register` 的
  `*meta.Table`——通常是启动时忘了调 `model.RegisterAll`；以前要到执行时才在内部空指针 panic）。
  把 `nil` 传给需要数据库的入口返回 `fusion.ErrNilDB`（以前是空指针 panic）。

### 修复

- **日志脱敏**：识别带引号的标识符（fusion 自己生成的 SQL 全是这种形态——以前敏感列的值会明文进日志）；
  `INSERT … VALUES` 按列位置映射；`LIMIT/OFFSET` 的参数不再被误标；PG 位置风格 SQL 里的 `?`（jsonb 运算符）
  不再被当成占位符。QueryHook 返回的 error 记一条 Warn，而不是让调用方误以为语句失败。
- **扫描**：`[]byte` 列扫描时克隆（驱动的读缓冲会被复用，多行结果里的二进制列会互相串数据——MySQL 上可复现）；
  扫描时的有损转换（溢出、带小数的数值收进整型、非数值字符串收进数值）报错而不是静默置零；
  自定义 `Valuer` 的 error 向上传递（以前写入 NULL 掩盖失败，批量路径直接吞掉）。
- **批量写入**：MySQL 逐行回填主键的路径丢掉 `ConflictSets` / `DoNothing` 配置；返回列与扫描目标错位；
  空 WHERE 的 `DeleteByID` 等同全表删除。
- **关联**：外键/关联字段声明在嵌入结构体里时定位不到；子模型未注册时关联注册出的子类型为 `nil`；
  父键全为 NULL 时预加载 panic；键的类型在两侧不一致（`int32` / `[]byte` 等）时对不上；预加载不发日志、
  不分批（SQLite 单条语句最多 32766 个绑定变量）。
- **事务**：死锁重试的文档注释与实现不符；批量写入在已有事务里开 SAVEPOINT 时不记录来源库。
- **JOIN**：单表查询里未起别名的主表与连接表同名列歧义；自连接时连接表的别名抢走主表的名字。
- **二进制字段**：`col.Col[[]byte]` 写入时被 JSON 序列化成带引号的 base64 文本（见「行为变化」）。

### 移除 / 弃用

- 移除 `meta.LookupOrCreateDefault[T]`（改用 `meta.Analyze[T]`）与 `meta.RangeTables`（改用
  `meta.LookupByName` / `meta.LookupByTable`）。
- 移除 `dialect.EscapeBytes`：库内没有调用方，而且只转义单引号、不处理反斜杠——在 MySQL 默认模式下
  拿它拼 raw SQL 会被反斜杠破坏字面量。请用参数绑定；确需转义字面量时用数据库驱动自己的转义函数。
- 弃用（仍可用）：`meta.ColEntry.FieldIndex`、`RelMeta.FieldIndex/FKIndex/RefIndex`、
  `JoinMeta.LeftFKIdx/RightFKIdx`——字段在嵌入结构体里时单级索引不足以定位，请改用对应的 `*Path` +
  `meta.FieldByPath`。

### 测试与工程

- **不占用固定端口的实库测试环境**：未设 `TEST_PG_DSN` / `TEST_MYSQL_DSN` 且本机有 Docker 时，测试进程
  按需启动一次性容器——端口发布到回环地址的临时端口（`docker -p 127.0.0.1::5432`，由 Docker 挑空闲端口），
  优先复用本机已有镜像，数据目录挂 tmpfs，`TestMain` 退出（含 Ctrl-C）时删除。
- 新增实库回归用例 `TestRealPG_*` / `TestRealMySQL_*`（同一组场景两库各跑一遍：二进制字段的写入与读回、
  批量插入的行序与主键回填、`ReturnAll` + Upsert、软删除与预加载、原子增减、事务感知、类型化 Upsert；
  另有 MySQL 的复合主键 / Upsert 三种结果的主键回填 / `clientFoundRows` 开关前后的受影响行数 /
  按主键回读，PG 的 `DO NOTHING` 批量与 uuid 多对多），以及 SQLite 端到端回归 `TestReg_*`（含跨多页体量的
  RETURNING 行序）与 `query` / `builder` / `dialect` / `relation` 包的不依赖数据库的回归测试。
- 文档：README（安装、Engine 方法、写入/护栏/流式读取/测试章节）、DESIGN.md（状态、API 形态、目录、
  实施路线、加固决策）、PROJECT_ARCHITECTURE.md 与代码对齐；CI 升级到 Go 1.27，把实库回归用例纳入运行范围，
  并在推送 `v*` tag 时同样运行（保证每个版本对应的提交都经过了完整测试，含 `-race`）。
- `go mod tidy`：`github.com/google/uuid` 由间接依赖改为直接依赖（测试代码使用），依赖版本没有变化。

[Unreleased]: https://github.com/sth4me/fusion/compare/v0.1.1...HEAD
[0.1.1]: https://github.com/sth4me/fusion/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/sth4me/fusion/releases/tag/v0.1.0
