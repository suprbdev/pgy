package group

import (
    "strings"

    "github.com/suprbdev/pgy/internal/diff"
)

const marker = "-- pgy:group"

const (
    suffixExtensionUpdates = "extension_updates"
    suffixEnumValues       = "enum_values"
    suffixConcurrent       = "concurrent"
)

type Section struct {
    Name string
    SQL  string
}

// Render renders steps as buffer sections, one per step. A step that
// updates extensions gets a "<name>_extension_updates" section first,
// holding the ALTER EXTENSION ... UPDATE statements behind the new-session
// directive; a step that adds enum labels gets a "<name>_enum_values"
// section before it holding the ADD VALUE statements, and a step with
// statements that cannot run in a transaction gets a "<name>_concurrent"
// section after it holding them behind the no-transaction directive, so
// commit writes each to its own migration file.
func Render(steps []Step) string {
    var b strings.Builder
    section := func(name, sql string) {
        if b.Len() > 0 { b.WriteString("\n") }
        b.WriteString(strings.TrimRight(marker+" "+name, " ") + "\n")
        b.WriteString(sql)
    }
    suffixed := func(name, suffix string) string {
        if name == "" { return suffix }
        return name + "_" + suffix
    }
    for _, s := range steps {
        if !hasStatements(s.Plan) { continue }
        if u := diff.RenderExtensionUpdates(s.Plan); u != "" { section(suffixed(s.Name, suffixExtensionUpdates), u) }
        if p := diff.RenderPrelude(s.Plan); p != "" { section(suffixed(s.Name, suffixEnumValues), p) }
        if sql := diff.RenderMain(s.Plan); sql != "" || len(s.Plan.Concurrent)+len(s.Plan.Prelude)+len(s.Plan.ExtensionUpdates) == 0 { section(s.Name, sql) }
        if c := diff.RenderConcurrent(s.Plan); c != "" { section(suffixed(s.Name, suffixConcurrent), c) }
    }
    return b.String()
}

// SplitName splits the name of a section into the names of the files or
// directories it joins and the suffix Render gave it, "" when it has none.
func SplitName(name string) (members []string, suffix string) {
    for _, s := range []string{suffixExtensionUpdates, suffixEnumValues, suffixConcurrent} {
        if name == s { return nil, s }
        if stem, ok := strings.CutSuffix(name, "_"+s); ok {
            name, suffix = stem, s
            break
        }
    }
    if name == "" { return nil, suffix }
    return strings.Split(name, "+"), suffix
}

func Parse(sql string) []Section {
    var out []Section
    var lead, body []string
    found := false
    flush := func() {
        if len(out) > 0 { out[len(out)-1].SQL = joinBody(body) }
        body = nil
    }
    for _, ln := range strings.SplitAfter(sql, "\n") {
        if name, ok := markerName(ln); ok {
            if !found {
                lead = body
                body = nil
            }
            flush()
            found = true
            out = append(out, Section{Name: name})
            continue
        }
        body = append(body, ln)
    }
    if !found { return nil }
    flush()
    if s := joinBody(lead); s != "" { out = append([]Section{{SQL: s}}, out...) }
    return out
}

func markerName(line string) (string, bool) {
    s := strings.TrimSpace(line)
    if !strings.HasPrefix(s, marker) { return "", false }
    rest := s[len(marker):]
    if rest != "" && rest[0] != ' ' && rest[0] != '\t' { return "", false }
    return strings.TrimSpace(rest), true
}

func joinBody(lines []string) string {
    s := strings.TrimSpace(strings.Join(lines, ""))
    if s == "" { return "" }
    return s + "\n"
}
