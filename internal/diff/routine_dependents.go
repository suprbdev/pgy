package diff

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/suprbdev/pgy/internal/schema"
)

// routineDrop is a step of what has to run before a routine is dropped to be
// created again.
type routineDrop struct {
	// stmt is the statement to run.
	stmt string
	// table is the table whose generated columns are dropped here, with the
	// statements recreateColumnDependents returns for it; "" for stmt.
	table string
	// undeclared is set when stmt drops an object the YAML doesn't declare,
	// which runs only when the plan drops the object anyway (see settle).
	undeclared *ExtensionDependent
	// routine is the routine that is dropped, as a warning names it.
	routine string
}

// routineDeclaration is a declared function, procedure or aggregate.
type routineDeclaration struct {
	kind, key, name, args string
	// whole is false for a declaration that only manages attributes.
	whole bool
}

// routineDependents makes room for the routines a plan drops and creates
// again, which PostgreSQL rejects while something uses them. See
// recreateRoutineDependents.
type routineDependents struct {
	live, out *Live
	desired   *schema.Database
	opts      Options
	// recreated maps the normalized signature of a declaration to the
	// routine it recreates, and byLive that of the live routine to the
	// declaration's.
	recreated map[string]recreatedRoutine
	byLive    map[string]string
	declared  map[string]routineDeclaration

	drops []routineDrop
	// generated holds the generated columns to drop and add again, by table
	// and column, with the routine they use.
	generated map[string]map[string]string
	// restores set the column defaults again, once the routines exist.
	restores []string
	// post gives what is created again back what it had and the YAML leaves
	// unmanaged; postConcurrent does for indexes built concurrently.
	post, postConcurrent []string
	warnings             []Warning
	// loosened holds the tables with a column that something in drops uses:
	// its type has to change before that is created again.
	loosened map[string]bool
	// blocking lists, by routine, the dependents pgy can't create again.
	blocking map[string][]string

	routine string
	seen    map[string]bool
	views   map[string]bool
	group   *Recreation
}

// Recreation lists declared objects that a plan drops and creates again
// together, because they use a function, procedure or aggregate it has to
// drop to change it.
type Recreation struct {
	Objects []DeclaredObject
	// Pruned is set when --prune drops an object that is not part of a
	// declared table or view for it.
	Pruned bool
}

// DeclaredObject is a declared object: table, view, domain, function,
// procedure or aggregate, and its key in the schema.Database.
type DeclaredObject struct {
	Kind, Key string
}

// Recreations returns what planning desired drops and creates again together
// with each routine it has to drop to change it. A plan split by schema file
// has to keep the declarations of each in one step. It returns nil when the
// dependents of the routines were not loaded (see IntrospectExtensions).
func Recreations(live *Live, desired *schema.Database, opts Options) []Recreation {
	if live == nil || desired == nil || !opts.Unsafe {
		return nil
	}
	live = withExtensionObjects(live, desired)
	desired = withExternal(desired, opts)
	live, desired, recreated := routinesToRecreate(live, desired)
	if len(recreated) == 0 {
		return nil
	}
	_, _, together := recreateRoutineDependents(live, desired, opts, recreated)
	return together
}

// routinesToRecreate returns live and desired the way planWith compares their
// routines, and the routines it drops and creates again.
func routinesToRecreate(live *Live, desired *schema.Database) (*Live, *schema.Database, map[string]recreatedRoutine) {
	desired = withUnmovedExtensions(live, desired)
	live = routinesAfterMoves(live.scoped(), desired)
	live, _ = applyRenames(live, desired)
	live, recreated, _ := recreateChangedFunctions(live, desired, true)
	live, renamed, _, _ := recreateRenamedArguments(live, desired, true)
	if recreated == nil {
		return live, desired, renamed
	}
	maps.Copy(recreated, renamed)
	return live, desired, recreated
}

// queryRecreatedDependents adds to batch the queries that fill the Dependents
// of every routine and ViewUsers, when planning desired with --unsafe drops a
// routine and creates it again. It loads all of them, since what uses a
// routine may be another routine or a view with dependents of its own.
func queryRecreatedDependents(batch *queryBatch, live *Live, desired *schema.Database) bool {
	if _, _, recreated := routinesToRecreate(live, desired); len(recreated) == 0 {
		return false
	}
	routines := []*routineCandidate{}
	for _, norm := range sortedKeys(live.FunctionDefs) {
		if lf := live.FunctionDefs[norm]; lf != nil && !lf.Internal && lf.Signature != "" && !live.ExtensionMembers["proc:"+norm] {
			routines = append(routines, &routineCandidate{signature: lf.Signature, dependents: &lf.Dependents})
		}
	}
	for _, norm := range sortedKeys(live.ProcedureDefs) {
		if lp := live.ProcedureDefs[norm]; lp != nil && lp.Signature != "" && !live.ExtensionMembers["proc:"+norm] {
			routines = append(routines, &routineCandidate{signature: lp.Signature, dependents: &lp.Dependents})
		}
	}
	queryRoutineDependents(batch, routines)
	live.ViewUsers = map[string][]ExtensionDependent{}
	views := []dropTarget{}
	for _, v := range slices.Concat(sortedKeys(live.Views), sortedKeys(live.MatViews)) {
		views = append(views, dropTarget{class: "rel", name: v})
	}
	if len(views) > 0 {
		queryTargetDependents(batch, views, func(v dropTarget, d ExtensionDependent) {
			live.ViewUsers[v.name] = append(live.ViewUsers[v.name], d)
		})
	}
	return true
}

// recreateRoutineDependents handles what uses the routines in recreated,
// which the plan drops and creates again: policies, triggers, rules, column
// and domain defaults, generated columns, check and exclusion constraints,
// indexes, statistics, views, aggregates and routines with a
// SQL-standard body, and in turn what uses those views and routines. Each
// one the YAML declares is dropped first, and the returned live is a copy
// without it, so that the plan creates it again from the YAML afterwards;
// recreated gains the routines among them. One the YAML doesn't declare is
// dropped first when the plan drops it anyway, and reported otherwise (see
// settle). Without the Dependents of the routines (see IntrospectExtensions)
// nothing is done. The recreations list what goes together.
func recreateRoutineDependents(live *Live, desired *schema.Database, opts Options, recreated map[string]recreatedRoutine) (*Live, *routineDependents, []Recreation) {
	r := &routineDependents{live: live, out: live, desired: desired, opts: opts, recreated: recreated, byLive: map[string]string{}, generated: map[string]map[string]string{}, loosened: map[string]bool{}, blocking: map[string][]string{}, seen: map[string]bool{}, views: map[string]bool{}}
	used := false
	for norm, rc := range recreated {
		r.byLive[rc.liveKey] = norm
		used = used || len(rc.dependents()) > 0
	}
	if !used {
		return live, r, nil
	}
	r.out = cloneLive(live)
	r.declared = routineDeclarations(desired)
	groups := []Recreation{}
	for _, norm := range sortedKeys(recreated) {
		decl, rc := r.declared[norm], recreated[norm]
		r.routine = decl.kind + " " + decl.name + decl.args
		r.group = &Recreation{Objects: []DeclaredObject{{decl.kind, decl.key}}}
		r.walk(rc.dependents())
		groups = append(groups, *r.group)
	}
	r.forgetDependents()
	return r.out, r, groups
}

// routineDeclarations returns the declared routines by normalized signature.
func routineDeclarations(desired *schema.Database) map[string]routineDeclaration {
	out := map[string]routineDeclaration{}
	for k, f := range desired.Functions {
		if f != nil {
			d := routineDeclaration{kind: "function", key: k, name: schema.RoutineName(k), args: f.ArgsSig, whole: f.HasBody()}
			out[normalizeFunctionSignature(d.name+d.args)] = d
		}
	}
	for k, p := range desired.Procedures {
		if p != nil {
			d := routineDeclaration{kind: "procedure", key: k, name: schema.RoutineName(k), args: p.ArgsSig, whole: p.HasBody()}
			out[normalizeFunctionSignature(d.name+d.args)] = d
		}
	}
	for k, ag := range desired.Aggregates {
		if ag != nil {
			d := routineDeclaration{kind: "aggregate", key: k, name: schema.RoutineName(k), args: ag.ArgsSig, whole: ag.SFunc != "" && ag.SType != ""}
			out[normalizeFunctionSignature(d.name+aggregateArgs(d.args))] = d
		}
	}
	return out
}

// dependents returns what uses the live routine.
func (rc recreatedRoutine) dependents() []ExtensionDependent {
	switch {
	case rc.function != nil:
		return rc.function.Dependents
	case rc.procedure != nil:
		return rc.procedure.Dependents
	}
	return nil
}

// walk releases deps: the parts of tables and views first, since a view or a
// generated column can't go before the policies that use it, and the routines
// last.
func (r *routineDependents) walk(deps []ExtensionDependent) {
	rank := func(d ExtensionDependent) int {
		switch d.kind {
		case "rule":
			if d.name == "_RETURN" {
				return 1
			}
		case "default value":
			if lt := r.out.Tables[d.relation]; lt != nil && lt.Columns[d.name] != nil && lt.Columns[d.name].Generated != "" {
				return 2
			}
		case "function", "procedure", "aggregate":
			return 3
		}
		return 0
	}
	deps = slices.Clone(deps)
	slices.SortStableFunc(deps, func(a, b ExtensionDependent) int { return cmp.Compare(rank(a), rank(b)) })
	for _, d := range deps {
		r.release(d, deps)
	}
}

// release drops d, one of the dependents deps of a routine or view.
func (r *routineDependents) release(d ExtensionDependent, deps []ExtensionDependent) {
	if d.relation != "" {
		if r.views[d.relation] || r.out.Tables[d.relation] == nil && !r.out.Views[d.relation] && !r.out.MatViews[d.relation] {
			return
		}
		r.touchRelation(d.relation)
	}
	if d.Extension != "" {
		r.block(d)
		return
	}
	switch d.kind {
	case "policy", "trigger", "rule":
		if d.name == "_RETURN" && d.kind == "rule" {
			r.view(d)
			return
		}
		r.part(d)
	case "default value":
		r.columnDefault(d, deps)
	case "table constraint":
		r.constraint(d, deps)
	case "index":
		r.index(d)
	case "statistics object":
		r.statistics(d)
	case "type", "domain constraint":
		r.domain(d)
	case "function", "procedure", "aggregate":
		r.routineBody(d)
	default:
		r.block(d)
	}
}

// touchRelation records that a part of table or view rel is dropped.
func (r *routineDependents) touchRelation(rel string) {
	switch {
	case r.desired.Tables[rel] != nil:
		r.touch("table", rel)
	case r.desired.Views[rel] != nil:
		r.touch("view", rel)
	default:
		r.group.Pruned = r.group.Pruned || r.opts.Prune
	}
}

func (r *routineDependents) touch(kind, key string) {
	if o := (DeclaredObject{kind, key}); !slices.Contains(r.group.Objects, o) {
		r.group.Objects = append(r.group.Objects, o)
	}
}

// drop adds stmt, and reports whether it is new.
func (r *routineDependents) drop(stmt string) bool {
	if r.seen[stmt] {
		return false
	}
	r.seen[stmt] = true
	r.drops = append(r.drops, routineDrop{stmt: stmt, routine: r.routine})
	return true
}

// dropUndeclared adds stmt, which drops d, for settle to decide on.
func (r *routineDependents) dropUndeclared(d ExtensionDependent, stmt string) {
	if !r.seen[stmt] {
		r.seen[stmt] = true
		r.drops = append(r.drops, routineDrop{stmt: stmt, undeclared: &d, routine: r.routine})
	}
}

// block records that pgy can't drop d and create it again.
func (r *routineDependents) block(d ExtensionDependent) {
	if !slices.Contains(r.blocking[r.routine], d.Description) {
		r.blocking[r.routine] = append(r.blocking[r.routine], d.Description)
	}
}

// table returns the declaration of table rel when the plan compares all of
// it with the live table, or nil.
func (r *routineDependents) table(rel string) *schema.Table {
	dt, lt := r.desired.Tables[rel], r.out.Tables[rel]
	if dt == nil || lt == nil || attributeOnly(r.desired, "table", rel) || foreignKindMismatch(dt, lt) {
		return nil
	}
	return dt
}

// part releases a policy, trigger or rule.
func (r *routineDependents) part(d ExtensionDependent) {
	lt := r.out.Tables[d.relation]
	if lt == nil {
		lt = r.out.ViewTables[d.relation]
	}
	if lt == nil || d.kind == "trigger" && lt.TriggerInherited[d.name] {
		return
	}
	stmt := fmt.Sprintf("drop %s %s on %s;", d.kind, quoteIdent(d.name), pqIdent(d.relation))
	declared := dependentDeclared(r.desired, ColumnDependent{Kind: d.kind, Name: d.name, Table: d.relation})
	if dt := r.desired.Tables[d.relation]; dt != nil && (foreignKindMismatch(dt, lt) || d.kind == "rule" && r.table(d.relation) == nil) {
		declared = false
	}
	if !declared {
		r.dropUndeclared(d, stmt)
		return
	}
	if !r.drop(stmt) {
		return
	}
	managed, comments := "", map[string]string(nil)
	dt, vw := r.desired.Tables[d.relation], r.desired.Views[d.relation]
	switch d.kind {
	case "policy":
		comments = lt.PolicyComments
		for _, p := range dt.Policies {
			if p != nil && truncateIdent(p.Name) == d.name {
				managed = p.Comment
			}
		}
	case "trigger":
		comments = lt.TriggerComments
		var triggers []*schema.Trigger
		if dt != nil {
			triggers = dt.Triggers
		} else {
			triggers = vw.Triggers
		}
		for _, tr := range triggers {
			if tr != nil && truncateIdent(tr.Name) == d.name {
				managed = tr.Comment
				if have := lt.TriggerEnabled[d.name]; tr.Enabled == "" && have != "" && have != "origin" {
					r.post = append(r.post, triggerEnableStmt(d.relation, d.name, have, "origin"))
				}
			}
		}
	case "rule":
		comments = lt.RuleComments
		var rules []*schema.Rule
		if dt != nil {
			rules = dt.Rules
		} else {
			rules = vw.Rules
		}
		for _, ru := range rules {
			if ru != nil && truncateIdent(ru.Name) == d.name {
				managed = ru.Comment
			}
		}
	}
	if c := comments[d.name]; managed == "" && c != "" {
		r.post = append(r.post, fmt.Sprintf("comment on %s %s on %s is %s;", d.kind, quoteIdent(d.name), pqIdent(d.relation), quoteString(c)))
	}
	switch d.kind {
	case "policy":
		delete(lt.Policies, d.name)
		delete(lt.PolicyComments, d.name)
	case "trigger":
		delete(lt.Triggers, d.name)
		delete(lt.TriggerComments, d.name)
		delete(lt.TriggerEnabled, d.name)
	case "rule":
		delete(lt.Rules, d.name)
		delete(lt.RuleComments, d.name)
	}
}

// view releases the view or materialized view whose query d is, after what
// uses the view.
func (r *routineDependents) view(d ExtensionDependent) {
	v := d.relation
	vw := r.desired.Views[v]
	declared := vw != nil && strings.TrimSpace(vw.Query) != ""
	if r.live.ExtensionMembers["rel:"+v] {
		r.block(d)
		return
	}
	kind := "view"
	if r.live.MatViews[v] {
		kind = "materialized view"
	}
	stmt := fmt.Sprintf("drop %s %s;", kind, pqIdent(v))
	if r.seen[stmt] {
		return
	}
	if !declared && !r.opts.Prune {
		r.dropUndeclared(d, stmt)
		return
	}
	r.views[v] = true
	r.walk(r.live.ViewUsers[v])
	if !declared {
		r.dropUndeclared(d, stmt)
		return
	}
	r.drop(stmt)
	r.post = append(r.post, recreateView(r.live, r.out, r.desired, v, r.opts.Prune)...)
	if r.live.MatViews[v] {
		r.warnings = append(r.warnings, Warning{Table: v, Kind: "lock", Message: fmt.Sprintf("recreating materialized view %s refills it under an ACCESS EXCLUSIVE lock, and queries that read it fail between the drop and the create", v)})
	}
}

// parentIn reports whether deps has the same part of a table that relation
// d.relation is a partition of or inherits from.
func (r *routineDependents) parentIn(d ExtensionDependent, deps []ExtensionDependent) bool {
	above, seen := []string{d.relation}, map[string]bool{}
	for len(above) > 0 {
		child := above[0]
		above = above[1:]
		if seen[child] {
			continue
		}
		seen[child] = true
		if child != d.relation && slices.ContainsFunc(deps, func(p ExtensionDependent) bool { return p.kind == d.kind && p.relation == child && p.name == d.name }) {
			return true
		}
		above = append(above, tableParents(r.live, child)...)
	}
	return false
}

// tableParents returns the tables that live table fq is a partition of or
// inherits from.
func tableParents(live *Live, fq string) []string {
	out := []string{}
	for _, parent := range sortedKeys(live.Partitions) {
		if slices.Contains(live.Partitions[parent], fq) {
			out = append(out, parent)
		}
	}
	if lt := live.Tables[fq]; lt != nil {
		out = append(out, lt.Inherits...)
	}
	return out
}

// columnDefault releases the default or the generation expression of a
// column. A default the plan would keep is set again as it is declared, or,
// on a partition or inheritance child that doesn't declare it, as it is
// live: the statements take ONLY, so other tables keep theirs.
func (r *routineDependents) columnDefault(d ExtensionDependent, deps []ExtensionDependent) {
	column := quoteIdent(d.name)
	if r.out.Tables[d.relation] == nil {
		target := fmt.Sprintf("alter view %s alter column %s", pqIdent(d.relation), column)
		def, vw := r.out.ViewColumnDefaults[d.relation][d.name], r.desired.Views[d.relation]
		if vw == nil || def == "" {
			r.dropUndeclared(d, target+" drop default;")
			return
		}
		if !r.drop(target + " drop default;") {
			return
		}
		if _, managed := vw.ColumnDefaults[d.name]; !managed || strings.TrimSpace(vw.Query) == "" {
			r.restores = append(r.restores, target+" set default "+def+";")
		}
		delete(r.out.ViewColumnDefaults[d.relation], d.name)
		return
	}
	lc := r.out.Tables[d.relation].Columns[d.name]
	if lc == nil {
		return
	}
	dt := r.table(d.relation)
	var c *schema.Column
	if dt != nil {
		c = dt.Columns[d.name]
	}
	if lc.Generated != "" {
		r.generatedColumn(d, deps, c, lc)
		return
	}
	target := fmt.Sprintf("alter table only %s alter column %s", pqIdent(d.relation), column)
	def := ""
	switch {
	case c != nil && c.Default != "":
		if defaultsEqual(c.Default, lc.Default) {
			def = c.Default
		}
	case lc.Inherited && r.parentIn(d, deps):
		def = lc.Default
	case c == nil:
		r.dropUndeclared(d, target+" drop default;")
		return
	}
	if r.drop(target+" drop default;") && def != "" {
		r.restores = append(r.restores, target+" set default "+def+";")
	}
}

// generatedColumn releases generated column d, live lc and declared c. One
// that stays generated goes in generated, for recreateColumnDependents to
// drop and add again, and one that becomes a plain column loses its
// expression.
func (r *routineDependents) generatedColumn(d ExtensionDependent, deps []ExtensionDependent, c *schema.Column, lc *LiveColumn) {
	target := "alter table " + pqIdent(d.relation)
	switch {
	case lc.Inherited:
		if !r.parentIn(d, deps) {
			r.block(d)
		}
	case c != nil && c.Generated != "":
		if r.generated[d.relation] == nil {
			r.generated[d.relation] = map[string]string{}
			r.drops = append(r.drops, routineDrop{table: d.relation, routine: r.routine})
		}
		if r.generated[d.relation][d.name] == "" {
			r.generated[d.relation][d.name] = r.routine
		}
		byRelation := map[string][]ColumnDependent{}
		for col, deps := range r.out.ColumnDependents {
			byRelation[ColumnRelation(col)] = append(byRelation[ColumnRelation(col)], deps...)
		}
		views, objects := columnDependents(r.out, byRelation, d.relation+"."+d.name)
		for _, v := range views {
			r.touchRelation(v)
		}
		for _, o := range objects {
			r.touchRelation(o.Table)
		}
	case c != nil && !lc.Virtual:
		if r.drop(fmt.Sprintf("%s alter column %s drop expression;", target, quoteIdent(d.name))) {
			lc.Generated = ""
		}
	case c != nil:
		r.block(d)
	case lc.Virtual:
		r.dropUndeclared(d, fmt.Sprintf("%s drop column %s;", target, quoteIdent(d.name)))
	default:
		r.dropUndeclared(d, fmt.Sprintf("%s alter column %s drop expression;", target, quoteIdent(d.name)))
	}
}

// constraint releases check or exclusion constraint d of a table. The copy a
// partition or inheritance child has goes with its parent's, unless the
// child has it on its own too.
func (r *routineDependents) constraint(d ExtensionDependent, deps []ExtensionDependent) {
	lt := r.out.Tables[d.relation]
	if lt == nil || !lt.Constraints[d.name] {
		return
	}
	dt := r.table(d.relation)
	var ct *schema.Constraint
	if dt != nil {
		ct = declarationsOf(d.relation, dt, lt).constraints[d.name]
	}
	target := fmt.Sprintf("alter table %s drop constraint ", pqIdent(d.relation))
	if lt.ConstraintInherited[d.name] && r.parentIn(d, deps) {
		if ct != nil {
			for _, p := range deps {
				if p.kind == d.kind && p.name == d.name && slices.Contains(tableParents(r.live, d.relation), p.relation) {
					r.constraint(p, deps)
				}
			}
			r.drop(target + "if exists " + quoteIdent(d.name) + ";")
		}
		return
	}
	stmt := target + quoteIdent(d.name) + ";"
	if ct == nil {
		r.dropUndeclared(d, stmt)
		return
	}
	if !r.drop(stmt) {
		return
	}
	if c := lt.ConstraintComments[d.name]; ct.Comment == "" && c != "" {
		r.post = append(r.post, fmt.Sprintf("comment on constraint %s on %s is %s;", quoteIdent(d.name), pqIdent(d.relation), quoteString(c)))
	}
	r.restoreIndexMarks(d.relation, d.name, &r.post)
	forgetConstraint(lt, d.name)
}

// restoreIndexMarks adds to post what marks index name of table fq as its
// replica identity or as the one CLUSTER uses, which go with the index, when
// the YAML leaves them unmanaged.
func (r *routineDependents) restoreIndexMarks(fq, name string, post *[]string) {
	dt, lt := r.desired.Tables[fq], r.out.Tables[fq]
	if dt == nil || lt == nil {
		return
	}
	if dt.ReplicaIdentity == "" && lt.ReplicaIdentity == "index "+name {
		*post = append(*post, fmt.Sprintf("alter table %s replica identity using index %s;", pqIdent(fq), quoteIdent(name)))
	}
	if dt.ClusterOn == "" && lt.ClusteredOn == name {
		*post = append(*post, fmt.Sprintf("alter table %s cluster on %s;", pqIdent(fq), quoteIdent(name)))
	}
}

// indexRelation returns the live table or materialized view that index
// "schema.name" is on, and "" when there is none.
func indexRelation(live *Live, index string) string {
	schemaName, name := splitQualified(index)
	for _, rels := range []map[string]*LiveTable{live.Tables, live.MatViewTables} {
		for _, fq := range sortedKeys(rels) {
			if rels[fq] != nil && rels[fq].Indexes[name] && schemaPrefixOf(fq) == schemaName+"." {
				return fq
			}
		}
	}
	return ""
}

// index releases an index, with the partitioned index it belongs to and
// every other index of that.
func (r *routineDependents) index(d ExtensionDependent) {
	if d.relation == "" {
		r.block(d)
		return
	}
	index, rel := d.name, d.relation
	_, name := splitQualified(index)
	lt := r.out.indexedRelation(rel)
	if lt == nil || !lt.Indexes[name] {
		return
	}
	for li := lt.IndexDefs[name]; li != nil && li.Parent != ""; li = lt.IndexDefs[name] {
		parent := indexRelation(r.out, li.Parent)
		if parent == "" {
			break
		}
		index, rel = li.Parent, parent
		_, name = splitQualified(index)
		lt = r.out.indexedRelation(rel)
	}
	r.touchRelation(rel)
	if lt.Constraints[name] {
		d.kind, d.relation, d.name = "table constraint", rel, name
		r.constraint(d, nil)
		return
	}
	var ix *schema.Index
	if dt := r.table(rel); dt != nil {
		ix = declarationsOf(rel, dt, lt).indexes[name]
	} else if vw := r.desired.Views[rel]; vw != nil && strings.TrimSpace(vw.Query) != "" {
		ix = declarationsOf(rel, &schema.Table{Indexes: vw.Indexes}, lt).indexes[name]
	}
	stmt := fmt.Sprintf("drop index %s;", pqIdent(index))
	if ix == nil {
		r.dropUndeclared(d, stmt)
		return
	}
	if !r.drop(stmt) {
		return
	}
	post := &r.post
	if ix.Concurrently {
		post = &r.postConcurrent
	}
	if c := lt.IndexComments[name]; ix.Comment == "" && c != "" {
		*post = append(*post, fmt.Sprintf("comment on index %s is %s;", pqIdent(index), quoteString(c)))
	}
	for i, oc := range liveIndexOpclasses(lt)[name] {
		if i < len(ix.Columns) && oc.StatisticsTarget > 0 {
			if _, managed := ix.StatisticsTargets[ix.Columns[i]]; !managed {
				*post = append(*post, fmt.Sprintf("alter index %s alter column %d set statistics %d;", pqIdent(index), i+1, oc.StatisticsTarget))
			}
		}
	}
	r.restoreIndexMarks(rel, name, post)
	r.forgetIndexTree(index, rel, name)
}

// forgetIndexTree removes index, name on table rel, and the indexes attached
// to it, at any depth, from out.
func (r *routineDependents) forgetIndexTree(index, rel, name string) {
	forgetIndex(r.out.indexedRelation(rel), name)
	for _, fq := range sortedKeys(r.out.Tables) {
		lt := r.out.Tables[fq]
		for _, child := range sortedKeys(lt.IndexDefs) {
			if li := lt.IndexDefs[child]; li != nil && li.Parent == index {
				r.touchRelation(fq)
				r.forgetIndexTree(schemaPrefixOf(fq)+child, fq, child)
			}
		}
	}
}

// statistics releases an extended statistics object.
func (r *routineDependents) statistics(d ExtensionDependent) {
	lt := r.out.Tables[d.relation]
	if lt == nil {
		r.block(d)
		return
	}
	for _, key := range sortedKeys(lt.Statistics) {
		ls := lt.Statistics[key]
		target := liveStatisticTarget(d.relation, key, ls)
		if target != pqIdent(d.name) {
			continue
		}
		stmt := "drop statistics " + target + ";"
		var st *schema.Statistic
		if dt := r.table(d.relation); dt != nil {
			for _, s := range dt.Statistics {
				if s != nil && StatisticKey(d.relation, s.Schema, truncateIdent(s.Name)) == key {
					st = s
				}
			}
		}
		if st == nil {
			r.dropUndeclared(d, stmt)
			return
		}
		if r.drop(stmt) {
			if st.Comment == "" && ls.Comment != "" {
				r.post = append(r.post, fmt.Sprintf("comment on statistics %s is %s;", target, quoteString(ls.Comment)))
			}
			if st.StatisticsTarget == nil && ls.Target >= 0 {
				r.post = append(r.post, fmt.Sprintf("alter statistics %s set statistics %d;", target, ls.Target))
			}
			delete(lt.Statistics, key)
		}
		return
	}
}

// domain releases the default or a check of a domain.
func (r *routineDependents) domain(d ExtensionDependent) {
	ld := r.out.DomainDefs[d.object]
	if ld == nil {
		r.block(d)
		return
	}
	dm := r.desired.Domains[d.object]
	if dm != nil {
		r.touch("domain", d.object)
	} else {
		r.group.Pruned = r.group.Pruned || r.opts.Prune
	}
	target := "alter domain " + pqIdent(d.object)
	if d.kind == "type" {
		if dm == nil || dm.Type == "" {
			r.dropUndeclared(d, target+" drop default;")
		} else if r.drop(target + " drop default;") {
			ld.Default = ""
		}
		return
	}
	stmt := fmt.Sprintf("%s drop constraint %s;", target, quoteIdent(d.name))
	managed := false
	if dm != nil && dm.Type != "" {
		_, managed = desiredDomainChecks(d.object, dm)[d.name]
		managed = managed || dm.Checks != nil || d.name == domainCheckName(d.object, dm)
	}
	if !managed {
		r.dropUndeclared(d, stmt)
		return
	}
	if !r.drop(stmt) {
		return
	}
	if _, stays := desiredDomainChecks(d.object, dm)[d.name]; stays && ld.CheckComments[d.name] != "" && !domainCheckCommented(dm, d.name) {
		r.post = append(r.post, fmt.Sprintf("comment on constraint %s on domain %s is %s;", quoteIdent(d.name), pqIdent(d.object), quoteString(ld.CheckComments[d.name])))
	}
	delete(ld.Checks, d.name)
	ld.CheckComments = maps.Clone(ld.CheckComments)
	delete(ld.CheckComments, d.name)
}

// domainCheckCommented reports whether dm declares a comment for check name.
func domainCheckCommented(dm *schema.Domain, name string) bool {
	for n, c := range dm.CheckComments {
		if truncateIdent(n) == name && c != "" {
			return true
		}
	}
	return false
}

// routineBody releases a routine with a SQL-standard body or an argument
// default that uses the routine, or an aggregate made of it, after what uses
// it in turn.
func (r *routineDependents) routineBody(d ExtensionDependent) {
	liveKey := normalizeFunctionSignature(d.object + "(" + d.args + ")")
	if norm, ok := r.byLive[liveKey]; ok {
		rc := r.recreated[norm]
		r.touch(r.declared[norm].kind, r.declared[norm].key)
		if r.seen[rc.drop] || r.seen["visit "+norm] {
			return
		}
		r.seen["visit "+norm] = true
		r.walk(rc.dependents())
		r.drop(rc.drop)
		rc.dropped = true
		r.recreated[norm] = rc
		return
	}
	stmt := "drop " + d.kind + " " + routineDropObject(d.kind, d.object+"("+d.args+")") + ";"
	decl, ok := r.declared[liveKey]
	lf, lp := r.live.FunctionDefs[liveKey], r.live.ProcedureDefs[liveKey]
	var deps []ExtensionDependent
	switch {
	case lf != nil:
		deps = lf.Dependents
	case lp != nil:
		deps = lp.Dependents
	default:
		r.block(d)
		return
	}
	if !ok || !decl.whole || decl.kind != d.kind || r.live.ExtensionMembers["proc:"+liveKey] {
		r.group.Pruned = r.group.Pruned || r.opts.Prune
		if r.opts.Prune && !r.seen["visit "+liveKey] {
			r.seen["visit "+liveKey] = true
			r.walk(deps)
		}
		r.dropUndeclared(d, stmt)
		return
	}
	r.touch(decl.kind, decl.key)
	if r.seen["visit "+liveKey] {
		return
	}
	r.seen["visit "+liveKey] = true
	r.walk(deps)
	r.drop(stmt)
	rc := newRecreatedRoutine(r.live, liveKey, stmt)
	rc.dropped = true
	if decl.kind == "aggregate" {
		ag := r.desired.Aggregates[decl.key]
		r.post = append(r.post, rc.restore(r.live, r.desired, r.opts.PublicGrants, "routine", decl.name, aggregateGrantArgs(decl.args), ag.Grants, ag.RevokePublic, ag.Comment, ag.Owner)...)
		delete(r.out.AggregateDefs, liveKey)
	} else {
		r.recreated[liveKey] = rc
		r.byLive[liveKey] = liveKey
	}
	forgetRoutine(r.out, liveKey)
}

// forgetDependents removes from the column and view dependents of out what
// drops removes, so that no later step drops it again.
func (r *routineDependents) forgetDependents() {
	gone := func(d ColumnDependent) bool {
		switch d.Kind {
		case "view", "matview":
			return !r.out.Views[d.Name] && !r.out.MatViews[d.Name] && r.views[d.Name]
		case "generated":
			return false
		}
		return r.dropped(d.Table) || r.seen[fmt.Sprintf("drop %s %s on %s;", d.Kind, quoteIdent(d.Name), pqIdent(d.Table))] && !r.undeclared(d)
	}
	columns := map[string][]ColumnDependent{}
	for col, deps := range r.out.ColumnDependents {
		if !r.dropped(ColumnRelation(col)) {
			columns[col] = slices.DeleteFunc(slices.Clone(deps), gone)
			if len(columns[col]) < len(deps) {
				r.loosened[ColumnRelation(col)] = true
			}
		}
	}
	r.out.ColumnDependents = columns
	views := map[string][]string{}
	for v, users := range r.out.ViewDependents {
		if !r.dropped(v) {
			views[v] = slices.DeleteFunc(slices.Clone(users), r.dropped)
		}
	}
	r.out.ViewDependents = views
}

// dropped reports whether drops removes declared view v.
func (r *routineDependents) dropped(v string) bool {
	return r.views[v] && !r.out.Views[v] && !r.out.MatViews[v]
}

// undeclared reports whether trigger, policy or rule d is dropped only if the
// plan drops it anyway.
func (r *routineDependents) undeclared(d ColumnDependent) bool {
	return slices.ContainsFunc(r.drops, func(rd routineDrop) bool {
		return rd.undeclared != nil && rd.undeclared.kind == d.Kind && rd.undeclared.name == d.Name && rd.undeclared.relation == d.Table
	})
}

// statements returns the statements to run before any routine is dropped,
// without those that wait for settle. columns holds what
// recreateColumnDependents drops, by table.
func (r *routineDependents) statements(columns map[string][]string) []string {
	out := []string{}
	for _, d := range r.drops {
		switch {
		case d.table != "":
			out = append(out, columns[d.table]...)
		case d.undeclared == nil:
			out = append(out, d.stmt)
		}
	}
	return out
}

// settle puts into plan.Creates, where the statements returned by statements
// start at index at, the drops of the undeclared dependents that
// plan.Drops, now complete, removes: an object the YAML doesn't declare has
// to go before the routine too. It warns about the dependents that stay.
func (r *routineDependents) settle(plan *PlanDiff, at int, columns map[string][]string) {
	if len(r.drops)+len(r.blocking) == 0 {
		return
	}
	plan.Warnings = append(plan.Warnings, r.warnings...)
	removed := droppedObjects(plan.Drops)
	dropPartitions(removed, r.live)
	before := len(r.statements(columns))
	stmts, moved, staying := []string{}, map[string]bool{}, map[string][]string{}
	for _, d := range r.drops {
		switch {
		case d.table != "":
			stmts = append(stmts, columns[d.table]...)
		case d.undeclared == nil:
			stmts = append(stmts, d.stmt)
		case d.undeclared.removedBy(removed) || removed[strings.TrimSuffix(d.stmt, ";")]:
			stmts = append(stmts, d.stmt)
			moved[strings.TrimSuffix(d.stmt, ";")] = true
		case !slices.Contains(staying[d.routine], d.undeclared.Description):
			staying[d.routine] = append(staying[d.routine], d.undeclared.Description)
		}
	}
	plan.Drops = withoutDropped(plan.Drops, moved)
	plan.Creates = slices.Concat(plan.Creates[:at], stmts, plan.Creates[at+before:])
	warn := func(routine string, objects []string, one, more, then string) {
		verb, exist := one, "it exists"
		if len(objects) > 1 {
			verb, exist = more, "they exist"
		}
		plan.Warnings = append(plan.Warnings, Warning{Kind: "dependents", Message: fmt.Sprintf("replacing %s drops it and creates it again: %s %s, and PostgreSQL rejects the drop while %s; %s", routine, strings.Join(objects, ", "), verb, exist, then)})
	}
	for _, routine := range sortedKeys(staying) {
		warn(routine, staying[routine], "uses it and isn't declared, so pgy can't drop and recreate it", "use it and aren't declared, so pgy can't drop and recreate them", "declare what is missing, or drop it in a hand-written migration")
	}
	for _, routine := range sortedKeys(r.blocking) {
		warn(routine, r.blocking[routine], "uses it, which pgy can't drop and recreate", "use it, which pgy can't drop and recreate", "change the routine in a hand-written migration")
	}
}

// withoutDropped returns drops without the objects that gone, statements as
// droppedObjects returns them, removes.
func withoutDropped(drops []string, gone map[string]bool) []string {
	if len(gone) == 0 {
		return drops
	}
	out := make([]string, 0, len(drops))
	for _, s := range drops {
		body := strings.TrimSuffix(s, ";")
		first := strings.IndexByte(body, '"')
		if gone[body] {
			continue
		}
		if !strings.HasPrefix(body, "drop ") || first < 0 {
			out = append(out, s)
			continue
		}
		objects := []string{}
		for _, object := range splitTopLevelQuotedParens(body[first:]) {
			if object = strings.TrimSpace(object); !gone[body[:first]+object] {
				objects = append(objects, object)
			}
		}
		if len(objects) > 0 {
			out = append(out, body[:first]+strings.Join(objects, ", ")+";")
		}
	}
	return out
}
