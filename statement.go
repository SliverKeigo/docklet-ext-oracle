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

// Statements Oracle commits around by itself.
var ddlKeywords = map[string]bool{
	"CREATE": true, "ALTER": true, "DROP": true, "TRUNCATE": true, "RENAME": true, "GRANT": true,
	"REVOKE": true, "COMMENT": true, "ANALYZE": true, "PURGE": true, "FLASHBACK": true, "AUDIT": true, "NOAUDIT": true,
}

func isDDL(sql string) bool {
	return ddlKeywords[firstKeyword(sql)]
}

// transactionControl: "commit" or "rollback" for a statement that ends the
// transaction (ROLLBACK TO SAVEPOINT does not: it runs in it), else "".
func transactionControl(sql string) string {
	words := strings.Fields(strings.ToUpper(strings.TrimRight(strings.TrimSpace(sql), ";")))
	if len(words) == 0 {
		return ""
	}
	switch words[0] {
	case "COMMIT":
		return "commit"
	case "ROLLBACK":
		if len(words) > 1 && (words[1] == "TO" || len(words) > 2 && words[2] == "TO") {
			return ""
		}
		return "rollback"
	}
	return ""
}

func isPLSQL(sql string) bool {
	k := firstKeyword(sql)
	return k == "BEGIN" || k == "DECLARE" || k == "CALL"
}

// What CREATE [OR REPLACE] [EDITIONABLE] makes that is PL/SQL.
var plsqlUnits = map[string]bool{
	"PROCEDURE": true, "FUNCTION": true, "PACKAGE": true, "TRIGGER": true, "TYPE": true, "LIBRARY": true,
}

// isPLSQLText: an anonymous block or a stored unit, whose `END;` is part of it.
func isPLSQLText(sql string) bool {
	words := strings.Fields(strings.ToUpper(sql))
	if len(words) == 0 {
		return false
	}
	first := strings.TrimRight(words[0], ";")
	if first == "BEGIN" || first == "DECLARE" {
		return true
	}
	if first != "CREATE" {
		return false
	}
	i := 1
	if i+1 < len(words) && words[i] == "OR" && words[i+1] == "REPLACE" {
		i += 2
	}
	if i < len(words) && (words[i] == "EDITIONABLE" || words[i] == "NONEDITIONABLE") {
		i++
	}
	return i < len(words) && plsqlUnits[words[i]]
}

// stripTerminator: Oracle rejects a trailing `;` on SQL statements
// (ORA-00911), but PL/SQL needs its own (a stored unit without it
// compiles with PLS-00103).
func stripTerminator(sql string) string {
	trimmed := strings.TrimSpace(sql)
	if isPLSQLText(trimmed) {
		return trimmed
	}
	return strings.TrimSpace(strings.TrimRight(trimmed, ";"))
}
