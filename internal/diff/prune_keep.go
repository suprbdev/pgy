package diff

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/suprbdev/pgy/internal/schema"
)

// prunePlanned is what the rest of a plan does, which may remove what uses
// an object --prune would drop.
type prunePlanned struct {
	// drops holds the statements in PlanDiff.Drops.
	drops []string
	// statements holds the plan's other statements, and those that earlier
	// steps of a split plan ran.
	statements []string
	// columns holds the columns drops removes, in that order.
	columns []*columnDrop
}

// columnDrop is a DROP COLUMN of a declared table.
type columnDrop struct {
	table, column string
	// leftOut is shared by the columns of the table; see columnDropBlocked.
	leftOut map[string]bool
}

// statement returns the statement that drops the column.
func (c *columnDrop) statement() string {
	return fmt.Sprintf("alter table %s drop column %s;", pqIdent(c.table), quoteIdent(c.column))
}

// prunePlan is what planPrune returns.
type prunePlan struct {
	early, late []string
	warnings    []Warning
	// kept holds the "schema.name" of the undeclared tables and views that
	// are kept because something still uses them.
	kept map[string]bool
	// keptColumns holds the statements in prunePlanned.drops to leave out,
	// since a view in kept uses the column.
	keptColumns map[string]bool
}

// pruneCandidate is an object --prune drops unless something the plan keeps
// uses it.
type pruneCandidate struct {
	// kind is the object's kind as DROP names it.
	kind string
	// name is the "schema.name" of the object, with the identity arguments of
	// a routine.
	name string
	// object is what DROP names: the quoted name and the arguments.
	object string
	// dependents are the objects that use it, or a partition that goes with
	// it.
	dependents []ExtensionDependent
	// kept reports whether the object stays, and users names what uses it.
	// Without users, keptInheritanceChildren gives the reason.
	kept  bool
	users []string
}

// routine reports whether c is a function, procedure or aggregate.
func (c *pruneCandidate) routine() bool {
	return c.kind == "function" || c.kind == "procedure" || c.kind == "aggregate"
}

// pruneSet decides which candidates --prune drops.
type pruneSet struct {
	live       *Live
	desired    *schema.Database
	planned    prunePlanned
	candidates []*pruneCandidate
	// keptChildren returns the undeclared tables that stay when the tables in
	// kept do; see keptInheritanceChildren.
	keptChildren func(kept map[string]bool) map[string]bool
	kept         map[string]bool
	keptColumns  map[string]bool
	warnings     []Warning
}

// settle keeps every candidate that something the plan keeps uses, and in
// turn what those candidates use, the inheritance children of the tables
// among them and the columns of declared tables that the views among them
// use. A dependent that the plan changes counts as using nothing any more,
// except that a routine stays until a later plan finds it unused.
func (p *pruneSet) settle() {
	p.kept, p.keptColumns = map[string]bool{}, map[string]bool{}
	changes := newPlannedChanges(p.live, p.planned.statements)
	for _, c := range p.candidates {
		if !c.routine() {
			c.dependents = slices.DeleteFunc(slices.Clone(c.dependents), changes.release)
		}
	}
	for changed := true; changed; {
		changed = false
		dropped := p.dropped()
		inherited := maps.Clone(dropped)
		dropInherited(inherited, p.live)
		for _, c := range p.candidates {
			if c.kept {
				continue
			}
			gone := inherited
			if c.routine() {
				gone = dropped
			}
			if c.users = usersLeft(c.dependents, gone); len(c.users) > 0 {
				p.keep(c)
				changed = true
			}
		}
		changed = p.keepChildren() || changed
		changed = p.keepColumns() || changed
	}
	for _, c := range p.candidates {
		if len(c.users) > 0 {
			p.warnings = append(p.warnings, Warning{Kind: "dependents", Message: fmt.Sprintf("%s %s is not declared but still in use (%s), so --prune keeps it; pgy diff drops it once nothing depends on it, or declare it to keep it for good", c.kind, c.name, listDependents(c.users))})
		}
	}
}

// keep marks c as kept.
func (p *pruneSet) keep(c *pruneCandidate) {
	c.kept = true
	switch c.kind {
	case "table", "foreign table", "view", "materialized view":
		p.kept[c.name] = true
	}
}

// dropped returns what the plan removes when it drops the candidates that
// are not kept, as droppedObjects and dropPartitions do.
func (p *pruneSet) dropped() map[string]bool {
	drops := slices.DeleteFunc(slices.Clone(p.planned.drops), func(stmt string) bool { return p.keptColumns[stmt] })
	out := droppedObjects(drops)
	for _, c := range p.candidates {
		if !c.kept {
			out["drop "+c.kind+" "+c.object] = true
		}
	}
	dropPartitions(out, p.live)
	return out
}

// keepChildren keeps the tables keptChildren returns and reports whether
// there are new ones.
func (p *pruneSet) keepChildren() bool {
	if len(p.kept) == 0 {
		return false
	}
	changed := false
	children := p.keptChildren(p.kept)
	for _, c := range p.candidates {
		if !c.kept && (c.kind == "table" || c.kind == "foreign table") && children[c.name] {
			p.keep(c)
			changed = true
		}
	}
	return changed
}

// keepColumns leaves out the drops of columns that a kept view uses and
// reports whether there are new ones.
func (p *pruneSet) keepColumns() bool {
	if len(p.kept) == 0 {
		return false
	}
	changed := false
	for _, c := range p.planned.columns {
		if p.keptColumns[c.statement()] {
			continue
		}
		w, prunable := columnDropBlocked(p.live, p.desired, c.table, c.column, c.leftOut, true, nil, p.kept)
		if w == nil {
			continue
		}
		p.warnings = append(p.warnings, *w)
		c.leftOut[c.column] = prunable
		p.keptColumns[c.statement()] = true
		changed = true
	}
	return changed
}

// drops returns the statement that drops the candidates of the given kind
// that are not kept, or nil when there are none.
func (p *pruneSet) drops(kind string) []string {
	objects := []string{}
	for _, c := range p.candidates {
		if c.kind == kind && !c.kept {
			objects = append(objects, c.object)
		}
	}
	if len(objects) == 0 {
		return nil
	}
	return []string{"drop " + kind + " " + strings.Join(objects, ", ") + ";"}
}

// usersLeft describes the dependents that nothing in dropped removes.
func usersLeft(dependents []ExtensionDependent, dropped map[string]bool) []string {
	var users []string
	for _, d := range dependents {
		if !d.removedBy(dropped) && !slices.Contains(users, d.Description) {
			users = append(users, d.Description)
		}
	}
	return users
}

// listDependents joins the first maxListedDependents of users and counts the
// rest.
func listDependents(users []string) string {
	listed := strings.Join(users[:min(len(users), maxListedDependents)], ", ")
	if more := len(users) - maxListedDependents; more > 0 {
		listed += fmt.Sprintf(" and %d more", more)
	}
	return listed
}

// dropInherited adds to dropped the columns and constraints PostgreSQL
// removes from the inheritance children of a table that loses them.
func dropInherited(dropped map[string]bool, live *Live) {
	children := map[string][]string{}
	for _, child := range sortedKeys(live.Tables) {
		if lt := live.Tables[child]; lt != nil && !lt.IsPartition {
			for _, parent := range lt.Inherits {
				children[parent] = append(children[parent], child)
			}
		}
	}
	if len(children) == 0 {
		return
	}
	parts := map[string][]string{}
	for stmt := range dropped {
		if rest, ok := strings.CutPrefix(stmt, "alter table "); ok {
			if at := strings.Index(rest, " drop "); at >= 0 {
				parts[rest[:at]] = append(parts[rest[:at]], rest[at:])
			}
		}
	}
	for _, parent := range sortedKeys(children) {
		for _, part := range parts[pqIdent(parent)] {
			below, seen := slices.Clone(children[parent]), map[string]bool{}
			for len(below) > 0 {
				child := below[0]
				below = below[1:]
				if !seen[child] {
					seen[child] = true
					dropped["alter table "+pqIdent(child)+part] = true
					below = append(below, children[child]...)
				}
			}
		}
	}
}

// plannedChanges looks up what the statements of a plan change.
type plannedChanges struct {
	live *Live
	// statements are sorted, and without the IF EXISTS and CONCURRENTLY of
	// their DROPs.
	statements []string
	// parents holds the tables a table is a partition of or inherits from.
	parents map[string][]string
}

func newPlannedChanges(live *Live, statements []string) *plannedChanges {
	c := &plannedChanges{live: live, parents: map[string][]string{}}
	plain := strings.NewReplacer("concurrently ", "", "if exists ", "")
	for _, stmt := range statements {
		if first := strings.IndexByte(stmt, '"'); first > 0 && strings.HasPrefix(stmt, "drop ") {
			stmt = plain.Replace(stmt[:first]) + stmt[first:]
		}
		c.statements = append(c.statements, stmt)
	}
	slices.Sort(c.statements)
	for parent, children := range live.Partitions {
		for _, child := range children {
			c.parents[child] = append(c.parents[child], parent)
		}
	}
	for name, lt := range live.Tables {
		if lt != nil {
			c.parents[name] = append(c.parents[name], lt.Inherits...)
		}
	}
	return c
}

// has reports whether a statement starts with prefix.
func (c *plannedChanges) has(prefix string) bool {
	i, _ := slices.BinarySearch(c.statements, prefix)
	return i < len(c.statements) && strings.HasPrefix(c.statements[i], prefix)
}

// release reports whether a statement drops, replaces or redefines d, or
// does so for a table d's table gets it from.
func (c *plannedChanges) release(d ExtensionDependent) bool {
	if len(c.statements) == 0 {
		return false
	}
	prefixes := append(slices.Clone(d.RemovedBy), d.redefinedBy()...)
	if slices.ContainsFunc(prefixes, c.has) {
		return true
	}
	if d.relation == "" {
		return false
	}
	if lt := c.live.Tables[d.relation]; lt != nil && lt.OfType != "" && c.has("alter type "+pqIdent(qualifyName(lt.OfType))+" alter attribute "+quoteIdent(d.name)+" ") {
		return true
	}
	above, seen := slices.Clone(c.parents[d.relation]), map[string]bool{}
	for len(above) > 0 {
		parent := above[0]
		above = above[1:]
		if seen[parent] {
			continue
		}
		seen[parent] = true
		above = append(above, c.parents[parent]...)
		if slices.ContainsFunc(prefixes, func(prefix string) bool {
			return c.has(strings.Replace(prefix, pqIdent(d.relation), pqIdent(parent), 1))
		}) {
			return true
		}
	}
	return false
}

// redefinedBy returns what the statements start with that change the
// definition of d without dropping it.
func (d *ExtensionDependent) redefinedBy() []string {
	object, name := pqIdent(d.object), quoteIdent(d.name)
	out := []string{}
	add := func(prefix string, changes ...string) {
		for _, change := range changes {
			out = append(out, prefix+change)
		}
	}
	switch d.kind {
	case "table", "foreign table":
		add("alter table "+object, " not of", " of ", " no inherit ")
	case "table column", "foreign table column":
		for _, kind := range []string{"table ", "foreign table "} {
			add("alter "+kind+object+" alter column "+name, " type ")
		}
	case "default value":
		for _, kind := range []string{"table ", "table only ", "foreign table ", "view "} {
			add("alter "+kind+object+" alter column "+name, " set default ", " drop default", " set expression ", " drop expression")
		}
	case "view":
		add("create or replace view "+object, "")
	case "rule":
		if d.name == "_RETURN" {
			add("create or replace view "+object, "")
			break
		}
		for _, event := range []string{"select", "insert", "update", "delete"} {
			add("create or replace rule "+name+" as on "+event+" to "+object, "")
		}
	case "function", "procedure", "aggregate":
		add("create or replace "+d.kind+" "+object+"(", "")
		add("drop "+d.kind+" "+object+"(", "")
	case "composite type column":
		add("alter type "+object, " alter attribute "+name+" ", " drop attribute "+name)
	case "type", "domain constraint":
		add("alter domain "+object, " set default ", " drop default", " drop constraint ")
	case "text search configuration":
		add("alter text search configuration "+object, " ")
	}
	return out
}
