package group

import (
    "fmt"
    "path"
    "path/filepath"
    "slices"
    "sort"
    "strings"

    "github.com/suprbdev/pgy/internal/diff"
    "github.com/suprbdev/pgy/internal/schema"
)

const (
    ModeFile = "file"
    ModeDir  = "dir"
)

type Group struct {
    Name  string
    Files []string
    // members holds the groups that a joined group was made from.
    members []Group
}

type Step struct {
    Name string
    Plan *diff.PlanDiff
}

func Split(paths []string, mode string) ([]Group, error) {
    if mode != ModeFile && mode != ModeDir {
        return nil, fmt.Errorf("invalid split mode %q (expected %q or %q)", mode, ModeFile, ModeDir)
    }
    root := commonDir(paths)
    var groups []Group
    pos := map[string]int{}
    for _, p := range paths {
        rel, err := filepath.Rel(root, p)
        if err != nil { rel = p }
        rel = filepath.ToSlash(rel)
        name := strings.TrimSuffix(rel, path.Ext(rel))
        if mode == ModeDir {
            name = path.Dir(rel)
            if name == "." { name = dirName(root) }
        }
        if i, ok := pos[name]; ok {
            groups[i].Files = append(groups[i].Files, p)
            continue
        }
        pos[name] = len(groups)
        groups = append(groups, Group{Name: name, Files: []string{p}})
    }
    return groups, nil
}

func commonDir(paths []string) string {
    var common []string
    for i, p := range paths {
        parts := strings.Split(filepath.ToSlash(filepath.Dir(filepath.Clean(p))), "/")
        if i == 0 {
            common = parts
            continue
        }
        n := 0
        for n < len(common) && n < len(parts) && common[n] == parts[n] { n++ }
        common = common[:n]
    }
    switch {
    case len(common) == 0:
        return "."
    case len(common) == 1 && common[0] == "":
        return "/"
    }
    return filepath.FromSlash(strings.Join(common, "/"))
}

func dirName(dir string) string {
    if abs, err := filepath.Abs(dir); err == nil { dir = abs }
    if name := filepath.Base(dir); name != "." && name != string(filepath.Separator) { return name }
    return "schema"
}

func Plan(live *diff.Live, paths []string, groups []Group, opts diff.Options) ([]Step, error) {
    files := map[string]*schema.Database{}
    for _, p := range paths {
        if _, ok := files[p]; ok { continue }
        d, err := schema.Load(p)
        if err != nil { return nil, err }
        files[p] = d
    }
    merge := func(include func(string) bool) *schema.Database {
        dbs := make([]*schema.Database, 0, len(paths))
        for _, p := range paths {
            if include(p) { dbs = append(dbs, files[p]) }
        }
        return schema.Merge(dbs)
    }
    full := merge(func(string) bool { return true })
    for p, d := range files { files[p] = diff.ResolveColumnTypes(live, d, full, opts) }
    full = diff.ResolveColumnTypes(live, full, full, opts)
    ix := newIndex(full)
    ordered := order(groups, files, ix, diff.Recreations(live, full, opts), rowEdges(groups, paths, files, diff.RowReferences(live, full)))
    declaredBy := lastDeclaring(ordered, files)
    waitsFor := diff.DeletesWaitFor(live, full)
    renamed := diff.AfterRenames(live, full)
    var laterDrops []string
    if len(ordered) > 1 && opts.Unsafe && hasRows(full) {
        whole := diff.PlanWith(live, full, opts)
        laterDrops = slices.Concat(whole.Drops, whole.EarlyDrops)
    }

    upTo := func(include func(string) bool, prev *schema.Database, last bool) (*schema.Database, map[string]bool) {
        cur := merge(include)
        cur.Extensions = full.Extensions
        cur.Roles = full.Roles
        cur.DefaultPrivileges = full.DefaultPrivileges
        cur.DatabaseSettings = full.DatabaseSettings
        cur.Languages, cur.ForeignDataWrappers = full.Languages, full.ForeignDataWrappers
        cur.EventTriggers, cur.Publications = nil, nil
        if last { cur.EventTriggers, cur.Publications = full.EventTriggers, full.Publications }
        waiting := (&availability{ix: ix, cur: cur, live: live, renamed: renamed}).deferUnready()
        diff.ShareSchemaGrants(renamed, full, cur)
        if prev != nil {
            for k, vw := range cur.Views {
                if pv := prev.Views[k]; vw != nil && pv != nil {
                    rules, replaced := withoutReplace(vw.Rules, pv.Rules)
                    if !vw.Replace && !replaced { continue }
                    c := *vw
                    c.Replace, c.Rules = false, rules
                    cur.Views[k] = &c
                }
            }
            for k, t := range cur.Tables {
                if pt := prev.Tables[k]; t != nil && pt != nil {
                    if rules, replaced := withoutReplace(t.Rules, pt.Rules); replaced {
                        c := *t
                        c.Rules = rules
                        cur.Tables[k] = &c
                    }
                }
            }
            for k, f := range cur.Functions {
                if f != nil && f.Replace && prev.Functions[k] != nil {
                    c := *f
                    c.Replace = false
                    cur.Functions[k] = &c
                }
            }
            for k, p := range cur.Procedures {
                if p != nil && p.Replace && prev.Procedures[k] != nil {
                    c := *p
                    c.Replace = false
                    cur.Procedures[k] = &c
                }
            }
        }
        return cur, waiting
    }

    steps := []Step{}
    included := map[string]bool{}
    var prev *schema.Database
    var pending []diff.Warning
    var dropped, ran []string
    settled, postponed := map[string]bool{}, map[string]bool{}
    for i, g := range ordered {
        for _, f := range g.Files { included[f] = true }
        last := i == len(ordered)-1
        cur, waiting := upTo(func(p string) bool { return included[p] }, prev, last)
        stepOpts := opts
        stepOpts.Earlier = ran
        if !last {
            now := map[string]bool{}
            for rel, at := range declaredBy {
                if at <= i && !settled[rel] && !waiting[rel] { now[rel], settled[rel] = true, true }
            }
            stepOpts.Settled = func(rel string) bool { return now[rel] }
            stepOpts.LaterDrops = laterDrops
            for again := true; again; {
                again = false
                for rel := range now {
                    if postponed[rel] || !slices.ContainsFunc(waitsFor[rel], func(r string) bool { return !settled[r] || postponed[r] }) { continue }
                    postponed[rel], again = true, true
                }
            }
            stepOpts.LaterRows = func(rel string) bool { return postponed[rel] }
        }
        before := diff.SimulateWith(live, prev, opts, dropped...)
        p := diff.PlanWith(before, cur, stepOpts)
        p.Warnings = append(pending, diff.KeepExisting(p.Warnings, live, full)...)
        pending = nil
        dropped = slices.Concat(dropped, p.EarlyDrops, p.Drops)
        ran = append(ran, statements(p)...)
        if hasStatements(p) {
            creates := func(m Group) bool {
                for _, f := range m.Files {
                    for fq := range files[f].Tables {
                        t := cur.Tables[fq]
                        if t != nil && !t.AttributeOnly() && before.Tables[fq] == nil && !opts.External.HasRelation(fq) { return true }
                    }
                }
                return false
            }
            name := contributors(g, p, creates, func(left map[string]bool) *diff.PlanDiff {
                without, _ := upTo(func(p string) bool { return included[p] && !left[p] }, prev, last)
                return diff.PlanWith(before, without, stepOpts)
            })
            steps = append(steps, Step{Name: name, Plan: p})
        } else {
            pending = p.Warnings
        }
        prev = cur
    }
    if len(pending) > 0 {
        if len(steps) > 0 {
            steps[len(steps)-1].Plan.Warnings = append(steps[len(steps)-1].Plan.Warnings, pending...)
        } else {
            steps = append(steps, Step{Plan: &diff.PlanDiff{Warnings: pending}})
        }
    }
    return steps, nil
}

// hasRows reports whether a table of d declares data rows.
func hasRows(d *schema.Database) bool {
    for _, t := range d.Tables {
        if t != nil && t.Data != nil && len(t.Data.Rows) > 0 { return true }
    }
    return false
}

// lastDeclaring returns, for each table and view the files of groups declare,
// the index of the last group that declares it. The step of that group drops
// the parts of it no file declares (see diff.Options.Settled), unless one of
// its live parts still waits for a later group (see
// availability.deferUnready): then the first step without such a part does,
// so that the part is replaced and not dropped.
func lastDeclaring(groups []Group, files map[string]*schema.Database) map[string]int {
    out := map[string]int{}
    for gi, g := range groups {
        for _, f := range g.Files {
            for _, r := range declared(files[f]) {
                if r.kind == kindTable || r.kind == kindView { out[r.key] = gi }
            }
        }
    }
    return out
}

// order returns groups in the order of their dependencies, those that depend
// on each other joined into one. So are the groups with a declaration of the
// same recreation: what uses a function is dropped before the function and
// created again after it, in one step. That step also has to come after
// everything else its tables and views refer to, since a later group would
// otherwise replace a part that is already gone, and be the last one when it
// needs a drop that only the last step makes. rows holds, for each group, the
// groups that write data rows its own statements need (see rowEdges).
func order(groups []Group, files map[string]*schema.Database, ix *index, recreations []diff.Recreation, rows []map[int]bool) []Group {
    n := len(groups)
    hard := make([]map[int]bool, n)
    soft := make([]map[int]bool, n)
    for i := range groups {
        hard[i] = map[int]bool{}
        soft[i] = map[int]bool{}
    }
    home := homes(groups, files)
    recreates := recreatingGroups(groups, files, recreations, hard)
    for gi, deps := range rows {
        for h := range deps { hard[gi][h] = true }
    }
    for gi, g := range groups {
        own := map[ref]bool{}
        for _, f := range g.Files {
            for _, r := range declared(files[f]) { own[r] = true }
        }
        link := func(set []map[int]bool, refs []ref) {
            for _, r := range refs {
                if h, ok := home[r]; ok && h != gi && !own[r] { set[gi][h] = true }
            }
        }
        for _, f := range g.Files {
            d := files[f]
            for fq, t := range d.Tables {
                if h, ok := home[ref{kindTable, fq}]; ok && h != gi && t != nil { hard[gi][h] = true }
            }
            collectEdges(d, ix, func(r []ref) { link(hard, r) }, func(r []ref) {
                if recreates[gi] { link(hard, r) } else { link(soft, r) }
            })
        }
    }

    comps := components(n, hard)
    comp := make([]int, n)
    for ci, members := range comps {
        for _, m := range members { comp[m] = ci }
    }
    nc := len(comps)
    chard := make([]map[int]bool, nc)
    csoft := make([]map[int]bool, nc)
    for ci := range comps {
        chard[ci] = map[int]bool{}
        csoft[ci] = map[int]bool{}
    }
    for gi := 0; gi < n; gi++ {
        for h := range hard[gi] {
            if comp[h] != comp[gi] { chard[comp[gi]][comp[h]] = true }
        }
        for h := range soft[gi] {
            if comp[h] != comp[gi] { csoft[comp[gi]][comp[h]] = true }
        }
    }

    done := make([]bool, nc)
    satisfied := func(deps map[int]bool) bool {
        for d := range deps {
            if !done[d] { return false }
        }
        return true
    }
    out := make([]Group, 0, nc)
    for len(out) < nc {
        pick, fallback := -1, -1
        for ci := 0; ci < nc; ci++ {
            if done[ci] || !satisfied(chard[ci]) { continue }
            if fallback < 0 { fallback = ci }
            if satisfied(csoft[ci]) {
                pick = ci
                break
            }
        }
        if pick < 0 { pick = fallback }
        done[pick] = true
        out = append(out, mergeGroups(groups, comps[pick]))
    }
    return out
}

// rowEdges returns, for each group, the groups that have to come before it
// because data rows reference rows those write. That is the group that writes
// the referencing rows, or, for a foreign key that the plan adds in a file
// other than the table's own, the group that adds it. A foreign key to a
// table that its own group creates along with the rows needs no such edge: it
// is added in that group or a later one, after the rows.
func rowEdges(groups []Group, paths []string, files map[string]*schema.Database, refs []diff.RowReference) []map[int]bool {
    out := make([]map[int]bool, len(groups))
    for i := range out { out[i] = map[int]bool{} }
    if len(refs) == 0 { return out }
    groupOf := map[string]int{}
    for gi, g := range groups {
        for _, f := range g.Files { groupOf[f] = gi }
    }
    home, writer, adder := homes(groups, files), map[string]int{}, map[[2]string]int{}
    for _, p := range paths {
        for fq, t := range files[p].Tables {
            if t == nil { continue }
            if t.Data != nil { writer[fq] = groupOf[p] }
            for _, fk := range t.ForeignKeys {
                if fk != nil { adder[[2]string{fq, fk.Name}] = groupOf[p] }
            }
        }
    }
    for _, r := range refs {
        from, to := writer[r.Table], writer[r.RefTable]
        if !r.RefLive && to == home[ref{kindTable, r.RefTable}] { continue }
        if add := adder[[2]string{r.Table, r.ForeignKey}]; !r.Live && add != home[ref{kindTable, r.Table}] { from = add }
        if from != to { out[from][to] = true }
    }
    return out
}

// recreatingGroups makes the groups that declare objects of the same
// recreation depend on each other in edges, and returns those groups.
func recreatingGroups(groups []Group, files map[string]*schema.Database, recreations []diff.Recreation, edges []map[int]bool) map[int]bool {
    out := map[int]bool{}
    for _, rc := range recreations {
        if len(rc.Objects) < 2 && !rc.Pruned { continue }
        var members []int
        for gi, g := range groups {
            if slices.ContainsFunc(g.Files, func(f string) bool {
                return slices.ContainsFunc(rc.Objects, func(o diff.DeclaredObject) bool { return isDeclared(files[f], ref{o.Kind, o.Key}) })
            }) {
                members = append(members, gi)
            }
        }
        for _, gi := range members {
            out[gi] = true
            for _, h := range members {
                if h != gi { edges[gi][h] = true }
            }
            if !rc.Pruned { continue }
            for h := range groups {
                if h != gi { edges[gi][h] = true }
            }
        }
    }
    return out
}

func homes(groups []Group, files map[string]*schema.Database) map[ref]int {
    home := map[ref]int{}
    owner := map[ref]bool{}
    for gi, g := range groups {
        for _, f := range g.Files {
            d := files[f]
            for _, r := range declared(d) {
                owns := r.kind == kindTable && ownsTable(d.Tables[r.key])
                if _, ok := home[r]; !ok || (owns && !owner[r]) {
                    home[r] = gi
                    owner[r] = owns
                }
            }
        }
    }
    return home
}

func ownsTable(t *schema.Table) bool {
    if len(t.PrimaryKey) > 0 || t.PartitionOf != "" || t.PartitionBy != nil { return true }
    for _, c := range t.Columns {
        if c != nil && c.PrimaryKey { return true }
    }
    return false
}

func collectEdges(d *schema.Database, ix *index, hard, soft func([]ref)) {
    if d == nil { return }
    all := allKinds
    for _, t := range d.Tables {
        if t == nil { continue }
        hard(ix.resolveDeps(t.DependsOn))
        if t.PartitionOf != "" { hard([]ref{{kindTable, t.PartitionOf}}) }
        if t.Foreign != nil { hard([]ref{{kindServer, t.Foreign.Server}}) }
        for _, p := range t.Inherits { hard([]ref{{kindTable, p}}) }
        for _, c := range t.Columns {
            if c == nil { continue }
            hard(ix.mentions(c.Type, typeKinds))
            hard(ix.mentions(c.Generated, exprKinds))
            hard(ix.mentions(c.Collate, collationKinds))
            soft(ix.mentions(c.Default, defaultKinds))
        }
        for _, fk := range t.ForeignKeys {
            if fk != nil { soft([]ref{{kindTable, qualifyPublic(fk.RefTable)}}) }
        }
        for _, x := range t.Indexes {
            if x != nil { soft(ix.mentions(strings.Join(x.Columns, " ")+" "+x.Where, exprKinds)) }
        }
        for _, ct := range t.Constraints {
            if ct != nil { soft(ix.mentions(ct.Expression, exprKinds)) }
        }
        for _, tr := range t.Triggers {
            if tr != nil { soft(ix.mentions(tr.Procedure+" "+tr.When, callKinds)) }
        }
        for _, p := range t.Policies {
            if p != nil { soft(ix.mentions(p.Using+" "+p.WithCheck, policyKinds)) }
        }
    }
    for _, f := range d.Functions {
        if f == nil { continue }
        hard(ix.resolveDeps(f.DependsOn))
        hard(ix.mentions(f.ArgsSig, typeKinds))
        hard(ix.mentions(f.Returns, returnKinds))
        bodyEdges(f.Language, hard, soft)(ix.mentions(f.Body, all))
    }
    for _, p := range d.Procedures {
        if p == nil { continue }
        hard(ix.resolveDeps(p.DependsOn))
        hard(ix.mentions(p.ArgsSig, typeKinds))
        bodyEdges(p.Language, hard, soft)(ix.mentions(p.Body, all))
    }
    for _, td := range d.Types {
        if td == nil { continue }
        hard(ix.resolveDeps(td.DependsOn))
        for _, at := range td.Attributes { hard(ix.mentions(at, typeKinds)) }
        if td.Range != nil {
            hard(ix.mentions(td.Range.Subtype, typeKinds))
            hard(ix.mentions(td.Range.SubtypeDiff, callKinds))
        }
    }
    for _, ag := range d.Aggregates {
        if ag == nil { continue }
        hard(ix.resolveDeps(ag.DependsOn))
        hard(ix.mentions(ag.ArgsSig+" "+ag.SType, typeKinds))
        hard(ix.mentions(ag.SFunc+" "+ag.FinalFunc+" "+ag.CombineFunc+" "+ag.Options["support"], callKinds))
    }
    for _, dm := range d.Domains {
        if dm == nil { continue }
        hard(ix.resolveDeps(dm.DependsOn))
        hard(ix.mentions(dm.Type, typeKinds))
        hard(ix.mentions(dm.Collate, collationKinds))
        exprs := []string{dm.Check, dm.Default}
        for _, e := range dm.Checks { exprs = append(exprs, e) }
        hard(ix.mentions(strings.Join(exprs, " "), exprKinds))
    }
    for k, sq := range d.Sequences {
        if sq == nil { continue }
        hard(ix.resolveDeps(sq.DependsOn))
        if t := ownedByTable(k, sq.OwnedBy); t != "" { hard([]ref{{kindTable, t}}) }
        if c, ok := ix.columnSeqs[k]; ok { hard([]ref{{kindTable, c.Table}}) }
    }
    for _, co := range d.Collations {
        if co != nil { hard(ix.resolveDeps(co.DependsOn)) }
    }
    for _, td := range d.TSDictionaries {
        if td != nil { hard(ix.resolveDeps(td.DependsOn)) }
    }
    for _, tc := range d.TSConfigs {
        if tc == nil { continue }
        hard(ix.resolveDeps(tc.DependsOn))
        for _, dicts := range tc.Mappings {
            for _, dict := range dicts { hard(ix.mentions(dict, []string{kindTSDict})) }
        }
    }
    for _, vw := range d.Views {
        if vw == nil { continue }
        hard(ix.resolveDeps(vw.DependsOn))
        hard(ix.mentions(vw.Query, all))
    }
}

func bodyEdges(language string, hard, soft func([]ref)) func([]ref) {
    if strings.EqualFold(strings.TrimSpace(language), "sql") { return hard }
    return soft
}

func components(n int, edges []map[int]bool) [][]int {
    idx := make([]int, n)
    low := make([]int, n)
    on := make([]bool, n)
    for i := range idx { idx[i] = -1 }
    var stack []int
    var out [][]int
    next := 0
    var visit func(v int)
    visit = func(v int) {
        idx[v], low[v] = next, next
        next++
        stack = append(stack, v)
        on[v] = true
        targets := make([]int, 0, len(edges[v]))
        for w := range edges[v] { targets = append(targets, w) }
        sort.Ints(targets)
        for _, w := range targets {
            if idx[w] < 0 {
                visit(w)
                low[v] = min(low[v], low[w])
            } else if on[w] {
                low[v] = min(low[v], idx[w])
            }
        }
        if low[v] == idx[v] {
            var members []int
            for {
                w := stack[len(stack)-1]
                stack = stack[:len(stack)-1]
                on[w] = false
                members = append(members, w)
                if w == v { break }
            }
            sort.Ints(members)
            out = append(out, members)
        }
    }
    for v := 0; v < n; v++ {
        if idx[v] < 0 { visit(v) }
    }
    sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
    return out
}

func mergeGroups(groups []Group, members []int) Group {
    if len(members) == 1 { return groups[members[0]] }
    names := make([]string, 0, len(members))
    var files []string
    for _, m := range members {
        names = append(names, groups[m].Name)
        files = append(files, groups[m].Files...)
    }
    joined := Group{Name: strings.Join(names, "+"), Files: files}
    for _, m := range members { joined.members = append(joined.members, groups[m]) }
    return joined
}

// maxContributorPlans bounds the plans contributors makes for one step, whose
// number grows with the members that statements come from.
const maxContributorPlans = 64

// contributors returns the name for the step of g with plan p: for a joined
// group, the names of the members its statements come from. Those are the
// members creates accepts, which declare a table the step creates, and those
// whose files p loses a statement without. planWithout plans the step without
// the files it is given. When no statement comes from a member, such as the
// drop of an object no file declares, or finding the members takes more than
// maxContributorPlans plans, it returns the name of g.
func contributors(g Group, p *diff.PlanDiff, creates func(Group) bool, planWithout func(files map[string]bool) *diff.PlanDiff) string {
    from := make([]bool, len(g.members))
    var unclear []int
    for i, m := range g.members {
        if from[i] = creates(m); !from[i] { unclear = append(unclear, i) }
    }
    plans := 0
    var visit func(members []int)
    visit = func(members []int) {
        if len(members) == 0 { return }
        if plans++; plans > maxContributorPlans { return }
        left := map[string]bool{}
        for _, i := range members {
            for _, f := range g.members[i].Files { left[f] = true }
        }
        if !losesStatement(p, planWithout(left)) { return }
        if len(members) == 1 {
            from[members[0]] = true
            return
        }
        half := len(members) / 2
        visit(members[:half])
        visit(members[half:])
    }
    visit(unclear)
    if plans > maxContributorPlans { return g.Name }
    var names []string
    for i, m := range g.members {
        if from[i] { names = append(names, m.Name) }
    }
    if len(names) == 0 { return g.Name }
    return strings.Join(names, "+")
}

// losesStatement reports whether p has a statement that without lacks.
func losesStatement(p, without *diff.PlanDiff) bool {
    kept := map[string]bool{}
    for _, stmt := range statements(without) { kept[stmt] = true }
    for _, stmt := range statements(p) {
        if !kept[stmt] { return true }
    }
    return false
}

func statements(p *diff.PlanDiff) []string {
    return slices.Concat(p.ExtensionUpdates, p.Prelude, p.Creates, p.Alters, p.Drops, p.Concurrent)
}

// hasStatements reports whether p has any SQL to run. A step without any
// only carries warnings, and Render leaves it out.
func hasStatements(p *diff.PlanDiff) bool {
    return len(p.ExtensionUpdates)+len(p.Prelude)+len(p.Creates)+len(p.Alters)+len(p.Drops)+len(p.Concurrent) > 0
}

// withoutReplace returns rules with replace cleared on those that before,
// the rules of the same table or view in an earlier group, has too, in
// copies of them, so that the groups after the one that replaced a rule
// leave it alone. replaced is false, and rules is returned as it is, when
// there is none.
func withoutReplace(rules, before []*schema.Rule) (out []*schema.Rule, replaced bool) {
    earlier := map[string]bool{}
    for _, r := range before {
        if r != nil { earlier[r.Name] = true }
    }
    for i, r := range rules {
        if r == nil || !r.Replace || !earlier[r.Name] { continue }
        if out == nil { out = append([]*schema.Rule(nil), rules...) }
        c := *r
        c.Replace = false
        out[i] = &c
    }
    if out == nil { return rules, false }
    return out, true
}
