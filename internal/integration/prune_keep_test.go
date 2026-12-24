package integration

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/group"
	"github.com/suprbdev/pgy/internal/schema"
)

// TestIntegrationPruneKeepsUsedObjects prunes objects that something the
// plan keeps still uses, directly or through other objects: they are kept
// with a warning each, and the plan applies.
func TestIntegrationPruneKeepsUsedObjects(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	const item = `
schema public:
  table item:
    columns:
      id: {type: bigint, primaryKey: true}
`
	const kept = " is not declared but still in use ("
	for _, tc := range []struct {
		name, setup, yaml string
		// drops are the plan's drops, warnings what its dependents warnings
		// start with.
		drops, warnings []string
	}{
		{
			name: "table whose row type a kept function takes",
			setup: `
create table basket (id bigint primary key);
create function basket_is_open(b basket) returns boolean language sql stable as 'select b.id > 0';
create policy item_open on item using (basket_is_open(null));`,
			warnings: []string{
				"table public.basket" + kept + "policy item_open on table item)",
				"function public.basket_is_open(b basket)" + kept + "policy item_open on table item)",
			},
		},
		{
			name: "what a kept table uses in turn",
			setup: `
create function positive(int) returns boolean language sql immutable as 'select $1 > 0';
create domain pos as int check (positive(value));
create type mood as enum ('a');
create type comp as (m mood);
create sequence s;
create collation c (locale = 'C');
create table far (id int primary key);
create table basket (id pos primary key default nextval('s'), c comp, n text collate c, far_id int references far (id));
create table gone (id int primary key);
create view gone_v as select id from basket;
create policy p on item using ((null::basket) is null);`,
			drops: []string{`drop view "public"."gone_v";`, `drop table "public"."gone";`},
			warnings: []string{
				"table public.basket" + kept + "policy p on table item)",
				"table public.far" + kept + "constraint basket_far_id_fkey on table basket)",
				"sequence public.s" + kept + "default value for column id of table basket)",
				"domain public.pos" + kept + "column id of table basket, default value for column id of table basket)",
				"type public.comp" + kept + "column c of table basket)",
				"type public.mood" + kept + "column m of composite type comp)",
				"collation public.c" + kept + "column n of table basket)",
				"function public.positive(integer)" + kept,
			},
		},
		{
			name: "views, types and domains used outside the managed schemas",
			setup: `
create schema other;
create view v as select id from item;
create materialized view mv as select id from item;
create type mood as enum ('a');
create domain pos as int;
create table free (id int primary key);
create view other.w as select v.id from v join mv using (id);
create table other.t (m mood, p pos[]);`,
			drops: []string{`drop table "public"."free";`},
			warnings: []string{
				"view public.v" + kept + "view other.w)",
				"materialized view public.mv" + kept + "view other.w)",
				"domain public.pos" + kept + "column p of table other.t)",
				"type public.mood" + kept + "column m of table other.t)",
			},
		},
		{
			name: "partition whose row type is used",
			setup: `
create schema other;
create table ev (id int, at date not null) partition by range (at);
create table ev1 partition of ev for values from ('2024-01-01') to ('2025-01-01');
create function other.f(ev1) returns boolean language sql immutable as 'select true';`,
			warnings: []string{"table public.ev" + kept + "function other.f(ev1))"},
		},
		{
			name: "column a kept view uses",
			setup: `
create schema other;
create type mood as enum ('a');
alter table item add column m mood, add column n int;
create view v as select m from item;
create function other.f(v) returns boolean language sql immutable as 'select true';`,
			drops: []string{`alter table "public"."item" drop column "n";`},
			warnings: []string{
				"dropping column public.item.m: view public.v still uses it",
				"view public.v" + kept + "function other.f(v))",
				"type public.mood" + kept + "column m of table item, column m of view v)",
			},
		},
		{
			name: "inheritance child of a kept table",
			setup: `
create schema other;
create table parent (id int);
create table child () inherits (parent);
create function other.f(parent) returns boolean language sql immutable as 'select true';`,
			warnings: []string{"table public.parent" + kept},
		},
		{
			name: "what the plan changes no longer uses the object",
			setup: `
create type mood as enum ('a');
create domain pos as int;
create sequence s;
create table old_t (id int);
create view old_v as select id from old_t;
create type comp as (m mood);
create table t (id int primary key default nextval('s'), m mood default 'a', p pos, x mood);
create view v as select id from old_v;
create policy p on t using ((null::old_t) is null);
create function f() returns int language sql begin atomic select id from old_t; end;
create table parent (id int, m mood);
create table child () inherits (parent);`,
			yaml: item + `
  type comp: {type: composite, attributes: {m: text}}
  table t:
    columns:
      id: {type: integer, primaryKey: true, default: "1"}
      m: {type: text, default: "'b'"}
      p: {type: integer}
    policies:
      p: {using: "true"}
  view v:
    query: select id::integer as id from item
  function f():
    returns: integer
    language: sql
    replace: true
    body: select 1
  table parent:
    columns:
      id: {type: integer}
  table child:
    inherits: [parent]
    columns: {}
`,
			drops: []string{
				`drop view "public"."old_v";`,
				`alter table "public"."parent" drop column "m";`,
				`alter table "public"."t" drop column "x";`,
				`drop table "public"."old_t";`,
				`drop sequence "public"."s";`,
				`drop domain "public"."pos";`,
				`drop type "public"."mood";`,
			},
		},
		{
			name: "default the YAML leaves out",
			setup: `
create sequence s;
create table t (id int primary key default nextval('s'));`,
			yaml: item + `
  table t:
    columns:
      id: {type: integer, primaryKey: true}
`,
			warnings: []string{"sequence public.s" + kept + "default value for column id of table t)"},
		},
		{
			name: "renamed table and column",
			setup: `
create type mood as enum ('a');
create type size as enum ('a');
create table old_t (id int primary key, m mood, s size);`,
			yaml: item + `
  table t:
    renamedFrom: old_t
    columns:
      id: {type: integer, primaryKey: true}
      m2: {type: text, renamedFrom: m}
`,
			drops: []string{`alter table "public"."t" drop column "s";`, `drop type "public"."mood", "public"."size";`},
		},
		{
			name: "range type and its subtype",
			setup: `
create type mood as enum ('a', 'b');
create type moods as range (subtype = mood);
create table basket (id int primary key, m mood, r moods);`,
			drops: []string{`drop table "public"."basket";`, `drop type "public"."mood", "public"."moods";`},
		},
		{
			name: "published column",
			setup: `
create table basket (id int primary key, n int);
create publication pgytest_prune_keep for table basket (id);`,
			drops: []string{`drop table "public"."basket";`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := freshDatabase(t, admin, "pgytest_prune_keep")
			if _, err := db.Exec(ctx, "create table item (id bigint primary key);"+tc.setup); err != nil {
				t.Fatal(err)
			}
			y := tc.yaml
			if y == "" {
				y = item
			}
			prune := diff.Options{Unsafe: true, Prune: true}
			plan := planExtensionsLive(t, db, y, prune)
			if got, want := strings.Join(plan.Drops, "\n"), strings.Join(tc.drops, "\n"); got != want {
				t.Errorf("drops:\n%s\nwant:\n%s", got, want)
			}
			messages := []string{}
			for _, w := range plan.Warnings {
				if w.Kind == "dependents" {
					messages = append(messages, w.Message)
				}
			}
			if len(messages) != len(tc.warnings) {
				t.Errorf("want %d dependents warnings, got:\n%s", len(tc.warnings), strings.Join(messages, "\n"))
			}
			for i, want := range tc.warnings {
				if i < len(messages) && !strings.HasPrefix(messages[i], want) {
					t.Errorf("warning %d: want %q..., got %q", i, want, messages[i])
				}
			}
			applyPlan(t, db, plan)
			if sql := diff.Render(planExtensionsLive(t, db, y, prune)); sql != "" && !strings.Contains(tc.yaml, "replace: true") {
				t.Errorf("a second diff must be empty, got:\n%s", sql)
			}
		})
	}
}

// TestIntegrationSplitPruneDropsWhatEarlierStepsRelease splits a plan whose
// first step changes the only user of a type that the last step prunes.
func TestIntegrationSplitPruneDropsWhatEarlierStepsRelease(t *testing.T) {
	pool := freshDatabase(t, connect(t), "pgytest_prune_keep")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		create type mood as enum ('a');
		create type size as enum ('a');
		create table a (id int primary key, m mood, s size);
		create table b (id int primary key);
		create schema other;
		create table other.t (s size);`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var paths []string
	for name, y := range map[string]string{
		"a.yml": "schema public:\n  table a:\n    columns:\n      id: {type: integer, primaryKey: true}\n      m: {type: text, nullable: true}\n",
		"b.yml": "schema public:\n  table b:\n    columns:\n      id: {type: integer, primaryKey: true}\n",
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(y), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	slices.Sort(paths)
	full, err := schema.LoadAndMerge(paths)
	if err != nil {
		t.Fatal(err)
	}
	opts := diff.Options{Unsafe: true, Prune: true}
	live, err := diff.Introspect(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := diff.IntrospectExtensions(ctx, pool, live, full, opts); err != nil {
		t.Fatal(err)
	}
	groups, err := group.Split(paths, group.ModeFile)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := group.Plan(live, paths, groups, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("want 2 steps, got:\n%s", group.Render(steps))
	}
	if got, want := strings.Join(steps[1].Plan.Drops, "\n"), `drop type "public"."mood";`; got != want {
		t.Errorf("drops of the last step:\n%s\nwant:\n%s", got, want)
	}
	if w := steps[1].Plan.Warnings; len(w) != 1 || !strings.HasPrefix(w[0].Message, "type public.size is not declared but still in use (column s of table other.t)") {
		t.Errorf("want one warning for the type another schema uses, got %+v", w)
	}
	for _, s := range steps {
		applyPlan(t, pool, s.Plan)
	}
}

// TestIntegrationPruneKeepsServerOfUsedForeignTable keeps the server of an
// undeclared foreign table that a function outside the YAML uses.
func TestIntegrationPruneKeepsServerOfUsedForeignTable(t *testing.T) {
	pool := freshDatabase(t, connect(t), "pgytest_prune_keep")
	if _, err := pool.Exec(context.Background(), `
		create table item (id int primary key);
		create foreign data wrapper fdw;
		create server used foreign data wrapper fdw;
		create server unused foreign data wrapper fdw;
		create foreign table f_used (id int) server used;
		create foreign table f_unused (id int) server unused;
		create schema other;
		create function other.f(f_used) returns int language sql as 'select 1';`); err != nil {
		t.Fatal(err)
	}
	const y = `
servers: []
schema public:
  table item:
    columns:
      id: {type: integer, primaryKey: true}
`
	plan := planExtensionsLive(t, pool, y, diff.Options{Unsafe: true, Prune: true})
	if got, want := strings.Join(plan.Drops, "\n"), "drop foreign table \"public\".\"f_unused\";\ndrop server \"unused\";"; got != want {
		t.Errorf("drops:\n%s\nwant:\n%s", got, want)
	}
	if msgs := warningMessages(plan); !strings.Contains(msgs, "foreign table public.f_used is not declared but still in use (function other.f(f_used))") || !strings.Contains(msgs, "server used is not in the servers block but still has foreign tables this plan keeps (public.f_used)") {
		t.Errorf("want warnings for the foreign table and its server, got:\n%s", msgs)
	}
	applyPlan(t, pool, plan)
}
