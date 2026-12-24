package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/suprbdev/pgy/internal/db"
	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/group"
	"github.com/suprbdev/pgy/internal/schema"
)

// planYAML plans the YAML y against pool the way pgy diff does with opts.
func planYAML(t *testing.T, pool *pgxpool.Pool, y string, opts diff.Options) *diff.PlanDiff {
	t.Helper()
	d, err := schema.LoadAndMerge([]string{writeYAML(t, y)})
	if err != nil {
		t.Fatalf("%v\n%s", err, y)
	}
	return diff.PlanWith(introspectWith(t, pool, d, opts), d, opts)
}

func rendered(p *diff.PlanDiff) string { return diff.Render(p) + diff.RenderConcurrent(p) }

func dependentWarnings(p *diff.PlanDiff) []string {
	out := []string{}
	for _, w := range p.Warnings {
		if w.Kind == "dependents" {
			out = append(out, w.Message)
		}
	}
	return out
}

const oldRoutine = `
  function f(p int):
    returns: integer
    language: sql
    immutable: true
    body: select 1;`

const newRoutine = `
  function f(p int):
    returns: bigint
    language: sql
    immutable: true
    body: select 1::bigint;`

// TestIntegrationRoutineRecreateWithDependents changes the return type of a
// function that declared objects use: the plan applies, a second diff is
// empty and what the YAML leaves unmanaged is kept.
func TestIntegrationRoutineRecreateWithDependents(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// before is the YAML after the function, and after the one it
		// changes to; "" for the same.
		before, after string
		// old and new are the function's declarations; "" for the default.
		old, new string
		// setup runs once before is applied.
		setup string
		opts  diff.Options
		want  []string
		// state is a query whose result the plan has to leave alone.
		state string
	}{
		{name: "policy", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0"}`,
			setup: `comment on policy read on item is 'kept'`,
			want:  []string{`drop policy "read" on "public"."item";`, `comment on policy "read"`},
			state: `select obj_description(oid, 'pg_policy') from pg_policy`},
		{name: "policy that stops using it", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0"}`, after: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "true"}`},
		{name: "removed policy", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0"}
      all: {for: select, using: "true"}`, after: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      all: {for: select, using: "true"}`},
		{name: "check", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    constraints:
      pos: {type: check, expression: "public.f(id) > 0"}`,
			setup: `comment on constraint pos on item is 'kept'; insert into item values (1)`,
			state: `select obj_description(oid, 'pg_constraint'), convalidated from pg_constraint where conname = 'pos'`},
		{name: "index", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    indexes:
      item_f: {columns: ["(public.f(id))"]}
      item_w: {columns: [id], where: "public.f(id) > 0"}`,
			setup: `comment on index item_f is 'kept'; alter table item cluster on item_f; alter index item_f alter column 1 set statistics 77`,
			state: `select obj_description('item_f'::regclass), indisclustered, (select attstattarget from pg_attribute where attrelid = 'item_f'::regclass) from pg_index where indexrelid = 'item_f'::regclass`},
		{name: "concurrent index", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    indexes:
      item_f: {columns: ["(public.f(id))"], concurrently: true}`,
			setup: `comment on index item_f is 'kept'`,
			state: `select obj_description('item_f'::regclass)`},
		{name: "trigger", before: `
  function tg():
    returns: trigger
    language: plpgsql
    body: begin return new; end
  table item:
    columns:
      id: {type: int, primaryKey: true}
    triggers:
      tr: {timing: before, events: [insert], level: row, when: "public.f(new.id) > 0", procedure: public.tg()}`,
			setup: `alter table item disable trigger tr; comment on trigger tr on item is 'kept'`,
			state: `select tgenabled::text, obj_description(oid, 'pg_trigger') from pg_trigger where tgname = 'tr'`},
		{name: "default", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: bigint, default: "public.f(2)"}`,
			setup: `insert into item values (1, 5)`,
			state: `select id, n from item`},
		{name: "changed default", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: bigint, default: "public.f(2)"}`, after: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: bigint, default: 7}`},
		{name: "generated column", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      g: {type: bigint, generated: "public.f(id)"}
    indexes:
      item_g: {columns: [g]}
  view w:
    query: select g from public.item`,
			setup: `insert into item values (1)`,
			state: `select id, g from item`},
		{name: "statistics", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: int}
    statistics:
      st: {columns: ["(public.f(id))", n]}`,
			setup: `comment on statistics st is 'kept'; alter statistics st set statistics 55`,
			state: `select obj_description(oid, 'pg_statistic_ext'), stxstattarget from pg_statistic_ext`},
		{name: "views", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
  view v:
    query: select id, public.f(id) as x from public.item
  view w:
    query: select id from public.v
  materialized view m:
    query: select id from public.w
    indexes:
      m_id: {columns: [id], unique: true}`,
			setup: `comment on view w is 'kept'; insert into item values (3); refresh materialized view m`,
			want:  []string{`drop materialized view "public"."m";`},
			state: `select obj_description('w'::regclass), (select id from m)`},
		{name: "domain", before: `
  domain dm:
    type: integer
    default: public.f(1)
    check: public.f(value) > 0
  table item:
    columns:
      id: {type: int, primaryKey: true}
      d: {type: public.dm}`},
		{name: "routine bodies", before: `
  function g(a int):
    returns: bigint
    language: sql
    body: begin atomic select public.f(a)::bigint; end
  function h(a int default public.f(1)):
    returns: int
    language: sql
    body: select a
  procedure p():
    language: sql
    body: begin atomic select public.g(1); end
  view v:
    query: select public.g(1) as x`,
			setup: `comment on function g(int) is 'kept'; revoke execute on function g(int) from public`,
			state: `select obj_description(oid, 'pg_proc'), proacl::text from pg_proc where proname = 'g'`},
		{name: "partitions", before: `
  table ev:
    columns:
      id: {type: int, default: "public.f(1)"}
      n: {type: bigint, default: "public.f(2)"}
    partitionBy: {range: [id]}
    constraints:
      pos: {type: check, expression: "public.f(id) > 0"}
    indexes:
      ev_f: {columns: ["(public.f(id))"]}
  table ev1:
    partitionOf: public.ev
    forValues: {from: [1], to: [10]}`,
			setup: `insert into ev values (1, 1); alter table ev1 alter column n set default f(9)`,
			state: `select pg_get_expr(adbin, adrelid) from pg_attrdef where adrelid = 'ev1'::regclass and adnum = 2`},
		{name: "renamed argument", old: oldRoutine, new: strings.Replace(oldRoutine, "p int", "q int", 1), before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0"}
  view v:
    query: select public.f(id) as x from public.item`},
		{name: "removed argument default", old: strings.Replace(oldRoutine, "p int", "p int default 1", 1), new: oldRoutine, before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0"}`},
		{name: "renamed table", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0"}
  view v:
    query: select public.f(id) as x from public.item`, after: `
  table things:
    renamedFrom: item
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0"}
  view v:
    query: select public.f(id) as x from public.things`},
		{name: "pruned view and column", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: bigint, default: "public.f(1)"}
  view v:
    query: select id, public.f(id) as x from public.item
  view w:
    query: select id from public.v`, after: `
  table item:
    columns:
      id: {type: int, primaryKey: true}`, opts: diff.Options{Prune: true}},
		{name: "used by another recreated function", old: oldRoutine + `
  function g(p int):
    returns: integer
    language: sql
    body: begin atomic select public.f(p); end`, new: newRoutine + `
  function g(p int):
    returns: bigint
    language: sql
    body: begin atomic select public.f(p); end`, before: `
  view v:
    query: select public.g(1) as x, public.f(1) as y`},
		{name: "aggregate", before: `
  function s(a int, b int):
    returns: int
    language: sql
    body: select 1
  aggregate ag(int):
    sfunc: public.s
    stype: int
    finalfunc: public.f
  view v:
    query: select public.ag(1) as x`,
			setup: `comment on aggregate ag(int) is 'kept'; revoke execute on function ag(int) from public`,
			state: `select obj_description(oid, 'pg_proc'), proacl::text from pg_proc where proname = 'ag'`},
		{name: "exclusion constraint", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
    constraints:
      ex: {type: exclude, expression: "using btree ((public.f(id)) with =)"}`},
		{name: "inheritance", before: `
  table base:
    columns:
      id: {type: int, default: "public.f(1)"}
    constraints:
      pos: {type: check, expression: "public.f(id) > 0"}
  table child:
    inherits: [public.base]
    columns:
      n: {type: int}`},
		{name: "trigger and rule on a view", before: `
  function tg():
    returns: trigger
    language: plpgsql
    body: begin return new; end
  table item:
    columns:
      id: {type: int, primaryKey: true}
    rules:
      ru: {event: delete, instead: true, where: "public.f(old.id) > 5", do: nothing}
  view v:
    query: select id, public.f(id) as x from public.item
    triggers:
      tr: {timing: instead of, events: [insert], level: row, procedure: public.tg()}`,
			setup: `comment on trigger tr on v is 'kept'; comment on rule ru on item is 'kept'`,
			state: `select obj_description(t.oid, 'pg_trigger'), obj_description(r.oid, 'pg_rewrite') from pg_trigger t, pg_rewrite r where tgname = 'tr' and rulename = 'ru'`},
		{name: "pruned dependents", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}`,
			setup: `
				create table gone (id int default f(1), g bigint generated always as (f(id)) stored, check (f(id) > 0));
				create view vg as select g from gone;
				create table part (id int default f(3)) partition by range (id);
				create table part1 partition of part for values from (1) to (5);
				create index on part ((f(id)));
				create function b() returns int language sql begin atomic select f(1); end;
				create function s(a int, b int) returns int language sql as 'select 1';
				create aggregate ag(int) (sfunc = s, stype = int, finalfunc = f);
				create view va as select ag(1), b();
				create domain dm as int default f(1) check (f(value) > 0);
				alter table item add constraint hand check (f(id) > 0);
				create index hand_i on item ((f(id)));
				create statistics hand_s on (f(id)), id from item;
				create function tg() returns trigger language plpgsql as 'begin return new; end';
				create trigger hand_t before insert on item for each row when (f(new.id) > 0) execute function tg()`,
			opts: diff.Options{Prune: true}},
		{name: "return type that follows a column", old: strings.Replace(oldRoutine, "integer", "public.item.n%TYPE", 1), new: strings.Replace(oldRoutine, "integer", "public.item.n%TYPE", 1), before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: int}
    policies:
      read: {for: select, using: "public.f(id) > 0"}`, after: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: bigint}
    policies:
      read: {for: select, using: "public.f(id) > 0"}`, want: []string{`drop function "public"."f"(p int);`}},
		{name: "column type change", before: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: int}
    policies:
      read: {for: select, using: "public.f(n) > 0"}
  view v:
    query: select public.f(id) as x, n from public.item`, after: `
  table item:
    columns:
      id: {type: int, primaryKey: true}
      n: {type: smallint}
    policies:
      read: {for: select, using: "public.f(n) > 0"}
  view v:
    query: select public.f(id) as x, n from public.item`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := freshDatabase(t, admin, "pgytest_routine_dependents")
			if tc.old == "" {
				tc.old, tc.new = oldRoutine, newRoutine
			}
			if tc.after == "" {
				tc.after = tc.before
			}
			opts := tc.opts
			opts.Unsafe = true
			applyPlan(t, pool, planYAML(t, pool, "schema public:"+tc.old+tc.before, opts))
			if tc.setup != "" {
				if _, err := pool.Exec(ctx, tc.setup); err != nil {
					t.Fatal(err)
				}
			}
			state := func() string {
				if tc.state == "" {
					return ""
				}
				var out string
				if err := pool.QueryRow(ctx, "select string_agg(s::text, '; ') from ("+tc.state+") s").Scan(&out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			before := state()
			y := "schema public:" + tc.new + tc.after
			plan := planYAML(t, pool, y, opts)
			sql := rendered(plan)
			if w := dependentWarnings(plan); len(w) > 0 {
				t.Errorf("unexpected warnings: %q\n%s", w, sql)
			}
			for _, w := range tc.want {
				if !strings.Contains(sql, w) {
					t.Errorf("missing %s in:\n%s", w, sql)
				}
			}
			if stmt, err := applyAsMigrations(ctx, pool, plan); err != nil {
				t.Fatalf("%s: %v\nplan:\n%s", stmt, err, sql)
			}
			if again := rendered(planYAML(t, pool, y, opts)); strings.TrimSpace(again) != "" {
				t.Errorf("plan did not converge:\n%s\nafter:\n%s", again, sql)
			}
			if got := state(); got != before {
				t.Errorf("state changed from %s to %s\nplan:\n%s", before, got, sql)
			}
		})
	}
}

// TestIntegrationRoutineRecreateUndeclaredDependents changes the return type
// of a function that objects the YAML doesn't declare use, which the plan
// can't drop: it names them.
func TestIntegrationRoutineRecreateUndeclaredDependents(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	const table = `
  table item:
    columns:
      id: {type: int, primaryKey: true}`
	for _, tc := range []struct {
		name, setup string
		want        []string
	}{
		{"policy", `create policy hand on item using (f(id) > 0)`, []string{"policy hand on table item"}},
		{"view", `create view v as select f(id) from item`, []string{"view v"}},
		{"several", `create view v as select f(id) from item; alter table item add constraint hand check (f(id) > 0)`, []string{"view v", "constraint hand on table item"}},
		{"partition key", `create table part (id int) partition by range (f(id))`, []string{"table part"}},
		{"aggregate", `create function s(a int, b int) returns int language sql as 'select 1'; create aggregate ag(int) (sfunc = s, stype = int, finalfunc = f)`, []string{"function ag(integer)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := freshDatabase(t, admin, "pgytest_routine_undeclared")
			opts := diff.Options{Unsafe: true}
			applyPlan(t, pool, planYAML(t, pool, "schema public:"+strings.Replace(oldRoutine, "select 1", "select p", 1)+table, opts))
			if _, err := pool.Exec(ctx, tc.setup); err != nil {
				t.Fatal(err)
			}
			plan := planYAML(t, pool, "schema public:"+newRoutine+table, opts)
			got := strings.Join(dependentWarnings(plan), "\n")
			if len(dependentWarnings(plan)) != 1 || !strings.Contains(got, "function public.f(p int)") {
				t.Errorf("want one warning about the function, got %q", got)
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("the warning does not name %s: %q", w, got)
				}
			}
			if _, err := applyAsMigrations(ctx, pool, plan); err == nil {
				t.Errorf("the plan applies, so the warning is wrong:\n%s", rendered(plan))
			}
		})
	}
}

// TestIntegrationSplitRoutineRecreate changes the return type of a function
// that objects in other files use: the migration that replaces the function
// also drops them and creates them again.
func TestIntegrationSplitRoutineRecreate(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	pool := freshDatabase(t, admin, "pgytest_routine_split")
	files := func(routine, helper string) []string {
		return []string{
			writeYAML(t, "schema public:"+routine),
			writeYAML(t, `
schema public:
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0`+helper+`"}
`),
			writeYAML(t, `
schema public:
  view v:
    query: select public.f(id) as x from public.item
`),
			writeYAML(t, `
schema public:
  function helper():
    returns: boolean
    language: sql
    body: select true
  table other:
    columns:
      id: {type: int, primaryKey: true}
`),
		}
	}
	apply := func(paths []string, opts diff.Options) []group.Step {
		t.Helper()
		full, err := schema.LoadAndMerge(paths)
		if err != nil {
			t.Fatal(err)
		}
		groups, err := group.Split(paths, group.ModeFile)
		if err != nil {
			t.Fatal(err)
		}
		steps, err := group.Plan(introspectWith(t, pool, full, opts), paths, groups, opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range steps {
			if w := dependentWarnings(s.Plan); len(w) > 0 {
				t.Errorf("step %s: unexpected warnings: %q", s.Name, w)
			}
			if err := db.ApplyInTx(ctx, pool, diff.Render(s.Plan)); err != nil {
				t.Fatalf("step %s: %v\n%s", s.Name, err, group.Render(steps))
			}
		}
		if again := rendered(diff.PlanWith(introspectWith(t, pool, full, opts), full, opts)); strings.TrimSpace(again) != "" {
			t.Errorf("split plan did not converge:\n%s\nafter:\n%s", again, group.Render(steps))
		}
		return steps
	}
	if steps := apply(files(oldRoutine, ""), diff.Options{Unsafe: true}); len(steps) != 4 {
		t.Fatalf("want a migration for each file, got %d", len(steps))
	}
	if steps := apply(files(newRoutine, ""), diff.Options{Unsafe: true}); len(steps) != 1 {
		t.Errorf("the function and what uses it change in one migration, got:\n%s", group.Render(steps))
	}
	apply(files(oldRoutine, " and public.helper()"), diff.Options{Unsafe: true})
	if _, err := pool.Exec(ctx, `create view gone as select f(id) from other; create view gone2 as select * from gone; create function gf() returns int language sql begin atomic select f(1); end`); err != nil {
		t.Fatal(err)
	}
	apply(files(newRoutine, ""), diff.Options{Unsafe: true, Prune: true})
}

// TestIntegrationRoutineRecreateNotOwner changes the return type of a
// function the connecting role owns, which a policy and a view of another
// role use: neither the function nor what uses it changes.
func TestIntegrationRoutineRecreateNotOwner(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	app, team := freshRole(t, admin, "app"), freshRole(t, admin, "team")
	db := freshDatabase(t, admin, "pgytest_routine_not_owner")
	if _, err := db.Exec(ctx, strings.NewReplacer("APP", app, "TEAM", team).Replace(`
		alter role "APP" login password 'pgy';
		grant usage, create on schema public to "APP";
		create function f(p int) returns int language sql immutable as 'select 1';
		create table item (id int primary key);
		alter table item enable row level security;
		create policy read on item for select using (f(id) > 0);
		create view v as select f(id) as x from item;
		alter function f(int) owner to "APP";
		alter table item owner to "TEAM";
		alter view v owner to "TEAM";`)); err != nil {
		t.Fatal(err)
	}
	cfg := db.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = app, "pgy"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	plan := planYAML(t, pool, "schema public:"+newRoutine+`
  table item:
    columns:
      id: {type: int, primaryKey: true}
    policies:
      read: {for: select, using: "public.f(id) > 0"}
  view v:
    query: select public.f(id) as x from public.item
`, diff.Options{Unsafe: true})
	if sql := rendered(plan); strings.TrimSpace(sql) != "" {
		t.Errorf("the function can't be replaced without the other role's table and view, got:\n%s", sql)
	}
	if got := strings.Join(notOwnerMessages(plan), "\n"); !strings.Contains(got, "public.item") || !strings.Contains(got, "public.v") {
		t.Errorf("want not_owner warnings for the table and the view, got %q", got)
	}
}
