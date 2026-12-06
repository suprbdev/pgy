package diff

import (
    "github.com/suprbdev/pgy/internal/db"
    "github.com/suprbdev/pgy/internal/schema"
)

// generatedAfterInputs reorders names, the columns of dt in the order the
// plan visits them, so that each generated column comes after every column
// in names that added reports as added and its expression uses, also
// through other generated columns. Columns with no such dependency keep
// their relative order. Columns caught in a cycle keep their order after
// the others.
func generatedAfterInputs(names []string, dt *schema.Table, added func(string) bool) []string {
    pos := make(map[string]int, len(names))
    for i, cn := range names { pos[cn] = i }
    after := make([][]int, len(names))
    pending := make([]int, len(names))
    edges := false
    for i, cn := range names {
        c := dt.Columns[cn]
        if c == nil || c.Generated == "" { continue }
        seen := map[int]bool{}
        for _, ref := range db.ExpressionNames(c.Generated) {
            j, ok := pos[ref]
            if !ok || j == i || seen[j] || !added(ref) { continue }
            seen[j] = true
            after[j] = append(after[j], i)
            pending[i]++
            edges = true
        }
    }
    if !edges { return names }
    out := make([]string, 0, len(names))
    done := make([]bool, len(names))
    for len(out) < len(names) {
        next := -1
        for i := range names {
            if !done[i] && pending[i] == 0 { next = i; break }
        }
        if next < 0 {
            for i, cn := range names {
                if !done[i] { out = append(out, cn) }
            }
            break
        }
        done[next] = true
        out = append(out, names[next])
        for _, k := range after[next] { pending[k]-- }
    }
    return out
}
