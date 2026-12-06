package diff

import (
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/schema"
)

func addColumnsPlan(cols map[string]*schema.Column) string {
	live := liveWithTablePK("public.t", map[string]*LiveColumn{"id": {Type: "integer"}})
	cols["id"] = &schema.Column{Type: "integer"}
	d := &schema.Database{Tables: map[string]*schema.Table{
		"public.t": {Name: "t", PrimaryKey: []string{"id"}, Columns: cols},
	}}
	return Render(Plan(live, d, false))
}

func addColumn(cn string) string {
	return `alter table "public"."t" add column "` + cn + `"`
}

func TestAddColumnGeneratedAfterItsInput(t *testing.T) {
	sql := addColumnsPlan(map[string]*schema.Column{
		"a_generated": {Type: "integer", Generated: "z_plain * 2"},
		"z_plain":     {Type: "integer", Default: "0"},
	})
	statementOrder(t, sql,
		`alter table "public"."t" add column "z_plain" integer not null default 0;`,
		`alter table "public"."t" add column "a_generated" integer not null generated always as (z_plain * 2) stored;`)
}

func TestAddColumnGeneratedAfterTwoInputs(t *testing.T) {
	sql := addColumnsPlan(map[string]*schema.Column{
		"b_total": {Type: "integer", Generated: "x_price * z_qty", Virtual: true},
		"a_note":  {Type: "text", Nullable: true},
		"x_price": {Type: "integer", Default: "0"},
		"z_qty":   {Type: "integer", Default: "1"},
	})
	statementOrder(t, sql, addColumn("a_note"), addColumn("x_price"), addColumn("z_qty"), addColumn("b_total"))
}

func TestAddColumnGeneratedChain(t *testing.T) {
	sql := addColumnsPlan(map[string]*schema.Column{
		"a_top":  {Type: "integer", Generated: "m_mid + 1"},
		"m_mid":  {Type: "integer", Generated: "z_base * 2"},
		"z_base": {Type: "integer", Default: "0"},
	})
	statementOrder(t, sql, addColumn("z_base"), addColumn("m_mid"), addColumn("a_top"))
}

func TestAddColumnGeneratedUnaffectedOrderKept(t *testing.T) {
	sql := addColumnsPlan(map[string]*schema.Column{
		"c_plain":  {Type: "integer", Default: "0"},
		"a_double": {Type: "integer", Generated: "id * 2"},
		"b_text":   {Type: "text", Nullable: true},
	})
	statementOrder(t, sql, addColumn("a_double"), addColumn("b_text"), addColumn("c_plain"))
}

func TestAddColumnGeneratedQuotedReference(t *testing.T) {
	sql := addColumnsPlan(map[string]*schema.Column{
		"a_generated": {Type: "integer", Generated: `"Z Plain" * 2`},
		"Z Plain":     {Type: "integer", Default: "0"},
	})
	statementOrder(t, sql, addColumn("Z Plain"), addColumn("a_generated"))
}

func TestAddColumnGeneratedIgnoresLiteralsAndFunctions(t *testing.T) {
	sql := addColumnsPlan(map[string]*schema.Column{
		"a_generated": {Type: "text", Generated: `upper('z_plain' || id::text) || z_cast::text`},
		"upper":       {Type: "text", Nullable: true},
		"z_plain":     {Type: "text", Nullable: true},
		"z_cast":      {Type: "text", Nullable: true},
		"text":        {Type: "text", Nullable: true},
	})
	statementOrder(t, sql, addColumn("text"), addColumn("upper"), addColumn("z_cast"), addColumn("a_generated"), addColumn("z_plain"))
}

func TestAddColumnGeneratedExistingInputKeepsOrder(t *testing.T) {
	live := liveWithTablePK("public.t", map[string]*LiveColumn{"id": {Type: "integer"}, "z_plain": {Type: "integer"}})
	d := &schema.Database{Tables: map[string]*schema.Table{
		"public.t": {Name: "t", PrimaryKey: []string{"id"}, Columns: map[string]*schema.Column{
			"id":          {Type: "integer"},
			"z_plain":     {Type: "integer"},
			"a_generated": {Type: "integer", Generated: "z_plain * 2"},
			"b_plain":     {Type: "integer", Nullable: true},
		}},
	}}
	statementOrder(t, Render(Plan(live, d, false)), addColumn("a_generated"), addColumn("b_plain"))
}

func TestAddColumnGeneratedCycleKeepsOrder(t *testing.T) {
	sql := addColumnsPlan(map[string]*schema.Column{
		"a_one":   {Type: "integer", Generated: "b_two + 1"},
		"b_two":   {Type: "integer", Generated: "a_one + 1"},
		"c_plain": {Type: "integer", Nullable: true},
	})
	if strings.Count(sql, "add column") != 3 {
		t.Fatalf("want every column added, got:\n%s", sql)
	}
	statementOrder(t, sql, addColumn("c_plain"), addColumn("a_one"), addColumn("b_two"))
}
