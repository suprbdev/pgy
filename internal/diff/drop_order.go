package diff

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/suprbdev/pgy/internal/schema"
)

// dropTarget is an object other than a routine that --prune may drop.
type dropTarget struct {
	// class is rel, type, tscfg, tsdict or coll.
	class string
	// name is the "schema.name" of the object.
	name string
	// stmt is the statement that drops it, without its semicolon.
	stmt string
}

// dropTargets returns the objects planPrune considers dropping, routines
// aside (see prunableRoutines), before their owners and dependents are
// looked at, and the partitions that go with an undeclared table.
func dropTargets(live *Live, desired *schema.Database, opts Options) []dropTarget {
	if live == nil || desired == nil || !opts.Unsafe || !opts.Prune {
		return nil
	}
	inScope := pruneScope(live, desired)
	out := []dropTarget{}
	add := func(class, kind, name string) {
		out = append(out, dropTarget{class: class, name: name, stmt: "drop " + kind + " " + pqIdent(name)})
	}
	var addPartitions func(parent string)
	addPartitions = func(parent string) {
		for _, child := range live.Partitions[parent] {
			add("rel", "table", child)
			addPartitions(child)
		}
	}
	for _, k := range sortedKeys(live.Tables) {
		lt := live.Tables[k]
		switch {
		case lt == nil || lt.IsPartition || desired.Tables[k] != nil || !inScope(k):
		case lt.Foreign != nil:
			add("rel", "foreign table", k)
		default:
			add("rel", "table", k)
			addPartitions(k)
		}
	}
	undeclared := func(class, kind string, names []string, declared func(string) bool) {
		for _, k := range names {
			if !declared(k) && inScope(k) {
				add(class, kind, k)
			}
		}
	}
	isView := func(k string) bool { return desired.Views[k] != nil }
	undeclared("rel", "view", sortedKeys(live.Views), isView)
	undeclared("rel", "materialized view", sortedKeys(live.MatViews), isView)
	undeclared("rel", "sequence", sortedKeys(live.Sequences), func(k string) bool { return desired.Sequences[k] != nil || live.OwnedSequences[k] })
	undeclared("type", "domain", sortedKeys(live.Domains), func(k string) bool { return desired.Domains[k] != nil })
	undeclared("type", "type", sortedKeys(live.Types), func(k string) bool { return desired.Types[k] != nil })
	undeclared("tscfg", "text search configuration", sortedKeys(live.TSConfigs), func(k string) bool { return desired.TSConfigs[k] != nil })
	undeclared("tsdict", "text search dictionary", sortedKeys(live.TSDictionaries), func(k string) bool { return desired.TSDictionaries[k] != nil })
	undeclared("coll", "collation", sortedKeys(live.Collations), func(k string) bool { return desired.Collations[k] != nil })
	return out
}

// queryDropDependents adds to batch the query that fills DropDependents for
// targets.
func queryDropDependents(batch *queryBatch, live *Live, targets []dropTarget) {
	queryTargetDependents(batch, targets, func(t dropTarget, d ExtensionDependent) {
		live.DropDependents[t.stmt] = append(live.DropDependents[t.stmt], d)
	})
}

// queryTargetDependents adds to batch the query that passes add the
// dependents of each of targets, like queryRoutineDependents does for
// routines: the objects with a normal dependency on one of them, on its row,
// array or multirange type, or on a sequence one of its columns owns. The
// constructor functions of range types are left out, since they go with their
// type.
func queryTargetDependents(batch *queryBatch, targets []dropTarget, add func(t dropTarget, d ExtensionDependent)) {
	classes, schemas, names := make([]string, len(targets)), make([]string, len(targets)), make([]string, len(targets))
	for i, t := range targets {
		classes[i] = t.class
		schemas[i], names[i], _ = strings.Cut(t.name, ".")
	}
	batch.add(dependentsQuery(`
            with target as (
                select t.ord::int, t.class, t.name, n.oid as nsp
                from unnest($1::text[], $2::text[], $3::text[]) with ordinality t(class, nsp, name, ord)
                join pg_namespace n on n.nspname = t.nsp
            ), rel as (
                select t.ord, c.oid, c.reltype from target t join pg_class c on c.relnamespace = t.nsp and c.relname = t.name where t.class = 'rel'
            ), typ as (
                select ord, reltype as oid from rel where reltype <> 0
                union all
                select t.ord, y.oid from target t join pg_type y on y.typnamespace = t.nsp and y.typname = t.name where t.class = 'type'
            ), ranged as (
                select ord, oid from typ
                union all
                select typ.ord, r.rngmultitypid from typ join pg_range r on r.rngtypid = typ.oid
            ), ref(ord, classid, objid) as (
                select ord, 'pg_class'::regclass, oid from rel
                union all
                select rel.ord, 'pg_class'::regclass, s.oid
                from rel
                join pg_depend o on o.classid = 'pg_class'::regclass and o.refclassid = 'pg_class'::regclass and o.refobjid = rel.oid and o.refobjsubid > 0 and o.deptype in ('a', 'i')
                join pg_class s on s.oid = o.objid and s.relkind = 'S'
                union all
                select ord, 'pg_type'::regclass, oid from ranged
                union all
                select ranged.ord, 'pg_type'::regclass, y.typarray from ranged join pg_type y on y.oid = ranged.oid where y.typarray <> 0
                union all
                select t.ord, 'pg_ts_config'::regclass, c.oid from target t join pg_ts_config c on c.cfgnamespace = t.nsp and c.cfgname = t.name where t.class = 'tscfg'
                union all
                select t.ord, 'pg_ts_dict'::regclass, d.oid from target t join pg_ts_dict d on d.dictnamespace = t.nsp and d.dictname = t.name where t.class = 'tsdict'
                union all
                select t.ord, 'pg_collation'::regclass, c.oid from target t join pg_collation c on c.collnamespace = t.nsp and c.collname = t.name where t.class = 'coll'
            )
            select distinct ref.ord, d.classid, d.objid, d.objsubid, ''
            from ref
            join pg_depend d on d.refclassid = ref.classid and d.refobjid = ref.objid and d.deptype = 'n'
            where not (d.classid = 'pg_proc'::regclass and exists (
                select 1 from pg_depend i
                where i.classid = d.classid and i.objid = d.objid and i.refclassid = 'pg_type'::regclass and i.deptype = 'i'))`), func(rows pgx.Rows) error {
		for rows.Next() {
			var ord int
			var owner, description string
			var a dependentAddress
			if err := rows.Scan(&ord, &owner, &a.kind, &a.names, &a.table, &a.root, &a.args, &a.typeName, &description); err != nil {
				return err
			}
			if ord < 1 || ord > len(targets) {
				continue
			}
			add(targets[ord-1], newExtensionDependent(a, description))
		}
		return nil
	}, classes, schemas, names)
}

// dropObject is one object a statement in PlanDiff.Drops drops, or the whole
// statement when it is not a DROP of a list.
type dropObject struct {
	// name is the object as the statement lists it.
	name string
	// statement is the statement that lists it.
	statement *dropStatement
	// removes holds what dropping it removes, like droppedObjects and
	// dropPartitions return it.
	removes map[string]bool
	// dependents are the objects that have to go before or with it and that
	// the plan drops.
	dependents []*dropDependent
	// waiting are the objects with a dependent this one removes.
	waiting []*dropObject
	// dropped reports whether the object is in the ordered statements.
	dropped bool
}

// dropDependent is a dependent of a dropObject.
type dropDependent struct {
	ExtensionDependent
	// part is the statement, without its semicolon, that drops the dependent
	// alone, or "" when it only goes with the object it is part of.
	part string
	// users are the objects in the plan's drops that remove the dependent.
	users []*dropObject
	// gone reports whether a statement ordered so far removes it.
	gone bool
}

// dropStatement is a statement in PlanDiff.Drops: head followed by the
// objects it lists and that are not dropped yet.
type dropStatement struct {
	head    string
	objects []*dropObject
}

// waits reports whether something that uses o is left, other than what goes
// with the objects of the same statement that are not in blocked.
func (o *dropObject) waits(blocked map[*dropObject]bool) bool {
	return slices.ContainsFunc(o.dependents, func(d *dropDependent) bool {
		return !d.gone && !slices.ContainsFunc(d.users, func(user *dropObject) bool { return user.statement == o.statement && !blocked[user] })
	})
}

// ready reports whether s can drop all of its objects.
func (s *dropStatement) ready() bool {
	return !slices.ContainsFunc(s.objects, func(o *dropObject) bool { return o.waits(nil) })
}

// droppable returns the largest set of the objects s lists that one
// statement can drop.
func (s *dropStatement) droppable() []*dropObject {
	blocked := map[*dropObject]bool{}
	check := slices.Clone(s.objects)
	for len(check) > 0 {
		o := check[len(check)-1]
		check = check[:len(check)-1]
		if blocked[o] || !o.waits(blocked) {
			continue
		}
		blocked[o] = true
		for _, w := range o.waiting {
			if w.statement == s && !w.dropped {
				check = append(check, w)
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(s.objects), func(o *dropObject) bool { return blocked[o] })
}

// dropOrder is the state of orderDrops.
type dropOrder struct {
	live *Live
	// pending holds the statements with objects not dropped yet, in the
	// order they came in.
	pending []*dropStatement
	// dependents holds, by statement without its semicolon, the dependents
	// the statement removes.
	dependents map[string][]*dropDependent
	out        []string
}

// orderDrops returns drops ordered so that every object goes after the
// objects that use it. A statement only moves back, to right after the last
// one it has to wait for, and one listing several objects is split only when
// they cannot go together. When objects use each other in a circle, such as
// a table with a policy calling a function that takes the table's row type,
// the part that closes the circle is dropped by a statement of its own.
// Without DropDependents, drops is returned as it is.
func orderDrops(live *Live, drops []string) []string {
	if live.DropDependents == nil {
		return drops
	}
	order := newDropOrder(live, drops)
	for len(order.pending) > 0 {
		if i := slices.IndexFunc(order.pending, (*dropStatement).ready); i >= 0 {
			order.emit(i, order.pending[i].objects)
			continue
		}
		if !order.split() && !order.openCircle() {
			order.emit(0, order.pending[0].objects)
		}
	}
	return order.out
}

// emit adds the statement dropping objects, which pending statement i lists.
func (order *dropOrder) emit(i int, objects []*dropObject) {
	s := order.pending[i]
	names := make([]string, len(objects))
	for j, o := range objects {
		names[j], o.dropped = o.name, true
		order.remove(o.removes)
	}
	order.out = append(order.out, s.head+strings.Join(names, ", ")+";")
	s.objects = slices.DeleteFunc(slices.Clone(s.objects), func(o *dropObject) bool { return o.dropped })
	if len(s.objects) == 0 {
		order.pending = slices.Delete(order.pending, i, i+1)
	}
}

// remove marks the dependents gone that the statements in removed remove.
func (order *dropOrder) remove(removed map[string]bool) {
	for stmt := range removed {
		for _, d := range order.dependents[stmt] {
			d.gone = true
		}
	}
}

// split emits the objects of the first pending statement that can drop some
// of its objects, and reports whether there is one.
func (order *dropOrder) split() bool {
	for i, s := range order.pending {
		if objects := s.droppable(); len(objects) > 0 {
			order.emit(i, objects)
			return true
		}
	}
	return false
}

// openCircle emits the statements that each drop a part of an object and
// together open a circle of objects that wait for each other. It reports
// whether there are such parts.
func (order *dropOrder) openCircle() bool {
	path, at := []*dropObject{}, map[*dropObject]int{}
	for o := order.pending[0].objects[0]; o != nil; o = o.waitsFor() {
		start, seen := at[o]
		if !seen {
			at[o] = len(path)
			path = append(path, o)
			continue
		}
		circle := path[start:]
		for i, used := range circle {
			parts := order.partsBetween(used, circle[(i+1)%len(circle)])
			for _, part := range parts {
				order.out = append(order.out, part+";")
				order.remove(removedByDrop(order.live, part))
			}
			if len(parts) > 0 {
				return true
			}
		}
		return false
	}
	return false
}

// waitsFor returns an object that has to go before o, one of another
// statement if there is any, or nil.
func (o *dropObject) waitsFor() *dropObject {
	var same *dropObject
	for _, d := range o.dependents {
		if d.gone {
			continue
		}
		for _, user := range d.users {
			if user.statement != o.statement {
				return user
			}
			if same == nil {
				same = user
			}
		}
	}
	return same
}

// partsBetween returns the statements, without their semicolons, that drop
// the parts of user that use used, or nil when that leaves user using it, as
// a whole or with a part that cannot be dropped alone. A part a partition
// has from its parent goes with the parent's.
func (order *dropOrder) partsBetween(used, user *dropObject) []string {
	between := slices.DeleteFunc(slices.Clone(used.dependents), func(d *dropDependent) bool { return d.gone || !slices.Contains(d.users, user) })
	parts, removed := map[string]bool{}, map[string]bool{}
	for _, d := range between {
		if d.part != "" {
			parts[d.part] = true
			maps.Copy(removed, removedByDrop(order.live, d.part))
		}
	}
	if slices.ContainsFunc(between, func(d *dropDependent) bool { return !removed[d.part] && !d.removedBy(removed) }) {
		return nil
	}
	return sortedKeys(parts)
}

// newDropOrder parses drops and looks up what uses the objects they drop.
func newDropOrder(live *Live, drops []string) *dropOrder {
	order := &dropOrder{live: live, dependents: map[string][]*dropDependent{}, out: make([]string, 0, len(drops))}
	objects := map[string][]*dropObject{}
	for _, stmt := range drops {
		stmt = strings.TrimSuffix(stmt, ";")
		s := &dropStatement{}
		names := []string{stmt}
		if first := strings.IndexByte(stmt, '"'); strings.HasPrefix(stmt, "drop ") && first > 0 {
			s.head, names = stmt[:first], splitTopLevelQuotedParens(stmt[first:])
		}
		for _, name := range names {
			o := &dropObject{name: strings.TrimSpace(name), statement: s}
			o.removes = removedByDrop(live, s.head+o.name)
			for removed := range o.removes {
				objects[removed] = append(objects[removed], o)
			}
			s.objects = append(s.objects, o)
		}
		order.pending = append(order.pending, s)
	}
	dependents := dropDependents(live, func(stmt string) bool { return len(objects[stmt]) > 0 })
	for _, s := range order.pending {
		for _, o := range s.objects {
			for _, removed := range sortedKeys(o.removes) {
				for _, dep := range dependents[removed] {
					order.link(o, dep, objects)
				}
			}
		}
	}
	return order
}

// link makes o wait for the objects that remove dep, which uses o, unless
// there are none or dep goes with o. objects holds the objects of the
// plan's drops by the statements in their removes.
func (order *dropOrder) link(o *dropObject, dep ExtensionDependent, objects map[string][]*dropObject) {
	d := &dropDependent{ExtensionDependent: dep}
	for _, stmt := range dep.RemovedBy {
		for _, user := range objects[stmt] {
			if user == o {
				return
			}
			if !slices.Contains(d.users, user) {
				d.users = append(d.users, user)
			}
		}
	}
	if len(d.users) == 0 {
		return
	}
	d.part = dep.dropPart(order.live)
	for _, stmt := range dep.RemovedBy {
		order.dependents[stmt] = append(order.dependents[stmt], d)
	}
	if d.part != "" {
		order.dependents[d.part] = append(order.dependents[d.part], d)
	}
	o.dependents = append(o.dependents, d)
	for _, user := range d.users {
		user.waiting = append(user.waiting, o)
	}
}

// dropDependents returns what uses each object, by the statement, without
// its semicolon, that drops the object: DropDependents, the dependents of
// the live routines, and those of the columns whose drop planned accepts.
func dropDependents(live *Live, planned func(stmt string) bool) map[string][]ExtensionDependent {
	out := maps.Clone(live.DropDependents)
	for _, lf := range live.FunctionDefs {
		if lf != nil && len(lf.Dependents) > 0 {
			kind := "function"
			if lf.Kind == "a" {
				kind = "aggregate"
			}
			out["drop "+kind+" "+routineDropObject(kind, lf.Signature)] = lf.Dependents
		}
	}
	for _, lp := range live.ProcedureDefs {
		if lp != nil && len(lp.Dependents) > 0 {
			out["drop procedure "+routineDropObject("procedure", lp.Signature)] = lp.Dependents
		}
	}
	for col, deps := range live.ColumnDependents {
		rel := ColumnRelation(col)
		stmt := "alter table " + pqIdent(rel) + " drop column " + quoteIdent(strings.TrimPrefix(col, rel+"."))
		if !planned(stmt) {
			continue
		}
		for _, d := range deps {
			out[stmt] = append(out[stmt], d.dropDependent())
		}
	}
	return out
}

// removedByDrop returns what stmt, which drops one object and has no
// semicolon, removes: the object and what goes with it (see dropPartitions).
func removedByDrop(live *Live, stmt string) map[string]bool {
	out := map[string]bool{stmt: true}
	dropPartitions(out, live)
	return out
}

// dropDependent returns d as the dependent of a column to drop.
func (d ColumnDependent) dropDependent() ExtensionDependent {
	kind, relation, part := d.Kind, d.Table, []string{d.Name}
	switch d.Kind {
	case "view", "matview":
		kind, relation, part = "view", d.Name, nil
	case "generated":
		kind = "default value"
	}
	return newExtensionDependent(dependentAddress{kind: kind, names: append(strings.SplitN(relation, ".", 2), part...)}, d.Kind+" "+d.Name)
}

// dropPart returns the statement, without its semicolon, that drops d but
// not the relation it is part of, or "" when d is no such part or a relation
// above that one owns it.
func (d *ExtensionDependent) dropPart(live *Live) string {
	rel, name := pqIdent(d.relation), quoteIdent(d.name)
	lt := live.Tables[d.relation]
	if lt == nil {
		lt = newLiveTable()
	}
	switch d.kind {
	case "trigger":
		if !lt.TriggerInherited[d.name] {
			return fmt.Sprintf("drop trigger %s on %s", name, rel)
		}
	case "policy":
		return fmt.Sprintf("drop policy %s on %s", name, rel)
	case "rule":
		if d.name != "_RETURN" {
			return fmt.Sprintf("drop rule %s on %s", name, rel)
		}
	case "table constraint":
		if !lt.ConstraintInherited[d.name] {
			return fmt.Sprintf("alter table %s drop constraint %s", rel, name)
		}
	case "default value":
		col := lt.Columns[d.name]
		switch {
		case col == nil || col.Generated == "":
			return fmt.Sprintf("alter table %s alter column %s drop default", rel, name)
		case !col.Inherited:
			return fmt.Sprintf("alter table %s drop column %s", rel, name)
		}
	case "statistics object":
		return "drop statistics " + pqIdent(d.name)
	case "index":
		schemaName, index, _ := strings.Cut(d.name, ".")
		li := lt.IndexDefs[index]
		switch {
		case li == nil || li.Inherited:
		case li.Constraint:
			return fmt.Sprintf("alter table %s drop constraint %s", rel, quoteIdent(index))
		default:
			return "drop index " + pqIdent(schemaName+"."+index)
		}
	}
	return ""
}
