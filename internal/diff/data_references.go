package diff

import (
	"slices"
	"strings"

	"github.com/suprbdev/pgy/internal/schema"
)

// RowReference is a foreign key of Table through which data rows a plan
// writes may reference rows the plan writes too, those of RefTable.
type RowReference struct {
	Table, RefTable string
	ForeignKey      string
	// Live reports that the foreign key exists, so that it is there when the
	// rows are written, whatever the plan does to it.
	Live bool
	// RefLive reports that RefTable exists.
	RefLive bool
}

// RowReferences returns the foreign keys that keep the data rows of two
// tables from being written in any order when each table's rows are written
// in a transaction of their own, as with diff --split. A deferred foreign key
// is checked when the transaction ends at the latest, so it is one of them.
// A foreign key is left out when no row to be written uses it, or when all
// that do reference declared rows that are there already. A value that is
// not found among the declared rows, which may be the same as one of them in
// another spelling, counts as a reference to a row to be written.
func RowReferences(live *Live, desired *schema.Database) []RowReference {
	if desired == nil {
		return nil
	}
	if live == nil {
		live = &Live{}
	}
	live, _ = applyRenames(live, desired)
	var out []RowReference
	for _, fq := range sortedKeys(desired.Tables) {
		dt := desired.Tables[fq]
		rows := writtenRows(live, fq, dt)
		if len(rows) == 0 {
			continue
		}
		for _, fk := range dt.ForeignKeys {
			if fk == nil {
				continue
			}
			ref := qualifyName(fk.RefTable)
			if ref == fq {
				continue
			}
			refRows := writtenRows(live, ref, desired.Tables[ref])
			if len(refRows) == 0 {
				continue
			}
			r := RowReference{Table: fq, RefTable: ref, ForeignKey: fk.Name, RefLive: live.Tables[ref] != nil}
			def := ""
			if lt := live.Tables[fq]; lt != nil {
				name := truncateIdent(fk.Name)
				r.Live, def = lt.Constraints[name], lt.ConstraintDefs[name]
			}
			if fk.NotEnforced && (!r.Live || liveNotEnforced(def)) {
				continue
			}
			if referencesWritten(dt, fk, rows, desired.Tables[ref], refRows) {
				out = append(out, r)
			}
		}
	}
	return out
}

// writtenRows returns the declared data rows of table fq that planData
// writes, by index, each with the columns an UPDATE sets, or nil for a row
// that is inserted.
func writtenRows(live *Live, fq string, dt *schema.Table) map[int][]string {
	if dt == nil || dt.Data == nil || len(dt.DataKey()) == 0 {
		return nil
	}
	out := map[int][]string{}
	ld := live.TableData[fq]
	if live.Tables[fq] == nil || ld == nil {
		for i := range dt.Data.Rows {
			out[i] = nil
		}
		return out
	}
	for i, cols := range ld.Changed {
		if i < len(dt.Data.Rows) && len(cols) > 0 {
			out[i] = cols
		}
	}
	for _, i := range ld.Missing {
		if i < len(dt.Data.Rows) {
			out[i] = nil
		}
	}
	return out
}

// referencesWritten reports whether one of rows, the written rows of dt, may
// reference through fk one of refRows, the written rows of rt.
func referencesWritten(dt *schema.Table, fk *schema.ForeignKey, rows map[int][]string, rt *schema.Table, refRows map[int][]string) bool {
	keyOf := func(row map[string]any, cols []string) (string, bool) {
		vals := make([]string, len(cols))
		for i, c := range cols {
			v, ok := row[c]
			if !ok {
				return "", false
			}
			vals[i] = sqlValue(v)
		}
		return strings.Join(vals, ", "), len(cols) > 0
	}
	sets := func(updated, cols []string) bool {
		return updated == nil || slices.ContainsFunc(cols, func(c string) bool { return slices.Contains(updated, c) })
	}
	there := map[string]bool{}
	for i, row := range rt.Data.Rows {
		updated, written := refRows[i]
		if written && sets(updated, fk.RefColumns) {
			continue
		}
		if key, ok := keyOf(row, fk.RefColumns); ok {
			there[key] = true
		}
	}
	for i, updated := range rows {
		row := dt.Data.Rows[i]
		if !sets(updated, fk.Columns) || slices.ContainsFunc(fk.Columns, func(c string) bool { return leftNull(dt, row, updated != nil, c) }) {
			continue
		}
		if key, ok := keyOf(row, fk.Columns); !ok || !there[key] {
			return true
		}
	}
	return false
}

// leftNull reports whether column col of a declared data row is null once
// the row is written. A column the row does not list keeps its value when
// the row is updated, and gets its default when it is inserted.
func leftNull(dt *schema.Table, row map[string]any, update bool, col string) bool {
	if v, ok := row[col]; ok {
		return v == nil
	}
	if update {
		return false
	}
	c := dt.Columns[col]
	return c == nil || c.Default == "" && c.Generated == "" && c.Identity == ""
}
