package dialect

// Postgres 实现 PostgreSQL 方言。
type Postgres struct{}

// PostgresDialect 是默认的 PostgreSQL 方言单例（无状态，可复用）。
var PostgresDialect Dialect = Postgres{}

func (Postgres) Name() string { return "postgres" }

func (Postgres) Placeholder(i int) string { return "$" + itoa(i) }

func (Postgres) QuoteIdent(name string) string { return quote(name, '"') }

func (p Postgres) QuoteTable(name string) string { return quoteMaybeSchema(name, p) }

func (Postgres) SupportsReturning() bool { return true }

// ParamTypeName 给整型 / 浮点 / 布尔参数补类型（见 dialect.ParamTyper）；其余类型 PostgreSQL 推断得出，返回空串。
func (Postgres) ParamTypeName(v any) string {
	switch v.(type) {
	case int, int8, int16, int32, uint, uint8, uint16, uint32:
		return "integer"
	case int64, uint64:
		return "bigint"
	case float32:
		return "real"
	case float64:
		return "double precision"
	case bool:
		return "boolean"
	}
	return ""
}

func (Postgres) UpsertOnConflict(conflictCols, updateCols []string) string {
	out := " ON CONFLICT (" + joinCSV(conflictCols) + ") DO UPDATE SET "
	sets := make([]string, 0, len(updateCols))
	for _, c := range updateCols {
		sets = append(sets, c+" = excluded."+c)
	}
	out += joinCSV(sets)
	return out
}

// ExcludedRef 渲染 PG 的 EXCLUDED 别名引用。
// excluded 是 PG 接受的特殊关系名，不需引用也不会冲突。
func (Postgres) ExcludedRef(col string) string { return "excluded." + col }

// ConflictTarget 渲染 PG 的冲突目标（已引用列名列表）。
func (Postgres) ConflictTarget(cols []string) string { return "(" + joinCSV(cols) + ")" }

// UpsertDoNothing 渲染 PG 的"冲突即忽略"子句。
// conflictCols 为空时渲染为不带冲突目标的 ON CONFLICT DO NOTHING（任意唯一约束冲突都忽略）。
func (Postgres) UpsertDoNothing(conflictCols []string) string {
	if len(conflictCols) == 0 {
		return " ON CONFLICT DO NOTHING"
	}
	return " ON CONFLICT (" + joinCSV(conflictCols) + ") DO NOTHING"
}
