package diff

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/suprbdev/pgy/internal/schema"
)

var dataWriteRe = regexp.MustCompile(`^(insert into|update)(?: only)? ` + lockFQ)

// dropBeforeRows makes room for the data rows plan writes, the statements in
// writes, where the live table still has something that rejects them and that
// the plan, or a later step of a split plan (see Options.LaterDrops), drops.
// Right before the rows go:
//
//   - the drops of the constraints and unique indexes of the tables written,
//     and of the foreign keys that reference them. They leave plan.Drops for
//     plan.EarlyDrops. Those that would go with a dropped column, and have no
//     drop of their own in the plan, get one;
//   - DROP NOT NULL on the columns to be dropped that an inserted row gets no
//     value for, after the drop of a primary key such a column is part of,
//     which goes with the column anyway.
//
// It warns about the undeclared NOT NULL columns without a default that stay
// in a table rows are inserted into.
func dropBeforeRows(plan *PlanDiff, live *Live, desired *schema.Database, writes []string, opts Options) {
	isWrite := map[string]bool{}
	for _, s := range writes {
		isWrite[s] = true
	}
	at := slices.IndexFunc(plan.Alters, func(s string) bool { return isWrite[s] })
	if at < 0 {
		return
	}
	written, inserted := map[string]bool{}, map[string]bool{}
	for _, s := range plan.Alters[at:] {
		if m := dataWriteRe.FindStringSubmatch(s); m != nil && isWrite[s] {
			fq := unquoteFQ(m[2])
			written[fq] = true
			inserted[fq] = inserted[fq] || m[1] == "insert into"
		}
	}

	pending := map[string]bool{}
	for _, s := range slices.Concat(plan.Drops, opts.LaterDrops) {
		pending[s] = true
	}
	readded := map[string]bool{}
	for _, s := range plan.Alters[at:] {
		readded[s] = true
	}
	ran := map[string]bool{}
	for _, s := range slices.Concat(plan.Prelude, plan.Creates, plan.Alters[:at]) {
		ran[s] = true
	}
	var early, moved []string
	for _, d := range constraintDropsFor(live, written) {
		s := d.stmt
		switch {
		case readded[s]:
			early = append(early, s)
			plan.Alters = slices.DeleteFunc(plan.Alters, func(a string) bool { return a == s })
		case pending[s], !ran[s] && slices.ContainsFunc(d.columns, func(cn string) bool { return columnGoes(live, desired, d.table, cn, pending) }):
			early, moved = append(early, s), append(moved, s)
		}
	}
	var loosened []string
	for _, fq := range sortedKeys(inserted) {
		lt := live.Tables[fq]
		if !inserted[fq] || lt == nil {
			continue
		}
		for _, cn := range sortedKeys(lt.Columns) {
			if !needsValue(lt.Columns[cn]) {
				continue
			}
			dropped := false
			for _, owner := range withParents(live, fq) {
				if !pending[(&columnDrop{table: owner, column: cn}).statement()] {
					continue
				}
				dropped = true
				if pk := primaryKeyOn(live.Tables[owner], cn); pk != "" {
					if s := dropConstraintStmt(owner, pk); indexOf(moved, s) < 0 {
						early, moved = append(early, s), append(moved, s)
					}
				}
				if s := fmt.Sprintf("alter table %s alter column %s drop not null;", pqIdent(owner), quoteIdent(cn)); indexOf(loosened, s) < 0 {
					loosened = append(loosened, s)
				}
			}
			if !dropped && undeclaredColumn(desired, fq, cn) && (opts.Settled == nil || opts.Settled(fq)) {
				hint := "declare the column and list it in the rows, or give it a default"
				if !opts.Unsafe {
					hint += ", or drop it with --unsafe"
				}
				plan.Warnings = append(plan.Warnings, Warning{Table: fq, Message: fmt.Sprintf("the plan inserts data rows into %s, whose column %s is NOT NULL without a default and is not declared, so the insert fails unless a trigger or the column's type gives it a value; %s", fq, cn, hint)})
			}
		}
	}
	plan.Alters = slices.Insert(plan.Alters, at, append(early, loosened...)...)
	plan.Drops = slices.DeleteFunc(plan.Drops, func(s string) bool { return indexOf(moved, s) >= 0 })
	plan.EarlyDrops = append(plan.EarlyDrops, moved...)
}

// constraintDrop is a statement that drops a constraint or unique index of a
// table.
type constraintDrop struct {
	stmt, table string
	// columns are the columns of the table that take it with them when they
	// are dropped. There are none for a partition's or child's copy, which
	// goes with its parent's, nor for the replica identity, without which
	// PostgreSQL rejects updates of a published table.
	columns []string
}

// columnGoes reports whether one of the statements in pending drops column cn
// of live table fq, or drops the column of the parent it is inherited from,
// unless desired takes fq from that parent.
func columnGoes(live *Live, desired *schema.Database, fq, cn string, pending map[string]bool) bool {
	if pending[(&columnDrop{table: fq, column: cn}).statement()] {
		return true
	}
	lt := live.Tables[fq]
	if lt == nil || lt.Columns[cn] == nil || !lt.Columns[cn].InheritedOnly {
		return false
	}
	return slices.ContainsFunc(tableParents(live, fq), func(p string) bool {
		return !leavesParent(desired.Tables[fq], p) && columnGoes(live, desired, p, cn, pending)
	})
}

// leavesParent reports whether dt is declared as a partition or inheritance
// child of other tables than parent.
func leavesParent(dt *schema.Table, parent string) bool {
	if dt == nil {
		return false
	}
	return dt.PartitionOf != "" && qualifyName(dt.PartitionOf) != parent || dt.Inherits != nil && indexOf(dt.Inherits, parent) < 0
}

// constraintDropsFor returns the statements that would drop the live
// constraints and unique indexes a row written to one of the tables in
// written may violate: those of the table, of its partitions and of the
// tables it is a partition or child of, and the foreign keys that reference
// it. Foreign keys come first, since they may need one of the others.
// Primary keys are left out.
func constraintDropsFor(live *Live, written map[string]bool) []constraintDrop {
	checked := map[string]bool{}
	var below func(fq string)
	below = func(fq string) {
		checked[fq] = true
		for _, child := range live.Partitions[fq] {
			below(child)
		}
	}
	var refs []*regexp.Regexp
	for _, fq := range sortedKeys(written) {
		below(fq)
		for _, p := range withParents(live, fq) {
			checked[p] = true
			refs = append(refs, regexp.MustCompile(`REFERENCES `+relationPattern(p)+`\(`))
		}
	}
	var fks, others []constraintDrop
	for _, fq := range sortedKeys(live.Tables) {
		lt := live.Tables[fq]
		if lt == nil {
			continue
		}
		for _, name := range sortedKeys(lt.ConstraintDefs) {
			def := strings.TrimSpace(lt.ConstraintDefs[name])
			kind := strings.ToUpper(def)
			d := constraintDrop{stmt: dropConstraintStmt(fq, name), table: fq}
			if !lt.ConstraintInherited[name] && lt.ReplicaIdentity != "index "+name {
				d.columns = lt.ConstraintColumns[name]
			}
			switch {
			case strings.HasPrefix(kind, "FOREIGN KEY"):
				if checked[fq] || slices.ContainsFunc(refs, func(re *regexp.Regexp) bool { return re.MatchString(def) }) {
					fks = append(fks, d)
				}
			case checked[fq] && !strings.HasPrefix(kind, "PRIMARY KEY") && !strings.HasPrefix(kind, "NOT NULL"):
				others = append(others, d)
			}
		}
		if !checked[fq] {
			continue
		}
		for _, name := range sortedKeys(lt.IndexDefs) {
			if li := lt.IndexDefs[name]; li != nil && li.Unique && !li.Constraint {
				d := constraintDrop{stmt: fmt.Sprintf("drop index %s;", pqIdent(schemaPrefixOf(fq)+name)), table: fq}
				if !li.Inherited && lt.ReplicaIdentity != "index "+name {
					d.columns = li.Columns
				}
				others = append(others, d)
			}
		}
	}
	return append(fks, others...)
}

func dropConstraintStmt(fq, name string) string {
	return fmt.Sprintf("alter table %s drop constraint %s;", pqIdent(fq), quoteIdent(name))
}

// withParents returns live table fq followed by the tables it is a partition
// or an inheritance child of, directly or through others.
func withParents(live *Live, fq string) []string {
	out := []string{fq}
	for i := 0; i < len(out); i++ {
		parents := []string{live.PartitionBounds[out[i]].Parent}
		if lt := live.Tables[out[i]]; lt != nil {
			parents = append(parents, lt.Inherits...)
		}
		for _, p := range parents {
			if p != "" && indexOf(out, p) < 0 {
				out = append(out, p)
			}
		}
	}
	return out
}

// needsValue reports whether an INSERT that leaves out column lc fails.
func needsValue(lc *LiveColumn) bool {
	return lc != nil && (!lc.Nullable || lc.NotNullNotValid != "") && lc.Default == "" && lc.Identity == "" && lc.Generated == ""
}

// primaryKeyOn returns the name of lt's primary key when column cn is one of
// its key columns, and "" otherwise.
func primaryKeyOn(lt *LiveTable, cn string) string {
	name := LivePrimaryKeyName(lt)
	if name == "" {
		return ""
	}
	key, _, _ := strings.Cut(lt.ConstraintDefs[name], " INCLUDE ")
	if !columnRefs(cn)(key) {
		return ""
	}
	return name
}

// undeclaredColumn reports whether table fq is declared with its columns and
// neither it nor a table it gets columns from declares column cn.
func undeclaredColumn(desired *schema.Database, fq, cn string) bool {
	dt := desired.Tables[fq]
	if dt == nil || dt.AttributeOnly() || dt.Of != "" {
		return false
	}
	if _, ok := dt.Columns[cn]; ok {
		return false
	}
	_, c := declaredDataColumn(desired, fq, dt, cn, 0)
	return c == nil
}
