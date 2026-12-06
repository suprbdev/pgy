package db

import "strings"

// ExpressionNames returns the names SQL expression expr may use as column
// references, in the order they appear: unquoted words lower-cased, and
// quoted identifiers with their quotes removed and "" unescaped. Words
// inside string literals, dollar-quoted strings and comments are skipped,
// as are names followed by "(" (function calls) and type names right after
// "::". Keywords such as and or case come back too, so callers compare the
// names against the columns they know.
func ExpressionNames(expr string) []string {
    toks := sqlTokens(expr)
    var out []string
    for i, t := range toks {
        name := ""
        switch t.kind {
        case tokWord:
            name = t.text
        case tokIdent:
            name = strings.ReplaceAll(strings.TrimSuffix(t.text[1:], `"`), `""`, `"`)
        default:
            continue
        }
        if i+1 < len(toks) && toks[i+1].kind == tokOther && toks[i+1].text == "(" { continue }
        if i >= 2 && toks[i-1].kind == tokOther && toks[i-1].text == ":" && toks[i-2].kind == tokOther && toks[i-2].text == ":" { continue }
        out = append(out, name)
    }
    return out
}
