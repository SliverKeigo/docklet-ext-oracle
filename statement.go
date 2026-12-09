package main

import "strings"

// Read statements, as docklet-driver-api's `statement::classify` has them.
var readKeywords = map[string]bool{
	"SELECT": true, "WITH": true, "EXPLAIN": true, "SHOW": true, "DESCRIBE": true, "DESC": true, "VALUES": true,
}

// firstKeyword skips whitespace, comments and opening parentheses.
func firstKeyword(sql string) string {
	rest := sql
	for {
		rest = strings.TrimLeft(rest, " \t\r\n\f\v(")
		if after, ok := strings.CutPrefix(rest, "--"); ok {
			_, tail, found := strings.Cut(after, "\n")
			if !found {
				tail = ""
			}
			rest = tail
		} else if after, ok := strings.CutPrefix(rest, "/*"); ok {
			_, tail, found := strings.Cut(after, "*/")
			if !found {
				tail = ""
			}
			rest = tail
		} else {
			break
		}
	}
	end := strings.IndexFunc(rest, func(c rune) bool {
		return !(c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z')
	})
	if end < 0 {
		end = len(rest)
	}
	return strings.ToUpper(rest[:end])
}

// isMutation: anything not known to only read, so the safe default is to ask.
func isMutation(sql string) bool {
	return !readKeywords[firstKeyword(sql)]
}

// returnsRows: the statements Oracle answers with a result set.
func returnsRows(sql string) bool {
	k := firstKeyword(sql)
	return k == "SELECT" || k == "WITH"
}

func isPLSQL(sql string) bool {
	k := firstKeyword(sql)
	return k == "BEGIN" || k == "DECLARE" || k == "CALL"
}

// stripTerminator: Oracle rejects a trailing `;` on SQL statements
// (ORA-00911), but PL/SQL blocks need theirs.
func stripTerminator(sql string) string {
	trimmed := strings.TrimSpace(sql)
	upper := strings.ToUpper(trimmed)
	if strings.HasPrefix(upper, "BEGIN") || strings.HasPrefix(upper, "DECLARE") {
		return trimmed
	}
	return strings.TrimSpace(strings.TrimRight(trimmed, ";"))
}
