package integration

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/group"
	"github.com/suprbdev/pgy/internal/schema"
)

// introspectColumnTypes introspects pool the way pgy diff does for d.
func introspectColumnTypes(t *testing.T, pool *pgxpool.Pool, d *schema.Database) *diff.Live {
	t.Helper()
	live := introspectAll(t, pool)
	if err := diff.IntrospectColumnTypes(context.Background(), pool, live, d); err != nil {
		t.Fatal(err)
	}
	if err := diff.ProbeExpressions(context.Background(), pool, live, d); err != nil {
		t.Fatal(err)
	}
	return live
}

const columnTypesYAML = `
schema SCH:
  type mood:
    type: enum
    labels: [ok]
  type pair:
    type: composite
    attributes: {x: numeric}
  table t:
    columns:
      id: {type: IDTYPE}
      n: {type: serial}
      name: {type: varchar(20)}
      tags: {type: "text[]"}
      m: {type: SCH.mood}
      "Odd Col": {type: timestamptz(3)}
  view v:
    dependsOn: [table SCH.t]
    query: select id, name from SCH.t
  function f():
    returns: SCH.t.id%type
    language: plpgsql
    body: begin return 1; end
  function g():
    returns: setof SCH.t.name%TYPE
    language: plpgsql
    body: begin return; end
  function h(x SCH.t.id%type, OUT y SCH.t.tags%type, z SCH.t.n%type default 1 + 1):
    returns: SCH.t.tags%type
    language: plpgsql
    comment: kept
    body: begin y := null; end
  function i(SCH.t."Odd Col"%type, SCH.pair.x%type):
    dependsOn: [view SCH.v]
    returns: table(a SCH.t.m%type, b SCH.live_only.d%type, c pg_class.relname%type, e SCH.v.name%type)
    language: plpgsql
    body: begin return; end
  procedure p(x SCH.t . m % type, r pg_catalog.pg_class.relname%type):
    language: plpgsql
    body: begin end
  aggregate agg(SCH.t.id%type):
    sfunc: int8pl
    stype: bigint
`

func TestIntegrationColumnTypes(t *testing.T) {
	pool := connect(t)
	ctx := context.Background()
	sch := freshSchema(t, pool)
	if _, err := pool.Exec(ctx, strings.ReplaceAll(`create table SCH.live_only (d date)`, "SCH", sch)); err != nil {
		t.Fatal(err)
	}
	load := func(idType string) *schema.Database {
		return loadSpellingYAML(t, strings.NewReplacer("SCH", sch, "IDTYPE", idType).Replace(columnTypesYAML))
	}
	unchanged := func(d *schema.Database) {
		t.Helper()
		live := introspectColumnTypes(t, pool, d)
		for _, unsafe := range []bool{false, true} {
			p := diff.PlanWith(live, d, diff.Options{Unsafe: unsafe})
			if sql := diff.Render(p); sql != "" || len(p.Warnings) != 0 {
				t.Errorf("unsafe=%v: want an empty plan, got %+v and:\n%s", unsafe, p.Warnings, sql)
			}
		}
	}

	d := load("bigint")
	applyPlan(t, pool, diff.Plan(introspectColumnTypes(t, pool, d), d, false))
	unchanged(d)

	if _, err := pool.Exec(ctx, strings.ReplaceAll(`drop function SCH.g(); create function SCH.g() returns setof integer language plpgsql as 'begin return; end'`, "SCH", sch)); err != nil {
		t.Fatal(err)
	}
	p := diff.Plan(introspectColumnTypes(t, pool, d), d, false)
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0].Message, "return type changed from SETOF integer to setof varchar(20)") {
		t.Errorf("a return type other than the column's is reported, got %+v", p.Warnings)
	}
	applyPlan(t, pool, diff.Plan(introspectColumnTypes(t, pool, d), d, true))
	unchanged(d)

	d = load("numeric")
	if sql := diff.Render(diff.Plan(introspectColumnTypes(t, pool, d), d, false)); strings.Contains(sql, "function") {
		t.Errorf("without --unsafe the column keeps its type, and so do the routines:\n%s", sql)
	}
}

func TestIntegrationColumnTypesFollowColumnChange(t *testing.T) {
	pool := connect(t)
	ctx := context.Background()
	sch := freshSchema(t, pool)
	load := func(idType string) *schema.Database {
		return loadSpellingYAML(t, strings.NewReplacer("SCH", sch, "IDTYPE", idType).Replace(`
schema SCH:
  table t:
    columns:
      id: {type: IDTYPE}
  function f():
    dependsOn: [table SCH.t]
    returns: SCH.t.id%type
    language: plpgsql
    body: begin return 1; end
  function h(x SCH.t.id%type):
    dependsOn: [table SCH.t]
    returns: int
    language: sql
    body: select 1
`))
	}
	d := load("int")
	applyPlan(t, pool, diff.Plan(introspectColumnTypes(t, pool, d), d, false))
	d = load("bigint")
	opts := diff.Options{Unsafe: true, Prune: true}
	applyPlan(t, pool, diff.PlanWith(introspectColumnTypes(t, pool, d), d, opts))
	if sql := diff.Render(diff.PlanWith(introspectColumnTypes(t, pool, d), d, opts)); sql != "" {
		t.Errorf("one migration has to be enough:\n%s", sql)
	}
	var got string
	if err := pool.QueryRow(ctx, `select string_agg(format('%s(%s) %s', proname, pg_get_function_arguments(oid), prorettype::regtype), '; ' order by proname, oid) from pg_proc where pronamespace = $1::regnamespace`, sch).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "f() bigint; h(x bigint) integer"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestIntegrationColumnTypesInSplitPlan(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	pool := freshDatabase(t, admin, "pgytest_column_types_split")
	if _, err := pool.Exec(ctx, `
		create schema app;
		create table app.t (id int);
		create function app.f() returns app.t.id%type language plpgsql as 'begin return 1; end'`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var paths []string
	for name, y := range map[string]string{
		"a.yml": `
schema app:
  function f():
    returns: app.t.id%type
    language: plpgsql
    body: begin return 1; end
`,
		"b.yml": `
schema app:
  table t:
    columns:
      id: {type: bigint}
`,
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(y), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	slices.Sort(paths)
	groups, err := group.Split(paths, "file")
	if err != nil {
		t.Fatal(err)
	}
	opts := diff.Options{Unsafe: true}
	steps, err := group.Plan(introspectAll(t, pool), paths, groups, opts)
	if err != nil {
		t.Fatal(err)
	}
	if sql := group.Render(steps); strings.Count(sql, "create function") != 1 || !strings.Contains(sql, "returns bigint") {
		t.Errorf("the function is recreated once, with the column's new type:\n%s", sql)
	}
	for _, s := range steps {
		applyPlan(t, pool, s.Plan)
	}
	if steps, err = group.Plan(introspectAll(t, pool), paths, groups, opts); err != nil {
		t.Fatal(err)
	}
	if sql := group.Render(steps); strings.TrimSpace(sql) != "" {
		t.Errorf("plan did not converge:\n%s", sql)
	}
}
