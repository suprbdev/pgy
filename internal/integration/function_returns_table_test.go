package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/diff"
)

func TestIntegrationReturnsTableChanges(t *testing.T) {
	pool := connect(t)
	ctx := context.Background()
	sch := freshSchema(t, pool)
	user, owner := freshRole(t, pool, "user"), freshRole(t, pool, "owner")
	for _, c := range []struct{ name, live, liveBody, returns, body string }{
		{"to table", "integer", "select 1", "table(a integer, b integer)", "select 1, 2"},
		{"from table", "table(a integer)", "select 1", "integer", "select 1"},
		{"setof to table", "setof integer", "select 1", "table(a integer)", "select 1"},
		{"column added", "table(a integer)", "select 1", "table(a integer, b integer)", "select 1, 2"},
		{"column removed", "table(a integer, b integer)", "select 1, 2", "table(a integer)", "select 1"},
		{"column renamed", "table(a integer)", "select 1", "table(b integer)", "select 1"},
		{"columns reordered", "table(a integer, b integer)", "select 1, 2", "table(b integer, a integer)", "select 1, 2"},
		{"column retyped", "table(a integer)", "select 1", "table(a bigint)", "select 1::bigint"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, strings.NewReplacer("SCH", sch, "USER", user, "OWNER", owner, "RETURNS", c.live, "BODY", c.liveBody).Replace(`
				drop function if exists SCH.f();
				create function SCH.f() returns RETURNS language sql as 'BODY';
				revoke all on function SCH.f() from public;
				grant execute on function SCH.f() to "USER";
				comment on function SCH.f() is 'kept';
				alter function SCH.f() owner to "OWNER"`)); err != nil {
				t.Fatal(err)
			}
			state := func() (acl, rest string) {
				if err := pool.QueryRow(ctx, `select proacl::text, format('%s %s', proowner::regrole, obj_description(oid, 'pg_proc')) from pg_proc where pronamespace = $1::regnamespace and proname = 'f'`, sch).Scan(&acl, &rest); err != nil {
					t.Fatal(err)
				}
				return acl, rest
			}
			acl, rest := state()
			d := loadSpellingYAML(t, strings.NewReplacer("SCH", sch, "RETURNS", c.returns, "BODY", c.body).Replace(`
schema SCH:
  function f():
    returns: RETURNS
    language: sql
    body: BODY
`))
			live := introspectAll(t, pool)
			safe := diff.Plan(live, d, false)
			if sql := diff.Render(safe); sql != "" || len(safe.Warnings) != 1 || !strings.Contains(safe.Warnings[0].Message, "return type changed") {
				t.Errorf("without --unsafe there is only a warning, got %+v and:\n%s", safe.Warnings, sql)
			}
			plan := diff.Plan(live, d, true)
			if sql := diff.Render(plan); !strings.Contains(sql, "drop function") || strings.Contains(sql, "or replace") {
				t.Errorf("want DROP and CREATE:\n%s", sql)
			}
			applyPlan(t, pool, plan)
			if again := diff.Render(diff.Plan(introspectAll(t, pool), d, true)); again != "" {
				t.Errorf("plan did not converge:\n%s", again)
			}
			if gotACL, gotRest := state(); gotACL != acl || gotRest != rest {
				t.Errorf("grants, owner and comment must be restored: got %s %s, want %s %s", gotACL, gotRest, acl, rest)
			}
		})
	}
}

func TestIntegrationReturnsTableSpellings(t *testing.T) {
	pool := connect(t)
	sch := freshSchema(t, pool)
	d := loadSpellingYAML(t, strings.ReplaceAll(`
schema SCH:
  type mood:
    type: enum
    labels: [ok]
  table t:
    columns:
      id: {type: int}
  function f():
    dependsOn: [table SCH.t]
    returns: |
      TABLE (
        ID int4, "Id" int8, "a, b" varchar(10), "p(q" numeric(10,2)[], "q""q" text, -- a comment, ignored
        c1 timestamptz(3), c2 timestamp(2) with time zone, c3 time(2) without time zone,
        c4 char(3), c5 bpchar, c6 "char", c7 national character varying(4), c8 bit(3), c9 bit varying(3),
        d1 int array, d2 int[3], d3 interval day to second, d4 float(10), d5 float, d6 dec(3,1), d7 bool,
        e1 SCH.mood, e2 SCH.mood[], e3 SCH.t, e4 SCH.t.id%type, e5 pg_catalog.int4
      )
    language: plpgsql
    body: begin return; end
  function s1():
    returns: float(10)
    language: sql
    body: select 1::real
  function s2():
    returns: int array
    language: sql
    body: select array[1]
`, "SCH", sch))
	applyPlan(t, pool, diff.Plan(introspectAll(t, pool), d, true))
	plan := diff.Plan(introspectAll(t, pool), d, true)
	if sql := diff.Render(plan); sql != "" {
		t.Errorf("types that are only written differently are no change:\n%s", sql)
	}
}

func TestIntegrationReturnTypesFollowRenames(t *testing.T) {
	pool := connect(t)
	ctx := context.Background()
	sch := freshSchema(t, pool)
	if _, err := pool.Exec(ctx, strings.ReplaceAll(`
		create type SCH.mood as enum ('ok');
		create table SCH.items (id int not null);
		create function SCH.f() returns table(mood SCH.mood, i SCH.items) language plpgsql as 'begin return; end';
		create function SCH.g() returns setof SCH.items language plpgsql as 'begin return; end';
		create function SCH.h() returns SCH.mood[] language plpgsql as 'begin return null; end'`, "SCH", sch)); err != nil {
		t.Fatal(err)
	}
	d := loadSpellingYAML(t, strings.ReplaceAll(`
schema SCH:
  type feeling:
    renamedFrom: mood
    type: enum
    labels: [ok]
  table products:
    renamedFrom: items
    columns:
      id: {type: int}
  function f():
    returns: table(mood SCH.feeling, i SCH.products)
    language: plpgsql
    body: begin return; end
  function g():
    returns: setof SCH.products
    language: plpgsql
    body: begin return; end
  function h():
    returns: SCH.feeling[]
    language: plpgsql
    body: begin return null; end
`, "SCH", sch))
	plan := diff.Plan(introspectAll(t, pool), d, true)
	if sql := diff.Render(plan); strings.Contains(sql, "function") || strings.Count(sql, "rename to") != 2 {
		t.Errorf("only the type and the table are renamed:\n%s", sql)
	}
	applyPlan(t, pool, plan)
	if again := diff.Render(diff.Plan(introspectAll(t, pool), d, true)); again != "" {
		t.Errorf("plan did not converge:\n%s", again)
	}
}
