package main

import "strings"

var (
	readKeywords = map[string]bool{
		"SELECT": true, "WITH": true, "EXPLAIN": true, "SHOW": true, "DESCRIBE": true, "DESC": true, "VALUES": true,
	}
	ddlKeywords = map[string]bool{
		"CREATE": true, "ALTER": true, "DROP": true, "TRUNCATE": true, "RENAME": true, "GRANT": true,
		"REVOKE": true, "COMMENT": true, "ANALYZE": true, "PURGE": true, "FLASHBACK": true, "AUDIT": true, "NOAUDIT": true,
	}
	plsqlUnits = map[string]bool{
		"PROCEDURE": true, "FUNCTION": true, "PACKAGE": true, "TRIGGER": true, "TYPE": true, "LIBRARY": true,
	}
	writeKeywords = map[string]bool{
		"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "CREATE": true, "ALTER": true,
		"DROP": true, "TRUNCATE": true, "GRANT": true, "REVOKE": true, "CALL": true, "EXEC": true, "EXECUTE": true,
	}
)

func isWordByte(b byte) bool {
	return b == '_' || b == '$' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// scanSQL strips comments/strings/Q-quotes and returns uppercased tokens plus
// multi-statement flag and the byte offset of the last top-level semicolon.
func scanSQL(sql string) (tokens []string, multi bool, lastSemi int) {
	lastSemi = -1
	i, n, seenSemi := 0, len(sql), false
	if strings.HasPrefix(sql, "\xef\xbb\xbf") {
		i = 3
	}
	for i < n {
		b := sql[i]
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == '\v' {
			i++
		} else if b == '-' && i+1 < n && sql[i+1] == '-' {
			for i += 2; i < n && sql[i] != '\n'; i++ {
			}
		} else if b == '/' && i+1 < n && sql[i+1] == '*' {
			for i += 2; i+1 < n && !(sql[i] == '*' && sql[i+1] == '/'); i++ {
			}
			i = min(i+2, n)
		} else if (b == 'q' || b == 'Q') && i+2 < n && sql[i+1] == '\'' {
			multi = multi || seenSemi
			closeCh := sql[i+2]
			if idx := strings.IndexByte("[({<", closeCh); idx >= 0 {
				closeCh = "])}>"[idx]
			}
			for i += 3; i+1 < n && !(sql[i] == closeCh && sql[i+1] == '\''); i++ {
			}
			i = min(i+2, n)
		} else if b == '\'' || b == '"' {
			multi = multi || seenSemi
			start := i
			for i++; i < n; i++ {
				if sql[i] == b {
					if i+1 < n && sql[i+1] == b {
						i++
						continue
					}
					i++
					break
				}
			}
			if b == '"' {
				tokens = append(tokens, sql[start:i])
			}
		} else if b == ';' {
			seenSemi, lastSemi = true, i
			i++
		} else {
			multi = multi || seenSemi
			if b == '(' || b == ')' {
				tokens = append(tokens, sql[i:i+1])
				i++
			} else if isWordByte(b) {
				start := i
				for i < n && isWordByte(sql[i]) {
					i++
				}
				tokens = append(tokens, strings.ToUpper(sql[start:i]))
			} else {
				i++
			}
		}
	}
	return tokens, multi, lastSemi
}

func firstKeyword(sql string) string {
	tokens, _, _ := scanSQL(sql)
	for _, t := range tokens {
		if t != "(" {
			return t
		}
	}
	return ""
}

func isMutation(sql string) bool {
	tokens, multi, _ := scanSQL(sql)
	if multi || len(tokens) == 0 {
		return true
	}
	firstIdx, baseDepth := 0, 0
	for firstIdx < len(tokens) && tokens[firstIdx] == "(" {
		firstIdx++
		baseDepth++
	}
	if firstIdx >= len(tokens) || !readKeywords[tokens[firstIdx]] {
		return true
	}
	first := tokens[firstIdx]
	for i := firstIdx; i < len(tokens); i++ {
		w := tokens[i]
		if writeKeywords[w] || (w == "FOR" && i+1 < len(tokens) && (tokens[i+1] == "UPDATE" || tokens[i+1] == "SHARE")) {
			return true
		}
	}
	switch first {
	case "WITH":
		if firstIdx+1 < len(tokens) && (tokens[firstIdx+1] == "FUNCTION" || tokens[firstIdx+1] == "PROCEDURE") {
			return true
		}
	case "SELECT":
		depth := baseDepth
		for _, w := range tokens[firstIdx+1:] {
			if w == "(" {
				depth++
			} else if w == ")" && depth > 0 {
				depth--
			} else if depth == baseDepth {
				if w == "FROM" {
					break
				}
				if w == "INTO" {
					return true
				}
			}
		}
	case "EXPLAIN":
		for _, w := range tokens[firstIdx+1:] {
			if w == "ANALYZE" || w == "INTO" {
				return true
			}
		}
	}
	return false
}

func returnsRows(sql string) bool { k := firstKeyword(sql); return k == "SELECT" || k == "WITH" }
func isDDL(sql string) bool       { return ddlKeywords[firstKeyword(sql)] }
func isPLSQL(sql string) bool     { k := firstKeyword(sql); return k == "BEGIN" || k == "DECLARE" || k == "CALL" }

func transactionControl(sql string) string {
	tokens, multi, _ := scanSQL(sql)
	if multi || len(tokens) == 0 {
		return ""
	}
	switch tokens[0] {
	case "COMMIT":
		return "commit"
	case "ROLLBACK":
		for _, t := range tokens[1:] {
			if t == "TO" {
				return ""
			}
		}
		return "rollback"
	}
	return ""
}

func isPLSQLText(sql string) bool {
	tokens, _, _ := scanSQL(sql)
	if len(tokens) == 0 {
		return false
	}
	if tokens[0] == "BEGIN" || tokens[0] == "DECLARE" {
		return true
	}
	if tokens[0] != "CREATE" {
		return false
	}
	i := 1
	if i+1 < len(tokens) && tokens[i] == "OR" && tokens[i+1] == "REPLACE" {
		i += 2
	}
	for i < len(tokens) && (tokens[i] == "EDITIONABLE" || tokens[i] == "NONEDITIONABLE" || tokens[i] == "FORCE" || tokens[i] == "NOFORCE") {
		i++
	}
	return i < len(tokens) && plsqlUnits[tokens[i]]
}

func stripTerminator(sql string) string {
	trimmed := strings.TrimSpace(sql)
	if isPLSQLText(trimmed) {
		return trimmed
	}
	_, multi, lastSemi := scanSQL(trimmed)
	if multi || lastSemi < 0 {
		return trimmed
	}
	return strings.TrimSpace(trimmed[:lastSemi] + trimmed[lastSemi+1:])
}
