package diff

import (
	"regexp"
	"strings"
)

// returnsChanged reports whether a function's declared return type differs
// from the live one, in the type, in SETOF or, for RETURNS TABLE, in the
// names, types or order of the columns. Schema qualifiers are ignored, and so
// are type modifiers, which PostgreSQL doesn't keep in a function's result
// type. An unknown type on either side never counts as changed, nor does one
// still written with %TYPE, whose column ResolveColumnTypes doesn't know.
func returnsChanged(desired, live string) bool {
	desired, live = withoutSQLComments(desired), withoutSQLComments(live)
	if desired == "" || live == "" {
		return false
	}
	want, wantTable := returnTableColumns(desired)
	have, haveTable := returnTableColumns(live)
	if wantTable != haveTable || len(want) != len(have) {
		return true
	}
	if !wantTable {
		return returnTypeChanged(desired, live)
	}
	for i := range want {
		if foldedIdent(want[i].name) != foldedIdent(have[i].name) || returnTypeChanged(want[i].typ, have[i].typ) {
			return true
		}
	}
	return false
}

// returnTypeChanged is returnsChanged for a "[setof] type".
func returnTypeChanged(desired, live string) bool {
	want, have := returnTypeKey(desired), returnTypeKey(live)
	if hasColumnTypeRef(desired) {
		return strings.HasPrefix(want, "setof ") != strings.HasPrefix(have, "setof ")
	}
	return want != have
}

// returnColumn is a column of RETURNS TABLE as it is written, its name with
// any double quotes.
type returnColumn struct{ name, typ string }

var (
	returnTableRe  = regexp.MustCompile(`(?is)^table\s*\((.*)\)$`)
	returnColumnRe = regexp.MustCompile(`(?s)^("(?:[^"]|"")*"|[^\s"]+)\s*(.*)$`)
	sqlCommentRe   = regexp.MustCompile(`(?s)"(?:[^"]|"")*"|--[^\n]*|/\*.*?\*/`)
)

// returnTableColumns returns the columns of a "table(...)" return type; ok
// is false for any other type.
func returnTableColumns(returns string) (cols []returnColumn, ok bool) {
	m := returnTableRe.FindStringSubmatch(strings.TrimSpace(returns))
	if m == nil {
		return nil, false
	}
	for _, c := range splitTopLevelQuotedParens(m[1]) {
		c = strings.TrimSpace(c)
		if cm := returnColumnRe.FindStringSubmatch(c); cm != nil {
			cols = append(cols, returnColumn{name: cm[1], typ: cm[2]})
		} else {
			cols = append(cols, returnColumn{typ: c})
		}
	}
	return cols, true
}

// withoutSQLComments removes the comments and outer whitespace from s.
func withoutSQLComments(s string) string {
	return strings.TrimSpace(sqlCommentRe.ReplaceAllStringFunc(s, func(m string) string {
		if m[0] == '"' {
			return m
		}
		return " "
	}))
}

// foldedIdent returns the name PostgreSQL reads an identifier in SQL as: one
// in double quotes as it is, any other with its ASCII letters in lower case,
// both truncated.
func foldedIdent(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return truncateIdent(unquote(s, '"'))
	}
	return truncateIdent(strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s))
}

// returnTypeSpellings maps spellings normalizeColumnType leaves alone to
// ones it knows.
var returnTypeSpellings = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`\s+array\s*(?:\[\d*\])?$`), "[]"},
	{regexp.MustCompile(`^(?:national char(?:acter)?|nchar|bpchar)\b`), "character"},
	{regexp.MustCompile(`^dec\b`), "numeric"},
}

var typmodRe = regexp.MustCompile(`\([^()]*\)`)

// returnTypeKey returns the form in which returnsChanged compares a
// "[setof] type".
func returnTypeKey(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	setof := ""
	if rest, ok := strings.CutPrefix(s, "setof "); ok {
		setof, s = "setof ", rest
	}
	for _, sp := range returnTypeSpellings {
		s = sp.re.ReplaceAllString(s, sp.repl)
	}
	s = withoutArgTypmods(normalizeColumnType(s))
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		s = s[i+1:]
	}
	return setof + strings.TrimSpace(s)
}

// mapReturnTypes returns a live return type, as pg_get_function_result
// prints it, with each type it names replaced by f(type).
func mapReturnTypes(returns string, f func(string) string) string {
	if cols, ok := returnTableColumns(returns); ok {
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = c.name + " " + f(c.typ)
		}
		return "TABLE(" + strings.Join(parts, ", ") + ")"
	}
	if rest, ok := strings.CutPrefix(returns, "SETOF "); ok {
		return "SETOF " + f(rest)
	}
	return f(returns)
}
