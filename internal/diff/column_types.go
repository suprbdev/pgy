package diff

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/suprbdev/pgy/internal/schema"
)

// RelationColumn names a column of a relation, "schema.name".
type RelationColumn struct{ Relation, Column string }

const sqlIdentPattern = `(?:"(?:[^"]|"")*"|[\pL_][\pL\pN_$]*)`

var (
	sqlIdentRe = regexp.MustCompile(sqlIdentPattern)
	// columnTypeRefRe matches a column reference with %TYPE, whose dotted
	// name is group 1, or a quoted name, string or comment, which can hold
	// text that only looks like one.
	columnTypeRefRe = regexp.MustCompile(`(?is)(` + sqlIdentPattern + `(?:\s*\.\s*` + sqlIdentPattern + `)+)\s*%\s*type\b` +
		`|"(?:[^"]|"")*"|'(?:[^']|'')*'|--[^\n]*|/\*.*?\*/`)
)

// ResolveColumnTypes returns desired with every column%TYPE in the
// arguments and return types of its routines replaced by the type of the
// column, as PostgreSQL does when it creates the routine. The column is
// looked up in declared, the whole schema desired is part of, and then in
// live. A reference to a column neither has stays as it is written.
//
// Without opts.Unsafe the plan leaves the type of an existing column alone,
// so an argument gets the live type of a column declared with another one,
// and still names the live routine. A return type gets the declared type,
// which reports the change. desired itself is not modified.
func ResolveColumnTypes(live *Live, desired, declared *schema.Database, opts Options) *schema.Database {
	if !usesColumnTypes(desired) {
		return desired
	}
	r := newColumnTypeResolver(live, withExternal(declared, opts))
	args := func(s string) string { return r.text(s, !opts.Unsafe) }
	out := *desired
	out.Functions = mapRoutines(desired.Functions, func(c *schema.Function) {
		c.ArgsSig, c.Returns = args(c.ArgsSig), r.text(c.Returns, false)
	})
	out.Procedures = mapRoutines(desired.Procedures, func(c *schema.Procedure) {
		c.ArgsSig = args(c.ArgsSig)
	})
	out.Aggregates = mapRoutines(desired.Aggregates, func(c *schema.Aggregate) {
		c.ArgsSig, c.SType = args(c.ArgsSig), args(c.SType)
	})
	return &out
}

// mapRoutines returns a copy of m with edit applied to a copy of each
// routine, and nil for nil.
func mapRoutines[T any](m map[string]*T, edit func(*T)) map[string]*T {
	if m == nil {
		return nil
	}
	return cloneMap(m, func(v *T) *T {
		if v == nil {
			return nil
		}
		c := *v
		edit(&c)
		return &c
	})
}

// IntrospectColumnTypes loads into live.ColumnTypes the types of the
// columns that desired names with %TYPE and that neither desired nor
// Introspect gives a type: those of views, materialized views and the
// system catalogs. It runs no query when there are none.
func IntrospectColumnTypes(ctx context.Context, pool *pgxpool.Pool, live *Live, desired *schema.Database) error {
	if live == nil || desired == nil || pool == nil || !usesColumnTypes(desired) {
		return nil
	}
	r := newColumnTypeResolver(live, desired)
	r.missing = map[RelationColumn]bool{}
	for _, s := range routineTypeTexts(desired) {
		r.text(s, false)
	}
	if len(r.missing) == 0 {
		return nil
	}
	var schemas, relations, columns []string
	for c := range r.missing {
		s, name := splitQualified(c.Relation)
		schemas, relations, columns = append(schemas, s), append(relations, name), append(columns, c.Column)
	}
	found := map[RelationColumn]string{}
	batch := &queryBatch{}
	batch.add(`
		select n.nspname, c.relname, a.attname, format_type(a.atttypid, null)
		from unnest($1::text[], $2::text[], $3::text[]) r(nsp, rel, col)
		join pg_namespace n on n.nspname = r.nsp
		join pg_class c on c.relnamespace = n.oid and c.relname = r.rel
		join pg_attribute a on a.attrelid = c.oid and a.attname = r.col and not a.attisdropped
	`, func(rows pgx.Rows) error {
		for rows.Next() {
			var s, relation, column, typ string
			if err := rows.Scan(&s, &relation, &column, &typ); err != nil {
				return err
			}
			found[RelationColumn{s + "." + relation, column}] = typ
		}
		return nil
	}, schemas, relations, columns)
	if err := batch.run(ctx, pool); err != nil {
		return err
	}
	live.ColumnTypes = found
	return nil
}

// routineTypeTexts returns the argument lists and types in which the
// routines of d may use %TYPE.
func routineTypeTexts(d *schema.Database) []string {
	var out []string
	for _, f := range d.Functions {
		if f != nil {
			out = append(out, f.ArgsSig, f.Returns)
		}
	}
	for _, p := range d.Procedures {
		if p != nil {
			out = append(out, p.ArgsSig)
		}
	}
	for _, ag := range d.Aggregates {
		if ag != nil {
			out = append(out, ag.ArgsSig, ag.SType)
		}
	}
	return out
}

func usesColumnTypes(d *schema.Database) bool {
	return d != nil && slices.ContainsFunc(routineTypeTexts(d), hasColumnTypeRef)
}

// hasColumnTypeRef reports whether s names a type with %TYPE.
func hasColumnTypeRef(s string) bool {
	if !strings.Contains(s, "%") {
		return false
	}
	for _, m := range columnTypeRefRe.FindAllStringSubmatch(s, -1) {
		if m[1] != "" {
			return true
		}
	}
	return false
}

type columnTypeResolver struct {
	live     *Live
	declared *schema.Database
	// missing, when not nil, collects the columns looked for that have no
	// known type.
	missing map[RelationColumn]bool
}

func newColumnTypeResolver(live *Live, declared *schema.Database) *columnTypeResolver {
	if live == nil {
		live = &Live{}
	}
	if declared == nil {
		declared = &schema.Database{}
	}
	return &columnTypeResolver{live: AfterRenames(live, declared), declared: declared}
}

// text replaces the %TYPE references in s that name a known column.
// preferLive gives a column that exists its live type where the declared
// one differs.
func (r *columnTypeResolver) text(s string, preferLive bool) string {
	if !strings.Contains(s, "%") {
		return s
	}
	return columnTypeRefRe.ReplaceAllStringFunc(s, func(m string) string {
		ref := columnTypeRefRe.FindStringSubmatch(m)[1]
		if ref == "" {
			return m
		}
		if t := r.reference(ref, preferLive); t != "" {
			return t
		}
		return m
	})
}

// reference returns the type of the column that ref,
// "[[database.]schema.]relation.column" in SQL, names, or "".
func (r *columnTypeResolver) reference(ref string, preferLive bool) string {
	names := sqlIdentRe.FindAllString(ref, -1)
	for i, n := range names {
		names[i] = foldedIdent(n)
	}
	column, relation := names[len(names)-1], names[len(names)-2]
	schemas := []string{}
	if len(names) > 2 {
		schemas = append(schemas, names[len(names)-3])
	} else {
		if strings.HasPrefix(relation, "pg_") {
			schemas = append(schemas, "pg_catalog")
		}
		schemas = append(schemas, r.live.SearchPath...)
		if !slices.Contains(schemas, "public") {
			schemas = append(schemas, "public")
		}
	}
	missing := []RelationColumn{}
	for _, s := range schemas {
		c := RelationColumn{s + "." + relation, column}
		if t := r.column(c, preferLive); t != "" {
			return t
		}
		missing = append(missing, c)
		if vw := r.declared.Views[c.Relation]; vw != nil && vw.RenamedFrom != "" {
			missing = append(missing, RelationColumn{renameSource(c.Relation, vw.RenamedFrom), column})
		}
	}
	for _, c := range missing {
		if t := r.live.ColumnTypes[c]; t != "" {
			return t
		}
	}
	if r.missing != nil {
		for _, c := range missing {
			r.missing[c] = true
		}
	}
	return ""
}

// column returns the type of a column of a table or composite type, or "".
func (r *columnTypeResolver) column(c RelationColumn, preferLive bool) string {
	declared, live := r.declaredType(c, map[string]bool{}), r.liveType(c)
	if declared == "" || preferLive && live != "" && normalizeColumnType(declared) != normalizeColumnType(live) {
		return live
	}
	return declared
}

func (r *columnTypeResolver) liveType(c RelationColumn) string {
	if lt := r.live.Tables[c.Relation]; lt != nil && lt.Columns[c.Column] != nil {
		return lt.Columns[c.Column].Type
	}
	return r.live.CompositeAttributes[c.Relation][c.Column]
}

// declaredType returns the type the YAML gives a column, which a
// partition, an inheritance child or a typed table may get from the
// relation it is based on, or "" when pgy doesn't manage it. seen guards
// against declarations that refer to each other in a circle.
func (r *columnTypeResolver) declaredType(c RelationColumn, seen map[string]bool) string {
	if seen[c.Relation] || r.live.ExtensionMembers["rel:"+c.Relation] || r.declared.External.InSchema(c.Relation) {
		return ""
	}
	seen[c.Relation] = true
	if td := r.declared.Types[c.Relation]; td != nil {
		return td.Attributes[c.Column]
	}
	dt := r.declared.Tables[c.Relation]
	if dt == nil {
		return ""
	}
	if col := dt.Columns[c.Column]; col != nil && col.Type != "" {
		return withoutSerial(col.Type)
	}
	for _, base := range append([]string{dt.PartitionOf, dt.Of}, dt.Inherits...) {
		if base == "" {
			continue
		}
		if t := r.declaredType(RelationColumn{base, c.Column}, seen); t != "" {
			return t
		}
		if t := r.liveType(RelationColumn{base, c.Column}); t != "" {
			return t
		}
	}
	return ""
}

// withoutSerial returns the integer type of a serial column type, and any
// other type as it is.
func withoutSerial(t string) string {
	if !isSerialType(t) {
		return t
	}
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "smallserial", "serial2":
		return "smallint"
	case "bigserial", "serial8":
		return "bigint"
	}
	return "integer"
}
