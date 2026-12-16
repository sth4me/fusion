// Package dialect 抽象不同数据库方言的差异。
//
// 详见 docs/DESIGN.md #4：API 层统一，Dialect 抹平底层差异（占位符、RETURNING、
// UPSERT 语法）。
package dialect

// Dialect 抽象数据库方言。所有 SQL 生成最终通过 Dialect 渲染。
type Dialect interface {
	// Name 返回方言名（postgres / mysql / sqlite），用于日志与错误信息。
	Name() string

	// Placeholder 返回第 i 个占位符（i 从 1 开始）。
	// PostgreSQL: "$1"；MySQL/SQLite: "?"。
	Placeholder(i int) string

	// QuoteIdent 引用标识符（表名/列名），防止与关键字冲突并处理大小写。
	// PostgreSQL/SQLite: "name"；MySQL: `name`。
	QuoteIdent(name string) string

	// QuoteTable 引用表名（可含 schema 前缀），内部用 QuoteIdent。
	QuoteTable(name string) string

	// SupportsReturning 报告该方言是否支持 INSERT/UPDATE/DELETE ... RETURNING。
	// PostgreSQL/SQLite(3.35+): true；MySQL: false（主键回填退回到 LastInsertId，整行回填按主键回读）。
	SupportsReturning() bool

	// UpsertOnConflict 渲染 UPSERT 的冲突子句。
	// conflictCols 为冲突目标列名（已引用），updateCols 为冲突时更新的列名（已引用）。
	//   PostgreSQL/SQLite: ON CONFLICT (...) DO UPDATE SET ...=excluded....
	//   MySQL: ON DUPLICATE KEY UPDATE ...=VALUES(...)
	// 返回冲突子句 SQL（不含前面的 INSERT 部分）与对应参数（多数方言无额外参数）。
	UpsertOnConflict(conflictCols, updateCols []string) string

	// ExcludedRef 引用 UPSERT 场景下"插入行中的列值"（冲突时的候选新值）。
	//   PostgreSQL/SQLite: EXCLUDED."col"（小写关键字 excluded 是 PG/SQLite 接受的别名）
	//   MySQL: VALUES(`col`)
	// 供 OnConflictSet 自定义表达式（累加/算术）使用。
	ExcludedRef(col string) string

	// UpsertDoNothing 渲染 UPSERT 的"冲突即忽略"子句（INSERT ... ON CONFLICT DO NOTHING）。
	// conflictCols 为冲突目标列名（已引用）。
	//   PostgreSQL/SQLite: ON CONFLICT (...) DO NOTHING
	//   MySQL: 不支持（无 DO NOTHING；INSERT IGNORE 语义不等价——忽略所有错误非仅唯一键冲突），
	//           返回空串。调用方应检测空串并报错（见 query 包 DoNothing 的校验）。
	UpsertDoNothing(conflictCols []string) string

	// ConflictTarget 渲染 UPSERT 的冲突目标子句（ON CONFLICT 之后、DO 之前的部分）。
	//   PostgreSQL/SQLite: ("col1", "col2")
	//   MySQL: ""（ON DUPLICATE KEY 不显式指定冲突列，靠唯一键自动判定）
	ConflictTarget(cols []string) string
}

// LastInsertIDPker 是可选的方言能力：让 Upsert 语句的 LastInsertId 在任何结果下都等于
// 这一行真实的主键。没有 RETURNING 的数据库只能靠 LastInsertId 回填自增主键，而 MySQL 的
// ON DUPLICATE KEY UPDATE 在“更新了已有行 / 值未变化”时给出的值并不可靠。
//
// Dialect 接口本身不变：自定义方言不实现它也能工作，只是主键回填退回到按受影响行数判断。
// 目前由 MySQL 实现；builder 只在调用方要求回填某个未提供的整型主键时使用
// （见 builder.InsertQuery.LastInsertIDPK）。
type LastInsertIDPker interface {
	// PrependLastInsertID 在方言自己渲染的 UPSERT 更新子句（UpsertOnConflict 的返回值）
	// 最前面加上“pk = LAST_INSERT_ID(pk)”；pk 是裸列名。clause 不是更新子句时原样返回。
	PrependLastInsertID(clause, pk string) string
}

// ParamTyper 是可选的方言能力：按参数的 Go 值给出 SQL 类型名，供裸参数补显式类型。
//
// PostgreSQL 推断不出“周围没有已知类型”的参数的类型，会把整个表达式当成 text：
// SUM(CASE WHEN status = $1 THEN $2 ELSE $3 END) 报 function sum(text) does not exist，
// CASE … THEN $1 ELSE $2 END > $3 则变成字符串比较。MySQL / SQLite 的驱动会带上参数类型，没有这个问题。
// expr 因此只在“函数实参 / CASE 结果全是裸参数”时、且方言实现了本接口时，给这些参数补 CAST(… AS 类型)。
//
// Dialect 接口本身不变：不实现它的方言原样输出占位符。目前由 PostgreSQL 实现。
type ParamTyper interface {
	// ParamTypeName 返回 v 对应的 SQL 类型名；给不出（字符串、[]byte、时间等推断得对的类型）时返回空串。
	ParamTypeName(v any) string
}
