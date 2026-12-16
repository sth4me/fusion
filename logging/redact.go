package logging

// 本文件实现"占位符 → 列名"的映射，供日志脱敏判断哪些参数属于敏感列。
//
// fusion 生成的 SQL 里标识符一律带引号（"col" / `col`），用户手写的 Raw SQL 则多为裸标识符，
// 两种都要认：
//   - "col" = ?   `col` = ?   col = ?   t.col = ?   （=, <>, !=, >, >=, <, <=, <=>, [NOT] LIKE,
//     [NOT] IN, [NOT] BETWEEN, IS [NOT] DISTINCT FROM）
//   - 列表内的占位符都归该列：IN (?, ?)、BETWEEN ? AND ?
//   - INSERT INTO t ("a", "b") VALUES (?, ?), (?, ?)   （VALUES 区按列位置循环映射）
//
// 字符串字面量与注释里的 ? / $N 不是占位符。文本里出现 $N 即视为 PostgreSQL 位置风格
// （第 N 个占位符对应第 N 个实参，可重复出现），其中的 ? 是 jsonb 运算符而非占位符。

import (
	"strings"

	"github.com/sth4me/fusion/expr"
)

// placeholderRef 是一个占位符的归属：它取第几个实参、这个实参是哪一列的值。
type placeholderRef struct {
	arg int    // 实参下标（从 0 起）
	col string // 列名（小写、无引号）；无法定位为空
}

// mapPlaceholdersToColumns 返回按下标排列的"实参 → 列名"映射（统一小写、去掉引号）。
// 无法定位的实参对应空串（不脱敏）。
func mapPlaceholdersToColumns(sqlStr string) []string {
	var refs []placeholderRef
	if cols, ok := parseInsertColumns(sqlStr); ok {
		refs = mapInsertPlaceholders(sqlStr, cols)
	} else {
		refs = scanPlaceholders(sqlStr, 0, "", 0)
	}
	n := 0
	for _, r := range refs {
		if r.arg+1 > n {
			n = r.arg + 1
		}
	}
	out := make([]string, n)
	for _, r := range refs {
		if r.arg >= 0 && r.arg < n {
			out[r.arg] = r.col
		}
	}
	return out
}

// scanPlaceholders 从 from 开始扫描占位符及其列上下文。
// initial 是进入 from 时的列上下文；nextArg 是顺序风格下下一个占位符对应的实参下标。
func scanPlaceholders(sqlStr string, from int, initial string, nextArg int) []placeholderRef {
	posix := hasPositional(sqlStr)
	var out []placeholderRef
	currentCol := initial
	n := len(sqlStr)
	i := from
	for i < n {
		// 跳过字符串字面量/注释（其内的 ?/$N 不是占位符，也不影响列上下文）
		if next := expr.SkipNonCode(sqlStr, i); next > i {
			i = next
			continue
		}
		c := sqlStr[i]
		switch {
		case c == '?' && !posix:
			out = append(out, placeholderRef{arg: nextArg, col: currentCol})
			nextArg++
			i++
		case c == '$' && i+1 < n && sqlStr[i+1] >= '1' && sqlStr[i+1] <= '9':
			j := i + 1
			for j < n && sqlStr[j] >= '0' && sqlStr[j] <= '9' {
				j++
			}
			if posix {
				nextArg = atoi(sqlStr[i+1:j]) - 1
			}
			out = append(out, placeholderRef{arg: nextArg, col: currentCol})
			nextArg++
			i = j
		case c == '"' || c == '`' || c == '[':
			// 带引号的标识符，可带限定名："t"."col"、`t`.`col`
			tok, next := readQuotedIdent(sqlStr, i)
			k := skipSpace(sqlStr, next)
			if k < n && sqlStr[k] == '.' {
				k = skipSpace(sqlStr, k+1)
				if k < n && (sqlStr[k] == '"' || sqlStr[k] == '`' || sqlStr[k] == '[') {
					tok, next = readQuotedIdent(sqlStr, k)
				}
			}
			// 只有"后面紧跟比较运算符"的标识符才切换列上下文；
			// 出现在值位置（SET "password" = "t"."password" || ?）的标识符不改变它。
			if ctx := columnContext(sqlStr, next, tok); ctx != "" {
				currentCol = ctx
			}
			i = next
		case isIdentStart(c):
			j := i
			for j < n && isIdentPart(sqlStr[j]) {
				j++
			}
			// 裸标识符可带限定名：t.col（取列名部分）
			tok := strings.ToLower(sqlStr[i:j])
			if k := strings.LastIndexByte(tok, '.'); k >= 0 {
				tok = tok[k+1:]
			}
			if isSQLKeyword(tok) {
				if resetsColumnContext(tok) {
					currentCol = ""
				}
				// 其它关键字（AND/OR/NOT/IN/BETWEEN/LIKE/IS/SET…）不影响列上下文
			} else if ctx := columnContext(sqlStr, j, tok); ctx != "" {
				currentCol = ctx
			}
			i = j
		case c == ')':
			// IN 列表 / 函数调用结束：列上下文到此为止
			currentCol = ""
			i++
		default:
			i++
		}
	}
	return out
}

// columnContext 判定标识符 tok（小写、无引号）后面是否紧跟比较/IN/BETWEEN/LIKE/ILIKE/IS：
// 是则它就是接下来占位符的列名，否则返回空串（调用方保持原有上下文）。
func columnContext(sqlStr string, pos int, tok string) string {
	k := skipSpace(sqlStr, pos)
	for _, p := range []string{"=", "<>", "!=", ">=", "<=", "<=>", "like", "ilike", "not ", "between", "in", "is"} {
		if hasPrefixFold(sqlStr[k:], p) {
			return tok
		}
	}
	return ""
}

func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if lowerByte(s[i]) != prefix[i] {
			return false
		}
	}
	return true
}

func lowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func atoi(digits string) int {
	n := 0
	for i := 0; i < len(digits); i++ {
		n = n*10 + int(digits[i]-'0')
		if n > 1<<30 {
			return 1 << 30
		}
	}
	return n
}

// readQuotedIdent 读取一个带引号的标识符（"x"、"a""b"、`x`、[x]），返回去掉引号的小写名称与结束位置。
func readQuotedIdent(sqlStr string, i int) (string, int) {
	open := sqlStr[i]
	close := open
	if open == '[' {
		close = ']'
	}
	n := len(sqlStr)
	var b strings.Builder
	j := i + 1
	for j < n {
		if sqlStr[j] == close {
			if j+1 < n && sqlStr[j+1] == close { // 双写转义
				b.WriteByte(close)
				j += 2
				continue
			}
			return strings.ToLower(b.String()), j + 1
		}
		b.WriteByte(sqlStr[j])
		j++
	}
	return strings.ToLower(b.String()), n
}

func skipSpace(sqlStr string, i int) int {
	for i < len(sqlStr) {
		switch sqlStr[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// hasPositional 报告 SQL 代码部分（不含字面量/注释）是否出现 $N 风格占位符。
func hasPositional(sqlStr string) bool {
	for i := 0; i < len(sqlStr); {
		if next := expr.SkipNonCode(sqlStr, i); next > i {
			i = next
			continue
		}
		if sqlStr[i] == '$' && i+1 < len(sqlStr) && sqlStr[i+1] >= '1' && sqlStr[i+1] <= '9' {
			return true
		}
		i++
	}
	return false
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '.' || c >= 0x80
}

// isSQLKeyword 报告裸标识符 token 是否为 SQL 关键字/函数名（不应作为列名）。
// 带引号的标识符不经过这里（列名恰好叫 "values" 也按列名处理）。
func isSQLKeyword(tok string) bool {
	_, ok := sqlKeywords[tok]
	return ok
}

// resetsColumnContext 报告关键字之后不应再沿用前一个列的上下文
// （LIMIT ? / OFFSET ? 的参数不是任何列的值）。
func resetsColumnContext(tok string) bool {
	switch tok {
	case "limit", "offset", "fetch", "for":
		return true
	}
	return false
}

var sqlKeywords = map[string]bool{
	"select": true, "from": true, "where": true, "and": true, "or": true, "not": true,
	"in": true, "between": true, "like": true, "is": true, "null": true, "values": true,
	"insert": true, "into": true, "update": true, "set": true, "delete": true, "join": true,
	"on": true, "as": true, "order": true, "by": true, "group": true, "having": true,
	"limit": true, "offset": true, "distinct": true, "case": true, "when": true, "then": true,
	"else": true, "end": true, "inner": true, "left": true, "right": true, "full": true,
	"outer": true, "cross": true, "union": true, "intersect": true, "except": true, "all": true,
	"with": true, "recursive": true, "returning": true, "excluded": true, "conflict": true,
	"do": true, "nothing": true, "for": true, "share": true, "nowait": true, "skip": true,
	"locked": true, "exists": true, "using": true, "fetch": true, "true": true, "false": true,
	"count": true, "sum": true, "avg": true, "min": true, "max": true, "coalesce": true,
}

// parseInsertColumns 尝试从 `INSERT INTO <table> (col1, col2, ...)` 中
// 解析出列名列表（去掉引号）。匹配返回 (cols, true)；否则 (nil, false)。
// 仅识别显式列列表形式；`INSERT INTO t VALUES`（无列列表）返回 false。
func parseInsertColumns(sqlStr string) ([]string, bool) {
	rest, ok := trimKeyword(sqlStr, "insert")
	if !ok {
		return nil, false
	}
	rest, ok = trimKeyword(rest, "into")
	if !ok {
		return nil, false
	}
	// 跳过表名到列列表的 '('
	i := strings.IndexByte(rest, '(')
	if i < 0 {
		return nil, false
	}
	sqlBody := rest[i:]
	depth := 0
	var cols []string
	for i := 0; i < len(sqlBody); {
		i = skipSpace(sqlBody, i)
		if next := expr.SkipNonCode(sqlBody, i); next > i {
			i = next
			continue
		}
		if i >= len(sqlBody) {
			return nil, false
		}
		switch sqlBody[i] {
		case '(':
			depth++
			i++
		case ')':
			if depth == 1 {
				return cols, len(cols) > 0
			}
			depth--
			i++
		case ',':
			i++
		default:
			var name string
			if c := sqlBody[i]; c == '"' || c == '`' || c == '[' {
				name, i = readQuotedIdent(sqlBody, i)
			} else {
				j := i
				for j < len(sqlBody) && isIdentPart(sqlBody[j]) {
					j++
				}
				if j == i {
					return nil, false
				}
				name = strings.ToLower(sqlBody[i:j])
				i = j
			}
			cols = append(cols, name)
		}
	}
	return nil, false
}

// trimKeyword 去掉 s 开头（跳过空白）的关键字及其后的空白；不匹配返回 ok=false。
func trimKeyword(s, keyword string) (string, bool) {
	s = s[skipSpace(s, 0):]
	if !hasPrefixFold(s, keyword) {
		return s, false
	}
	s = s[len(keyword):]
	if s != "" && isIdentPart(s[0]) {
		return s, false // 只是前缀相同（如 insertx）
	}
	return s[skipSpace(s, 0):], true
}

// mapInsertPlaceholders 把 INSERT 语句的占位符映射到列名。
//
//	INSERT INTO t (a, b) VALUES (?, ?), (?, ?) ON CONFLICT … DO UPDATE SET "a" = "a" + ? RETURNING "id"
//	                        └── 按列位置循环 ──┘  └── VALUES 之后的占位符按通用规则识别列 ──┘
func mapInsertPlaceholders(sqlStr string, cols []string) []placeholderRef {
	vIdx := indexOfFold(sqlStr, "values")
	if vIdx < 0 {
		return scanPlaceholders(sqlStr, 0, "", 0)
	}
	start := vIdx + len("values")
	end := valuesListEnd(sqlStr, start)
	if end < 0 {
		return scanPlaceholders(sqlStr, 0, "", 0)
	}
	refs := scanPlaceholders(sqlStr[start:end], 0, "", 0)
	for k := range refs {
		refs[k].col = cols[k%len(cols)]
	}
	// VALUES 之后（ON CONFLICT … DO UPDATE SET / RETURNING）的占位符按通用规则识别。
	return append(refs, scanPlaceholders(sqlStr, end, "", len(refs))...)
}

// valuesListEnd 返回 VALUES 列表（(…), (…) …）结束后的位置；找不到返回 -1。
func valuesListEnd(sqlStr string, from int) int {
	depth := 0
	started := false
	for i := from; i < len(sqlStr); {
		if next := expr.SkipNonCode(sqlStr, i); next > i {
			i = next
			continue
		}
		switch sqlStr[i] {
		case '(':
			depth++
			started = true
			i++
		case ')':
			depth--
			i++
			if started && depth == 0 {
				// 其后是 ", ("：多行 VALUES 继续
				j := skipSpace(sqlStr, i)
				if j < len(sqlStr) && sqlStr[j] == ',' {
					j = skipSpace(sqlStr, j+1)
					if j < len(sqlStr) && sqlStr[j] == '(' {
						continue
					}
				}
				return i
			}
		default:
			i++
		}
	}
	return -1
}

func indexOfFold(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if hasPrefixFold(s[i:], sub) {
			return i
		}
	}
	return -1
}
