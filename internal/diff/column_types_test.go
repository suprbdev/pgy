package diff

import (
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/schema"
)

func TestResolveColumnTypes(t *testing.T) {
	live := emptyLive()
	live.SearchPath = []string{"app", "public"}
	live.Tables["public.t"] = &LiveTable{Columns: map[string]*LiveColumn{"id": {Type: "integer"}, "extra": {Type: "timestamp with time zone"}}}
	live.Tables["app.only_live"] = &LiveTable{Columns: map[string]*LiveColumn{"Name": {Type: "text"}}}
	live.Tables["app.old"] = &LiveTable{Columns: map[string]*LiveColumn{"a": {Type: "date"}}}
	live.CompositeAttributes = map[string]map[string]string{"app.pair": {"x": "numeric"}}
	live.ColumnTypes = map[RelationColumn]string{
		{"pg_catalog.pg_class", "relname"}: "name",
		{"public.v", "id"}:                 "bigint",
	}
	d := &schema.Database{
		Tables: map[string]*schema.Table{
			"public.t":   {Columns: map[string]*schema.Column{"id": {Type: "bigint"}, "tags": {Type: "varchar(5)[]"}}},
			"app.s":      {Columns: map[string]*schema.Column{"a": {Type: "bigserial"}, "b": {Type: "serial"}, "c": {Type: "smallserial"}}},
			"app.part":   {PartitionOf: "public.t"},
			"app.child":  {Inherits: []string{"app.s"}, Columns: map[string]*schema.Column{"own": {Type: "uuid"}}},
			"app.typed":  {Of: "app.point"},
			"app.new":    {RenamedFrom: "old"},
			"app.loop":   {PartitionOf: "app.loop"},
			"app.My.Tab": {Columns: map[string]*schema.Column{"Odd \"col": {Type: "jsonb"}}},
		},
		Types: map[string]*schema.TypeDef{"app.point": {Kind: "composite", Attributes: map[string]string{"x": "float8"}}},
	}
	for in, want := range map[string]string{
		"t.id%type":                          "bigint",
		"setof public.t.id%TYPE":             "setof bigint",
		"db.public.T.ID % Type":              "bigint",
		"t . tags%type":                      "varchar(5)[]",
		"t.extra%type":                       "timestamp with time zone",
		`only_live."Name"%type`:              "text",
		"only_live.Name%type":                "only_live.Name%type",
		"app.s.a%type":                       "bigint",
		"s.b%type":                           "integer",
		"s.c%type":                           "smallint",
		"part.id%type":                       "bigint",
		"part.extra%type":                    "timestamp with time zone",
		"child.a%type":                       "bigint",
		"child.own%type":                     "uuid",
		"typed.x%type":                       "float8",
		"point.x%type":                       "float8",
		"pair.x%type":                        "numeric",
		"new.a%type":                         "date",
		"loop.a%type":                        "loop.a%type",
		`app."My.Tab"."Odd ""col"%type`:      "jsonb",
		"pg_class.relname%type":              "name",
		"v.id%type":                          "bigint",
		"nope.id%type":                       "nope.id%type",
		"table(a t.id%type, b int)":          "table(a bigint, b int)",
		"(x t.id%type default 1, t.id%type)": "(x bigint default 1, bigint)",
		`("t.id%type" int /* t.id%type */)`:  `("t.id%type" int /* t.id%type */)`,
		"(x text default 't.id%type')":       "(x text default 't.id%type')",
		"int":                                "int",
	} {
		if got := newColumnTypeResolver(live, d).text(in, false); got != want {
			t.Errorf("text(%q) = %q, want %q", in, got, want)
		}
	}
	if got := newColumnTypeResolver(live, d).text("t.id%type", true); got != "integer" {
		t.Errorf("the live type is preferred over another declared one, got %q", got)
	}
}

func TestResolveColumnTypesOfUnmanagedTable(t *testing.T) {
	live := emptyLive()
	live.Tables["ext.t"] = &LiveTable{Columns: map[string]*LiveColumn{"id": {Type: "integer"}}}
	d := &schema.Database{
		Tables:    map[string]*schema.Table{"ext.t": {Columns: map[string]*schema.Column{"id": {Type: "bigint"}}}},
		Functions: map[string]*schema.Function{"app.f()": {Returns: "ext.t.id%type"}},
	}
	opts := Options{Unsafe: true, External: &schema.External{Schemas: []string{"ext"}}}
	out := ResolveColumnTypes(live, d, d, opts)
	if got := out.Functions["app.f()"].Returns; got != "integer" {
		t.Errorf("the plan leaves an external table's columns alone, so its live type counts, got %q", got)
	}
	if got := d.Functions["app.f()"].Returns; got != "ext.t.id%type" {
		t.Errorf("desired must not be modified, got %q", got)
	}
}

func columnTypeFixture(columnType string) (*Live, *schema.Database) {
	live := emptyLive()
	live.Schemas["app"] = true
	lt := newLiveTable()
	lt.Columns["id"] = &LiveColumn{Type: "integer"}
	live.Tables["app.t"] = lt
	for sig, returns := range map[string]string{"app.f()": "integer", "app.h(x integer)": "integer"} {
		live.Functions[sig] = true
		live.FunctionDefs[normalizeFunctionSignature(sig)] = &LiveFunction{Signature: sig, Kind: "f", Args: strings.Trim(sig[len("app.f"):], "()"), Body: "select 1", Returns: returns, Language: "sql", Volatility: "volatile", Security: "invoker", Parallel: "unsafe", Cost: 100}
		live.FunctionPublicExec[normalizeFunctionSignature(sig)] = true
	}
	return live, &schema.Database{
		Tables: map[string]*schema.Table{"app.t": {Name: "t", Columns: map[string]*schema.Column{"id": {Type: columnType}}}},
		Functions: map[string]*schema.Function{
			"app.f()":                {Name: "f", ArgsSig: "()", Returns: "app.t.id%type", Language: "sql", Body: "select 1"},
			"app.h(x app.t.id%type)": {Name: "h", ArgsSig: "(x app.t.id%type)", Returns: "int", Language: "sql", Body: "select 1"},
		},
	}
}

func TestColumnTypeRoutinesUnchanged(t *testing.T) {
	for _, unsafe := range []bool{false, true} {
		live, d := columnTypeFixture("int")
		p := PlanWith(live, d, Options{Unsafe: unsafe, Prune: unsafe})
		if sql := Render(p); sql != "" || len(p.Warnings) != 0 {
			t.Errorf("unsafe=%v: nothing changed, got %+v and:\n%s", unsafe, p.Warnings, sql)
		}
	}
	live, d := columnTypeFixture("int")
	live.FunctionDefs["app.f()"].Returns = "text"
	p := Plan(live, d, false)
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0].Message, "return type changed from text to int") {
		t.Errorf("a return type other than the column's is reported, got %+v", p.Warnings)
	}
}

func TestColumnTypeRoutinesFollowColumnChange(t *testing.T) {
	live, d := columnTypeFixture("bigint")
	p := Plan(live, d, false)
	if sql := Render(p); sql != "" {
		t.Errorf("without --unsafe the column and so the routines stay as they are, got:\n%s", sql)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0].Message, "return type changed from integer to bigint") {
		t.Errorf("expected a return type warning, got %+v", p.Warnings)
	}
	sql := Render(Plan(live, d, true))
	for _, want := range []string{
		`drop function "app"."f"();`,
		`create function "app"."f"() returns bigint`,
		`create function "app"."h"(x bigint) returns int`,
		`alter table "app"."t" alter column "id" type bigint;`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %s in:\n%s", want, sql)
		}
	}
	if again := Render(Plan(Simulate(live, d), d, true)); again != "" {
		t.Errorf("plan did not converge:\n%s", again)
	}
}
