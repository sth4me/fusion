// Package logging 提供 SQL 执行的日志记录与查询拦截（QueryHook）。
//
// 设计要点（详见 docs/DESIGN.md 日志部分）：
//   - 门面持有 *slog.Logger（slog 在前），不自定义接口。slog 可桥接 zap/zerolog/标准库。
//   - QueryHook 是独立扩展点，供审计/慢查询/trace 拦截。
//   - 默认 logger 为 Level=Warn 的 stderr text logger（参照 GORM）——记慢查询和错误，
//     SQL 需用户调 Debug 级才看。
//   - 级别控制不在此包提供，由用户创建 slog.Logger 时设 Level（slog handler 能力）。
//
// QueryInfo 携带一次 SQL 执行的全部信息（含 RowsAffected，DML 从 sql.Result 零成本取）。
package logging

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sth4me/fusion/expr"
)

// QueryInfo 携带一次 SQL 执行的全部信息，传给 QueryHook 并用于日志记录。
type QueryInfo struct {
	// Op 操作类型："SELECT"/"INSERT"/"UPDATE"/"DELETE"。调用点显式传，保证准确。
	Op string
	// SQL 完整 SQL 语句。
	SQL string
	// Args SQL 参数（按顺序）。
	Args []any
	// Duration 执行耗时。
	Duration time.Duration
	// RowsAffected 受影响/返回行数。
	//   - DML：来自 sql.Result.RowsAffected()（O(1)）
	//   - SELECT All：结果切片长度
	//   - SELECT One：命中填 1，ErrNoRows 填 0
	//   - SELECT Count：1
	RowsAffected int64
	// Err 执行错误，nil 表示成功。
	Err error
}

// QueryHook 查询拦截器。在每个 SQL 执行完成后被调用，可拿到完整 QueryInfo。
//
// 钩子在 SQL 执行**之后**触发，所以它无法阻止或改写语句。钩子返回的 error 不会使调用方
// 的查询/写入失败（语句已经生效，向上返回会让调用方误以为没写入而重试，造成重复写入），
// 而是以 Warn 级记一条日志；需要告警的话请在钩子里自行上报。
type QueryHook func(ctx context.Context, info QueryInfo) error

var (
	mu     sync.RWMutex
	logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	hooks  []QueryHook
	slow   = 200 * time.Millisecond
	slowMu sync.RWMutex

	// sensitiveCols 需脱敏的列名集合（小写匹配）。默认含常见敏感列名。
	sensMu        sync.RWMutex
	sensitiveCols = map[string]bool{
		"password": true, "passwd": true, "secret": true, "token": true,
		"api_key": true, "apikey": true, "access_token": true, "refresh_token": true,
		"private_key": true, "privatekey": true, "credential": true, "credentials": true,
	}
	redactionEnabled = true
)

// AddSensitiveColumn 追加需脱敏的列名（大小写不敏感）。
// 匹配到的列对应的参数值在日志中替换为 "***"。
func AddSensitiveColumn(names ...string) {
	sensMu.Lock()
	defer sensMu.Unlock()
	for _, n := range names {
		sensitiveCols[strings.ToLower(n)] = true
	}
}

// SetSensitiveColumns 设置（覆盖）脱敏列名集合。传 nil 清空（关闭按列脱敏）。
func SetSensitiveColumns(names []string) {
	sensMu.Lock()
	defer sensMu.Unlock()
	sensitiveCols = make(map[string]bool, len(names))
	for _, n := range names {
		sensitiveCols[strings.ToLower(n)] = true
	}
}

// SetRedactionEnabled 开关按列脱敏（默认开）。关闭后日志原样输出参数。
func SetRedactionEnabled(enabled bool) {
	sensMu.Lock()
	defer sensMu.Unlock()
	redactionEnabled = enabled
}

// isSensitiveColumn 报告列名是否在脱敏集合中（大小写不敏感）。
func isSensitiveColumn(col string) bool {
	sensMu.RLock()
	defer sensMu.RUnlock()
	if !redactionEnabled {
		return false
	}
	return sensitiveCols[strings.ToLower(col)]
}

// redactArgs 把 info.Args 中对应敏感列的值替换为 "***"。
// 通过"占位符 → 列名"映射判断每个实参属于哪一列（见 redact.go）：fusion 生成的 SQL
// 标识符带引号、用户 Raw SQL 的标识符多数不带引号，两种都支持；INSERT 的 VALUES 区按
// 列位置映射，其后的 ON CONFLICT SET 子句按比较运算符识别。
func redactArgs(sqlStr string, args []any) []any {
	if len(args) == 0 {
		return args
	}
	colAt := mapPlaceholdersToColumns(sqlStr) // [argIdx] -> colName
	out := make([]any, len(args))
	copy(out, args)
	for i, col := range colAt {
		if i < len(out) && isSensitiveColumn(col) {
			out[i] = "***"
		}
	}
	return out
}

// SetLogger 设置全局 slog.Logger（带 RWMutex，参照 tx/hook 包）。
// 传入 nil 等同于丢弃所有日志（用 slog.New(discardHandler)）。
func SetLogger(l *slog.Logger) {
	mu.Lock()
	defer mu.Unlock()
	if l == nil {
		l = slog.New(discardHandler{})
	}
	logger = l
}

// Logger 返回当前全局 logger（带 RLock）。
func Logger() *slog.Logger {
	mu.RLock()
	defer mu.RUnlock()
	return logger
}

// AddQueryHook 注册一个查询拦截器，返回注销函数（参照 hook.Register 的模式）。
func AddQueryHook(h QueryHook) (unregister func()) {
	mu.Lock()
	defer mu.Unlock()
	hooks = append(hooks, h)
	idx := len(hooks) - 1
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if idx < len(hooks) {
			hooks[idx] = nil // 标记移除，保持索引稳定
		}
	}
}

// SetSlowThreshold 设置慢查询阈值（默认 200ms）。超过则 Warn 级记录。
func SetSlowThreshold(d time.Duration) {
	slowMu.Lock()
	defer slowMu.Unlock()
	slow = d
}

// SlowThreshold 返回当前慢查询阈值。
func SlowThreshold() time.Duration {
	slowMu.RLock()
	defer slowMu.RUnlock()
	return slow
}

// LogQuery 统一入口：触发所有 QueryHook 并记录 slog。
// 在每个执行点拿到 err/耗时/行数后调用。
//
// 优先使用 ctx 携带的 per-Engine 覆盖（logger/slow 阈值），无则用全局。
// 这样多 Engine 场景能各自记不同 logger；全局 API（无 Engine）行为不变。
func LogQuery(ctx context.Context, info QueryInfo) {
	// 1. 触发 QueryHook（RLock 下复制切片，执行时不持锁，参照 hook.go）
	mu.RLock()
	cb := make([]QueryHook, len(hooks))
	copy(cb, hooks)
	lg := logger
	mu.RUnlock()
	// ctx 携带的 per-call 覆盖（Engine 注入 logger；slow 阈值后面单独取）
	if ol, _, ok := loggerFromCtx(ctx); ok {
		if ol != nil {
			lg = ol
		}
	}
	for _, h := range cb {
		if h == nil {
			continue
		}
		if err := h(ctx, info); err != nil {
			// SQL 已经生效，钩子的 error 不能让调用方误以为语句失败；记 Warn 交给告警通道。
			lg.Warn("fusion: query hook failed",
				slog.String("op", info.Op), slog.String("sql", info.SQL), slog.Any("err", err))
		}
	}

	// 2. 记录 slog（按内容选级别）
	// 敏感字段脱敏：把敏感列对应的参数值替换为 "***"（仅影响日志输出，不改原 Args）。
	// SQL 始终记占位符模板 + args（结构化，便于聚合/解析）。
	// 要看组装好的可粘贴 SQL，用 NewDebugSQLHandler——它自带渲染，不在此处拼。
	logArgs := redactArgs(info.SQL, info.Args)
	attrs := []any{
		slog.String("op", info.Op),
		slog.String("sql", info.SQL),
		slog.Any("args", logArgs),
		slog.Duration("duration", info.Duration),
		slog.Int64("rows", info.RowsAffected),
	}
	// 慢查询阈值：优先 ctx 覆盖，无则全局
	slowThreshold := SlowThreshold()
	if _, sc, ok := loggerFromCtx(ctx); ok && sc >= 0 {
		slowThreshold = sc
	}
	switch {
	case info.Err != nil && !isNoRowsErr(info.Err):
		// 真错误（连接/语法/约束冲突等）才记 ERROR。
		// sql.ErrNoRows / fusion.ErrNotFound 是业务正常路径（查无结果），降级 Debug。
		lg.Error("query failed", append(attrs, slog.Any("err", info.Err))...)
	case info.Err != nil:
		// 查询无结果（sql.ErrNoRows）：业务正常路径，Debug 级。
		lg.Debug("query no rows", attrs...)
	case info.Duration >= slowThreshold:
		lg.Warn("slow query", attrs...)
	default:
		lg.Debug("query", attrs...)
	}
}

// ctxLoggerKey 是 context 中 per-Engine logger/slow 覆盖的 key。
type ctxLoggerKey struct{}

// ctxOverride 携带 Engine 注入的 logger 和 slow 阈值（slow<0 表示用全局）。
type ctxOverride struct {
	logger *slog.Logger
	slow   time.Duration
}

// WithOverride 把 logger/slow 覆盖挂到 ctx，返回新 ctx。
// 供 Engine 在执行查询前注入，实现 per-Engine 日志/慢阈值。
// lg 为 nil 表示沿用全局 logger；slow < 0 表示沿用全局阈值。
func WithOverride(ctx context.Context, lg *slog.Logger, slow time.Duration) context.Context {
	return context.WithValue(ctx, ctxLoggerKey{}, ctxOverride{logger: lg, slow: slow})
}

// loggerFromCtx 从 ctx 取 per-Engine 覆盖（若有）。
func loggerFromCtx(ctx context.Context) (*slog.Logger, time.Duration, bool) {
	if o, ok := ctx.Value(ctxLoggerKey{}).(ctxOverride); ok {
		return o.logger, o.slow, true
	}
	return nil, 0, false
}

// Override 是某个执行器专属的日志配置：Logger 为 nil 用全局 logger，Slow < 0 用全局慢阈值。
// 它跟着执行器走（见 Overrider），调用方不必为了日志再手动包一层 ctx。
type Override struct {
	Logger *slog.Logger
	Slow   time.Duration
}

// Ctx 把覆盖挂到 ctx。
func (o *Override) Ctx(ctx context.Context) context.Context {
	return WithOverride(ctx, o.Logger, o.Slow)
}

// Overrider 由携带日志覆盖的执行器实现（fusion.Engine 交给查询层的 DB 即是）。
// 查询层在执行前调用 LoggingCtx，Engine 的 logger/慢阈值随执行器自动生效。
type Overrider interface {
	LoggingCtx(ctx context.Context) context.Context
}

// CtxFrom 返回带 execer 日志覆盖的 ctx：execer 实现了 Overrider 就挂上它的配置，
// 否则原样返回。ctx 里已有的覆盖会被 execer 的覆盖替换（以真正执行语句的执行器为准）。
func CtxFrom(ctx context.Context, execer any) context.Context {
	if o, ok := execer.(Overrider); ok {
		return o.LoggingCtx(ctx)
	}
	return ctx
}

// discardHandler 丢弃所有日志的 slog.Handler（用于 SetLogger(nil) 或静默场景）。
type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (h discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h discardHandler) WithGroup(string) slog.Handler           { return h }

// NewDebugSQLHandler 创建面向调试的 slog.Handler：把每条查询日志渲染成
// 一行可直接复制粘贴到 SQL 工具执行的纯文本 SQL，不经过 slog 的引号转义。
//
// 与默认 TextHandler/JSONHandler 的区别：后者对含双引号/空格的 SQL 值强制转义
// （" → \"、整体加引号包裹），复制后无法直接粘进 psql/DBeaver；本 handler 直接写
// SQL 原文，PG 的双引号标识符（"user_id"）原样保留。
//
// 它自带 SQL 组装渲染（不依赖 SetRenderSQL 全局开关）：从查询日志携带的 sql 模板
// + args 现场用 RenderSQL 组装，输出完整 SQL。敏感列的值已由 LogQuery 在到达
// handler 前脱敏（args 中对应位置为 "***"），渲染后仍是 *** 不泄露明文。
//
// 用法（调试时临时替换全局 logger；生产保持默认结构化 handler 不变）：
//
//	fusion.SetLogger(slog.New(logging.NewDebugSQLHandler(os.Stderr, slog.LevelDebug)))
//
// 输出形如：
//
//	2026-07-16T10:00:00.123Z DEBUG SELECT SELECT "user_id", "role_id" FROM "user_roles" WHERE "user_id" = '019f63e0-...'  (2.1ms, 1 rows)
//
// 错误时追加 err=...；慢查询级别为 WARN；查询无结果（ErrNoRows）为 DEBUG 且行数 0。
func NewDebugSQLHandler(w io.Writer, level slog.Leveler) slog.Handler {
	return &debugSQLHandler{w: w, level: level}
}

// debugSQLHandler 实现 slog.Handler，输出零转义的可粘贴 SQL 单行。
type debugSQLHandler struct {
	w     io.Writer
	level slog.Leveler
	attrs []slog.Attr // WithAttrs 预绑定属性
	mu    sync.Mutex  // 串行化写入，避免并发查询的日志行交错
}

func (h *debugSQLHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	min := slog.LevelInfo
	if h.level != nil {
		min = h.level.Level()
	}
	return lvl >= min
}

func (h *debugSQLHandler) Handle(_ context.Context, r slog.Record) error {
	// 收集本条记录的所有属性（预绑定 + record 内）
	type kv struct {
		k string
		v any
	}
	all := make([]kv, 0, len(h.attrs)+r.NumAttrs())
	for _, a := range h.attrs {
		all = append(all, kv{a.Key, a.Value.Any()})
	}
	r.Attrs(func(a slog.Attr) bool {
		all = append(all, kv{a.Key, a.Value.Any()})
		return true
	})

	var sqlStr, op, errMsg string
	var args []any
	var duration time.Duration
	var rows int64
	rowsSet := false
	hasErr := false
	for _, p := range all {
		switch p.k {
		case "sql":
			if s, ok := p.v.(string); ok {
				sqlStr = s
			}
		case "args":
			if a, ok := p.v.([]any); ok {
				args = a
			}
		case "op":
			if s, ok := p.v.(string); ok {
				op = s
			}
		case "duration":
			if d, ok := p.v.(time.Duration); ok {
				duration = d
			}
		case "rows":
			if n, ok := p.v.(int64); ok {
				rows = n
				rowsSet = true
			}
		case "err":
			if p.v != nil {
				errMsg = fmt.Sprintf("%v", p.v)
				hasErr = true
			}
		}
	}

	// 现场组装渲染（handler 自带渲染，不依赖全局开关）
	finalSQL := sqlStr
	if sqlStr != "" && args != nil {
		finalSQL = RenderSQL(sqlStr, args)
	}

	var b strings.Builder
	b.WriteString(r.Time.Format("2006-01-02T15:04:05.000Z07:00"))
	b.WriteByte(' ')
	b.WriteString(r.Level.String())
	if op != "" {
		b.WriteByte(' ')
		b.WriteString(op)
	}
	b.WriteByte(' ')
	b.WriteString(finalSQL)
	// 括注：耗时 + 行数
	b.WriteString("  (")
	b.WriteString(formatDuration(duration))
	if rowsSet {
		b.WriteString(", ")
		b.WriteString(strconv.FormatInt(rows, 10))
		b.WriteString(" rows")
	}
	b.WriteByte(')')
	if hasErr {
		b.WriteString(" err=")
		b.WriteString(errMsg)
	}
	b.WriteByte('\n')

	h.mu.Lock()
	_, err := h.w.Write([]byte(b.String()))
	h.mu.Unlock()
	return err
}

func (h *debugSQLHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	newAttrs := make([]slog.Attr, 0, len(h.attrs)+len(attrs))
	newAttrs = append(newAttrs, h.attrs...)
	newAttrs = append(newAttrs, attrs...)
	return &debugSQLHandler{w: h.w, level: h.level, attrs: newAttrs}
}

func (h *debugSQLHandler) WithGroup(string) slog.Handler { return h }

// formatDuration 把耗时渲染为人类可读形式（<1ms 显示 µs，否则 ms 保留 1 位小数）。
func formatDuration(d time.Duration) string {
	if d < time.Millisecond {
		return d.String()
	}
	return strconv.FormatFloat(float64(d.Microseconds())/1000.0, 'f', 1, 64) + "ms"
}

// isNoRowsErr 报告 err 是否为 sql.ErrNoRows（查询无结果）。
// 这是业务正常路径，不应记 ERROR。
func isNoRowsErr(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// RenderSQL 把占位符 SQL 模板（含 ? 或 $N）按顺序替换为 args 的 SQL 字面量，
// 输出可直接阅读的完整 SQL（仅供日志/调试展示，不送驱动执行）。
//
//   - 占位符按出现顺序消费 args：? 和 $N（N 升序）统一按序号映射。
//     实际 builder 输出的 $N 总是升序且连续，故按出现顺序处理与 PG 语义一致。
//   - 用 expr.SkipNonCode 跳过字符串字面量/注释，避免误替换字面量内的 ? 或 $N。
//   - args 多于占位符时多余参数忽略；少于时占位符原样保留（容错，不 panic）。
//
// 导出供 DebugSQLHandler 等自定义输出使用：QueryHook 或 handler 可拿 info.SQL + info.Args
// 自行渲染。注意：渲染前若需脱敏，调用方应先对 args 跑 redactArgs（LogQuery 已内置）。
func RenderSQL(sqlStr string, args []any) string {
	if len(args) == 0 {
		return sqlStr
	}
	// 位置风格（含 $N）：第 N 个占位符取第 N 个实参，同一位置可重复出现；
	// 其中的 ? 是 jsonb 运算符，原样保留。顺序风格：? 依出现顺序取实参。
	posix := hasPositional(sqlStr)
	var b strings.Builder
	b.Grow(len(sqlStr) + 32)
	n := len(sqlStr)
	argIdx := 0
	i := 0
	for i < n {
		// 跳过字符串字面量/注释内部内容
		if next := expr.SkipNonCode(sqlStr, i); next > i {
			b.WriteString(sqlStr[i:next])
			i = next
			continue
		}
		ch := sqlStr[i]
		if ch == '?' && !posix {
			if argIdx < len(args) {
				b.WriteString(sqlLiteral(args[argIdx]))
				argIdx++
			} else {
				b.WriteByte(ch)
			}
			i++
			continue
		}
		// $N（PG 占位符，N 从 1 起）
		if ch == '$' && i+1 < n && sqlStr[i+1] >= '1' && sqlStr[i+1] <= '9' {
			j := i + 1
			for j < n && sqlStr[j] >= '0' && sqlStr[j] <= '9' {
				j++
			}
			pos := 0
			for k := i + 1; k < j; k++ {
				pos = pos*10 + int(sqlStr[k]-'0')
			}
			if pos >= 1 && pos <= len(args) {
				b.WriteString(sqlLiteral(args[pos-1]))
			} else {
				b.WriteString(sqlStr[i:j])
			}
			i = j
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

// sqlLiteral 把单个参数值渲染为 SQL 字面量（仅供日志展示）。
// 接受 driver.Value 的常见形态（fusion 的 args 经 driverVal 序列化后即此形态）：
// nil→NULL、bool→TRUE/FALSE、整数/浮点→原样、string→带转义单引号、
// []byte→'\'字节数据\”（hex）、time.Time→'...'、其余→fmt 兜底。
func sqlLiteral(v any) string {
	if v == nil {
		return "NULL"
	}
	switch x := v.(type) {
	case nil:
		return "NULL"
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case int:
		return strconv.FormatInt(int64(x), 10)
	case int8:
		return strconv.FormatInt(int64(x), 10)
	case int16:
		return strconv.FormatInt(int64(x), 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint:
		return strconv.FormatUint(uint64(x), 10)
	case uint8:
		return strconv.FormatUint(uint64(x), 10)
	case uint16:
		return strconv.FormatUint(uint64(x), 10)
	case uint32:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float32:
		return strconv.FormatFloat(float64(x), 'g', -1, 32)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return "'" + strings.ReplaceAll(x, "'", "''") + "'"
	case []byte:
		// 二进制：用标准 SQL 的十六进制字面量表示（仅展示用途）
		return "0x" + hexBytes(x)
	case time.Time:
		return "'" + x.Format(time.RFC3339Nano) + "'"
	case driver.Valuer:
		// 兜底：尝试取底层值（如仍在的包装类型）
		val, err := x.Value()
		if err != nil || val == nil {
			return "NULL"
		}
		return sqlLiteral(val)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// hexBytes 把字节切片渲染为十六进制字符串（小写，无前缀）。
func hexBytes(b []byte) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = hexdigits[v>>4]
		out[i*2+1] = hexdigits[v&0x0f]
	}
	return string(out)
}
