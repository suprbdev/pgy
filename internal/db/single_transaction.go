package db

import (
    "context"
    "fmt"
    "strings"
)

// StatementError is the failure of one statement of a migration applied by
// ApplyMigrations.
type StatementError struct {
    Migration string // file name
    Index     int    // 1-based position of the statement in the migration
    Count     int    // number of statements in the migration
    Statement string
    Err       error
}

func (e *StatementError) Error() string {
    return fmt.Sprintf("%s: statement %d of %d (%s): %v", e.Migration, e.Index, e.Count, StatementSummary(e.Statement), e.Err)
}

func (e *StatementError) Unwrap() error { return e.Err }

// ApplyMigrations applies ms in order in one transaction and records each in
// its RecordIn table, so that either all of them are applied or none is.
// lockTimeout and statementTimeout, when set, are transaction-local. The
// NoTransaction and NewSession fields of ms are ignored: check ms with
// CheckSingleTransaction first. A statement's failure is a *StatementError.
func ApplyMigrations(ctx context.Context, pool *PoolShim, ms []Migration, lockTimeout, statementTimeout string) error {
    tx, err := pool.Begin(ctx)
    if err != nil { return err }
    defer func() { _ = tx.Rollback(ctx) }()
    for _, setting := range [][2]string{{"lock_timeout", lockTimeout}, {"statement_timeout", statementTimeout}} {
        if setting[1] == "" { continue }
        if _, err := tx.Exec(ctx, "select set_config($1, $2, true)", setting[0], setting[1]); err != nil {
            return fmt.Errorf("set %s: %w", setting[0], err)
        }
    }
    for _, m := range ms {
        stmts := migrationStatements(m.SQL)
        for i, stmt := range stmts {
            if _, err := tx.Exec(ctx, stmt); err != nil {
                return &StatementError{Migration: m.Name, Index: i + 1, Count: len(stmts), Statement: stmt, Err: err}
            }
        }
        if err := record(ctx, tx, m); err != nil { return err }
    }
    if err := tx.Commit(ctx); err != nil { return fmt.Errorf("commit: %w", err) }
    return nil
}

// CheckSingleTransaction reports, before anything runs, why ms cannot be
// applied together in one transaction: a migration marked with
// NewSessionDirective, or with NoTransactionDirective unless
// includeNoTransaction is set, which leaves its statements to the other
// checks; a statement PostgreSQL refuses inside a transaction block
// (VACUUM, CREATE/DROP INDEX CONCURRENTLY, REINDEX ... CONCURRENTLY and
// REINDEX SCHEMA, DATABASE or SYSTEM, CREATE/DROP DATABASE, CREATE/DROP
// TABLESPACE, ALTER DATABASE ... SET TABLESPACE, ALTER SYSTEM, DETACH
// PARTITION ... CONCURRENTLY, CLUSTER without a table, DISCARD ALL, CREATE
// SUBSCRIPTION unless create_slot or connect is false, ALTER SUBSCRIPTION
// that refreshes publications); a transaction control statement (BEGIN,
// COMMIT, ROLLBACK, ...), which would end the transaction early; or ALTER
// TYPE ... ADD VALUE followed by a statement containing the new value's
// literal, since PostgreSQL rejects the use of an enum value added in the
// same transaction. The last check matches the literal's text, so an
// unrelated string equal to the value also trips it. It returns nil when
// ms may run in one transaction.
func CheckSingleTransaction(ms []Migration, includeNoTransaction bool) error {
    type added struct{ migration, literal, stmt string }
    var values []added
    for _, m := range ms {
        if HasNewSessionDirective(m.SQL) {
            return fmt.Errorf("%s runs each statement in a session of its own (%s), so it cannot be applied in a single transaction", m.Name, NewSessionDirective)
        }
        for _, stmt := range migrationStatements(m.SQL) {
            toks := sqlTokens(stmt)
            if reason := outsideTransactionOnly(toks); reason != "" {
                return fmt.Errorf("%s: %s cannot run in a single transaction: %s", m.Name, reason, StatementSummary(stmt))
            }
            lit := addedEnumValue(toks)
            for _, v := range values {
                if lit == "" && usesLiteral(toks, v.literal) {
                    return fmt.Errorf("%s: %s uses enum value %s, added by %s in %s; PostgreSQL rejects a new enum value before the transaction that added it commits, so these cannot be applied in a single transaction", m.Name, StatementSummary(stmt), v.literal, StatementSummary(v.stmt), v.migration)
                }
            }
            if lit != "" {
                values = append(values, added{m.Name, lit, stmt})
            }
        }
        if !includeNoTransaction && HasNoTransactionDirective(m.SQL) {
            return fmt.Errorf("%s is marked to run without a transaction (%s); PostgreSQL accepts its statements inside one, so --single-transaction=all includes it, holding the locks of the migrations before it while it runs", m.Name, NoTransactionDirective)
        }
    }
    return nil
}

// StatementSummary returns stmt without leading comments, on one line and
// cut to 80 characters, for messages.
func StatementSummary(stmt string) string {
    s := stripLeadingComments(stmt)
    s = strings.Join(strings.Fields(s), " ")
    if r := []rune(s); len(r) > 80 { s = string(r[:77]) + "..." }
    return s
}

func stripLeadingComments(s string) string {
    for {
        s = strings.TrimSpace(s)
        switch {
        case strings.HasPrefix(s, "--"):
            if i := strings.IndexByte(s, '\n'); i >= 0 { s = s[i+1:] } else { return "" }
        case strings.HasPrefix(s, "/*"):
            depth, i := 0, 0
            for i < len(s) {
                if strings.HasPrefix(s[i:], "/*") {
                    depth++
                    i += 2
                } else if strings.HasPrefix(s[i:], "*/") {
                    depth--
                    i += 2
                    if depth == 0 { break }
                } else {
                    i++
                }
            }
            s = s[i:]
        default:
            return s
        }
    }
}

type tokenKind int

const (
    tokWord   tokenKind = iota // unquoted identifier or keyword, lower-cased
    tokIdent                   // "quoted identifier"
    tokString                  // string literal as written, quotes included
    tokDollar                  // dollar-quoted string, delimiters included
    tokOther                   // any other character
)

type sqlToken struct {
    kind tokenKind
    text string
}

// sqlTokens splits one statement into tokens, dropping comments and
// whitespace. Numbers come out as tokOther runs of single characters.
func sqlTokens(stmt string) []sqlToken {
    var out []sqlToken
    n := len(stmt)
    for i := 0; i < n; {
        c := stmt[i]
        switch {
        case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
            i++
        case c == '-' && i+1 < n && stmt[i+1] == '-':
            for i < n && stmt[i] != '\n' { i++ }
        case c == '/' && i+1 < n && stmt[i+1] == '*':
            rest := stripLeadingComments(stmt[i:])
            i = n - len(rest)
        case (c == 'E' || c == 'e') && i+1 < n && stmt[i+1] == '\'':
            j := i + 2
            for j < n {
                if stmt[j] == '\\' { j += 2; continue }
                if stmt[j] == '\'' {
                    if j+1 < n && stmt[j+1] == '\'' { j += 2; continue }
                    break
                }
                j++
            }
            j = min(j+1, n)
            out = append(out, sqlToken{tokString, stmt[i:j]})
            i = j
        case c == '\'' || c == '"':
            j := i + 1
            for j < n {
                if stmt[j] == c {
                    if j+1 < n && stmt[j+1] == c { j += 2; continue }
                    break
                }
                j++
            }
            j = min(j+1, n)
            kind := tokString
            if c == '"' { kind = tokIdent }
            out = append(out, sqlToken{kind, stmt[i:j]})
            i = j
        case c == '$':
            j := i + 1
            for j < n && isDollarTagChar(stmt[j]) { j++ }
            if j < n && stmt[j] == '$' && (j == i+1 || !isDigit(stmt[i+1])) {
                tag := stmt[i : j+1]
                end := strings.Index(stmt[j+1:], tag)
                k := n
                if end >= 0 { k = j + 1 + end + len(tag) }
                out = append(out, sqlToken{tokDollar, stmt[i:k]})
                i = k
                continue
            }
            out = append(out, sqlToken{tokOther, "$"})
            i++
        case isIdentStart(c):
            j := i
            for j < n && (isDollarTagChar(stmt[j]) || stmt[j] == '$') { j++ }
            out = append(out, sqlToken{tokWord, strings.ToLower(stmt[i:j])})
            i = j
        default:
            out = append(out, sqlToken{tokOther, string(c)})
            i++
        }
    }
    return out
}

// words returns the lower-cased text of toks, with "" for tokens that are
// not unquoted words.
func words(toks []sqlToken) []string {
    out := make([]string, len(toks))
    for i, t := range toks {
        if t.kind == tokWord { out[i] = t.text }
    }
    return out
}

// skipParens returns the index after a parenthesized group starting at i,
// or i when toks[i] is not "(".
func skipParens(toks []sqlToken, i int) int {
    if i >= len(toks) || toks[i].kind != tokOther || toks[i].text != "(" { return i }
    depth := 0
    for ; i < len(toks); i++ {
        if toks[i].kind != tokOther { continue }
        switch toks[i].text {
        case "(":
            depth++
        case ")":
            depth--
            if depth == 0 { return i + 1 }
        }
    }
    return i
}

func hasWord(w []string, word string) bool {
    for _, x := range w {
        if x == word { return true }
    }
    return false
}

// optionIs reports whether the words contain name = value (or name value).
func optionIs(toks []sqlToken, name string, values ...string) bool {
    for i, t := range toks {
        if t.kind != tokWord || t.text != name { continue }
        j := i + 1
        if j < len(toks) && toks[j].kind == tokOther && toks[j].text == "=" { j++ }
        if j >= len(toks) { return false }
        v := strings.ToLower(strings.Trim(toks[j].text, "'"))
        for _, want := range values {
            if v == want { return true }
        }
    }
    return false
}

// outsideTransactionOnly names the statement kind of toks when PostgreSQL
// refuses to run it inside a transaction block or it would end the
// transaction, and returns "" otherwise.
func outsideTransactionOnly(toks []sqlToken) string {
    w := words(toks)
    at := func(i int) string {
        if i < len(w) { return w[i] }
        return ""
    }
    switch at(0) {
    case "vacuum":
        return "VACUUM"
    case "begin", "start", "commit", "end", "abort":
        return "transaction control statement " + strings.ToUpper(at(0))
    case "rollback":
        if at(1) == "to" || (at(2) == "to" && (at(1) == "work" || at(1) == "transaction")) { return "" }
        return "transaction control statement ROLLBACK"
    case "prepare":
        if at(1) == "transaction" { return "PREPARE TRANSACTION" }
    case "discard":
        if at(1) == "all" { return "DISCARD ALL" }
    case "cluster":
        if skipParens(toks, 1) >= len(toks) { return "CLUSTER without a table" }
    case "reindex":
        i := 1
        if j := skipParens(toks, i); j > i {
            if hasWord(w[i:j], "concurrently") { return "REINDEX ... CONCURRENTLY" }
            i = j
        }
        switch at(i) {
        case "schema", "database", "system":
            return "REINDEX " + strings.ToUpper(at(i))
        }
        if at(i+1) == "concurrently" { return "REINDEX ... CONCURRENTLY" }
    case "create":
        i := 1
        if at(i) == "unique" { i++ }
        switch {
        case at(i) == "index" && at(i+1) == "concurrently":
            return "CREATE INDEX CONCURRENTLY"
        case at(1) == "database":
            return "CREATE DATABASE"
        case at(1) == "tablespace":
            return "CREATE TABLESPACE"
        case at(1) == "subscription":
            if !optionIs(toks, "create_slot", "false", "off", "0") && !optionIs(toks, "connect", "false", "off", "0") {
                return "CREATE SUBSCRIPTION (create_slot is true unless it or connect is set to false)"
            }
        }
    case "drop":
        switch {
        case at(1) == "index" && at(2) == "concurrently":
            return "DROP INDEX CONCURRENTLY"
        case at(1) == "database":
            return "DROP DATABASE"
        case at(1) == "tablespace":
            return "DROP TABLESPACE"
        }
    case "alter":
        switch at(1) {
        case "system":
            return "ALTER SYSTEM"
        case "database":
            if at(3) == "set" && at(4) == "tablespace" { return "ALTER DATABASE ... SET TABLESPACE" }
        case "table":
            for i := 2; i+1 < len(w); i++ {
                if w[i] == "detach" && w[i+1] == "partition" && hasWord(w[i+2:], "concurrently") { return "DETACH PARTITION ... CONCURRENTLY" }
            }
        case "subscription":
            if at(3) == "refresh" { return "ALTER SUBSCRIPTION ... REFRESH PUBLICATION" }
            for i := 3; i+1 < len(w); i++ {
                if (w[i] == "set" || w[i] == "add" || w[i] == "drop") && w[i+1] == "publication" && !optionIs(toks, "refresh", "false", "off", "0") {
                    return "ALTER SUBSCRIPTION ... " + strings.ToUpper(w[i]) + " PUBLICATION (refresh is true unless set to false)"
                }
            }
        }
    }
    return ""
}

// addedEnumValue returns the literal of the value an ALTER TYPE ... ADD
// VALUE statement adds, as written, or "".
func addedEnumValue(toks []sqlToken) string {
    w := words(toks)
    if len(w) < 2 || w[0] != "alter" || w[1] != "type" { return "" }
    for i := 2; i+1 < len(toks); i++ {
        if w[i] != "add" || w[i+1] != "value" { continue }
        j := i + 2
        if j+2 < len(toks) && w[j] == "if" && w[j+1] == "not" && w[j+2] == "exists" { j += 3 }
        if j < len(toks) && toks[j].kind == tokString { return toks[j].text }
        return ""
    }
    return ""
}

// usesLiteral reports whether toks hold the string literal lit, or, in a
// DO block or a LANGUAGE sql routine, whose body is analyzed when the
// statement runs, a dollar-quoted body containing it.
func usesLiteral(toks []sqlToken, lit string) bool {
    w := words(toks)
    runsBody := len(w) > 0 && w[0] == "do"
    for i := 0; i+1 < len(w); i++ {
        if w[i] == "language" && w[i+1] == "sql" { runsBody = true }
    }
    for _, t := range toks {
        switch t.kind {
        case tokString:
            if t.text == lit { return true }
        case tokDollar:
            if runsBody && strings.Contains(t.text, lit) { return true }
        }
    }
    return false
}
