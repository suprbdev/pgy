package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/suprbdev/pgy/internal/db"
	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/group"
	"github.com/suprbdev/pgy/internal/schema"
)

func freshDatabase(t *testing.T, admin *pgxpool.Pool, name string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	if _, err := admin.Exec(ctx, fmt.Sprintf("drop database if exists %q", name)); err != nil {
		t.Fatalf("drop database: %v", err)
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf("create database %q", name)); err != nil {
		t.Fatalf("create database: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect %s: %v", name, err)
	}
	t.Cleanup(func() {
		pool.Close()
		admin.Exec(context.Background(), fmt.Sprintf("drop database if exists %q", name)) //nolint
	})
	return pool
}

func existingRoles(t *testing.T, pool *pgxpool.Pool) map[string]bool {
	t.Helper()
	rows, err := pool.Query(context.Background(), "select rolname from pg_roles")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		out[r] = true
	}
	return out
}

func TestIntegrationSplitMatchesSingleMigration(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()

	var paths []string
	for _, pattern := range []string{"modules/*/*.yml", "links/*.yml", "schema.yml"} {
		m, err := filepath.Glob(filepath.Join("..", "..", "examples", pattern))
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, m...)
	}
	full, err := schema.LoadAndMerge(paths)
	if err != nil {
		t.Fatal(err)
	}

	before := existingRoles(t, admin)
	t.Cleanup(func() {
		for name := range full.Roles {
			if !before[name] {
				admin.Exec(context.Background(), fmt.Sprintf("drop role if exists %q", name)) //nolint
			}
		}
	})

	single := freshDatabase(t, admin, "pgytest_split_single")
	live, err := diff.Introspect(ctx, single)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ApplyInTx(ctx, single, diff.Render(diff.Plan(live, full, false))); err != nil {
		t.Fatalf("single migration: %v", err)
	}

	split := freshDatabase(t, admin, "pgytest_split_grouped")
	live, err = diff.Introspect(ctx, split)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := group.Split(paths, group.ModeFile)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := group.Plan(live, paths, groups, diff.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) < 10 {
		t.Fatalf("expected the examples to split into many migrations, got %d", len(steps))
	}
	for _, s := range steps {
		if err := db.ApplyInTx(ctx, split, diff.Render(s.Plan)); err != nil {
			t.Fatalf("step %s: %v\n%s", s.Name, err, diff.Render(s.Plan))
		}
	}

	residual := func(pool *pgxpool.Pool) string {
		l, err := diff.Introspect(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		return diff.Render(diff.Plan(l, full, false))
	}
	if got, want := residual(split), residual(single); got != want {
		t.Fatalf("split build diverges from single migration build\nsplit residual:\n%s\nsingle residual:\n%s", got, want)
	}

	live, err = diff.Introspect(ctx, split)
	if err != nil {
		t.Fatal(err)
	}
	again, err := group.Plan(live, paths, groups, diff.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var regrouped []string
	for _, s := range again {
		regrouped = append(regrouped, s.Plan.Creates...)
		regrouped = append(regrouped, s.Plan.Alters...)
		regrouped = append(regrouped, s.Plan.Drops...)
	}
	l, err := diff.Introspect(ctx, split)
	if err != nil {
		t.Fatal(err)
	}
	p := diff.Plan(l, full, false)
	expected := append(append(append([]string{}, p.Creates...), p.Alters...), p.Drops...)
	sort.Strings(regrouped)
	sort.Strings(expected)
	if strings.Join(regrouped, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("re-planning an up-to-date database should match the single plan\nsplit:\n%s\nsingle:\n%s", group.Render(again), diff.Render(p))
	}
}

func TestIntegrationSplitArgumentDefaultReplacedOnce(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	pool := freshDatabase(t, admin, "pgytest_split_arg_default")
	if _, err := pool.Exec(ctx, `
		create schema app;
		create function app.f(a int default 1) returns int language sql stable as $$select a$$;
		create procedure app.p(a int default 1, b int default 1) language sql as $$select a$$;`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"a.yml": "schema app:\n  function f(a int default 2):\n    returns: int\n    language: sql\n    body: select a\n  procedure p(a int, b int default 2):\n    language: sql\n    body: select a\n",
		"b.yml": "schema app:\n  table b:\n    columns:\n      id: {type: int}\n",
		"c.yml": "schema app:\n  table c:\n    columns:\n      id: {type: int}\n",
	}
	var paths []string
	for _, name := range []string{"a.yml", "b.yml", "c.yml"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(files[name]), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	live, err := diff.Introspect(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := group.Split(paths, group.ModeFile)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := group.Plan(live, paths, groups, diff.Options{Unsafe: true})
	if err != nil {
		t.Fatal(err)
	}
	sql := group.Render(steps)
	for _, s := range steps {
		got := diff.Render(s.Plan)
		if s.Name != "a" && (strings.Contains(got, `"app"."f"`) || strings.Contains(got, `"app"."p"`)) || s.Name == "a" && !strings.Contains(got, `default 2`) {
			t.Errorf("the routines belong in the group of a.yml only, got:\n%s", sql)
		}
	}
	for _, s := range steps {
		if err := db.ApplyInTx(ctx, pool, diff.Render(s.Plan)); err != nil {
			t.Fatalf("step %s: %v\n%s", s.Name, err, diff.Render(s.Plan))
		}
	}
	full, err := schema.LoadAndMerge(paths)
	if err != nil {
		t.Fatal(err)
	}
	if live, err = diff.Introspect(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if rest := diff.Render(diff.Plan(live, full, true)); rest != "" {
		t.Errorf("the split migrations must converge, left:\n%s", rest)
	}
}

func TestIntegrationSplitPruneDropsInDeclaringGroup(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	pool := freshDatabase(t, admin, "pgytest_split_prune")
	if _, err := pool.Exec(ctx, `
		create schema app;
		create table parent (key text primary key);
		create table child (
			id integer primary key,
			parent_key text,
			legacy text,
			constraint parent_key_fk foreign key (parent_key) references parent (key),
			constraint legacy_check check (legacy <> '')
		);
		create index child_parent_key_idx on child (parent_key);
		create function touch() returns trigger language plpgsql as $$begin return new; end$$;
		create trigger touch before update on child for each row execute function touch();
		create policy own on child using (true);
		create policy old on child using (true);
		create table kind (id integer primary key, name text not null);
		insert into kind values (1, 'one'), (2, 'two');
		create table moved (id integer primary key, ref text references parent (key));
		create table other (id integer primary key);
		create table gone (id integer primary key references child (id));`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"a.yml": "schema public:\n  table parent:\n    columns:\n      key: {type: text, primaryKey: true}\n",
		"b.yml": `schema public:
  table child:
    columns:
      id: {type: integer, primaryKey: true}
      parent_key: {type: text, nullable: true}
    policies:
      own: {using: "true"}
    dependsOn: [table parent]
  table kind:
    columns:
      id: {type: integer, primaryKey: true}
      name: {type: text}
    data:
      rows:
        - {id: 1, name: one}
schema app:
  table moved:
    renamedFrom: public.moved
    columns:
      id: {type: integer, primaryKey: true}
      ref: {type: text, nullable: true}
`,
		"c.yml": "schema public:\n  table other:\n    columns:\n      id: {type: integer, primaryKey: true}\n",
	}
	var paths []string
	for _, name := range []string{"a.yml", "b.yml", "c.yml"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(files[name]), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	full, err := schema.LoadAndMerge(paths)
	if err != nil {
		t.Fatal(err)
	}
	opts := diff.Options{Unsafe: true, Prune: true}
	introspect := func() *diff.Live {
		live, err := diff.Introspect(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		if err := diff.IntrospectExtensions(ctx, pool, live, full, opts); err != nil {
			t.Fatal(err)
		}
		if err := diff.IntrospectDataWith(ctx, pool, live, full, opts); err != nil {
			t.Fatal(err)
		}
		return live
	}
	groups, err := group.Split(paths, group.ModeFile)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := group.Plan(introspect(), paths, groups, opts)
	if err != nil {
		t.Fatal(err)
	}
	sql := group.Render(steps)
	in := map[string]string{}
	for _, s := range steps {
		for _, stmt := range append(append(append([]string{}, s.Plan.Creates...), s.Plan.Alters...), s.Plan.Drops...) {
			if prev, ok := in[stmt]; ok {
				t.Fatalf("%s is in both %s and %s:\n%s", stmt, prev, s.Name, sql)
			}
			in[stmt] = s.Name
		}
	}
	for stmt, want := range map[string]string{
		`alter table "public"."child" drop constraint "parent_key_fk";`: "b",
		`alter table "public"."child" drop constraint "legacy_check";`:  "b",
		`drop index "public"."child_parent_key_idx";`:                   "b",
		`drop trigger "touch" on "public"."child";`:                     "b",
		`drop policy "old" on "public"."child";`:                        "b",
		`alter table "public"."child" drop column "legacy";`:            "b",
		`delete from only "public"."kind" where "id" = '2';`:            "b",
		`alter table "public"."moved" set schema "app";`:                "b",
		`drop table "public"."gone";`:                                   "c",
		`drop function "public"."touch"();`:                             "c",
	} {
		if got := in[stmt]; got != want {
			t.Errorf("%s: want it in %s, got %q", stmt, want, got)
		}
	}
	if strings.Contains(sql, `drop table "public"."moved"`) || strings.Contains(sql, `drop table "app"."moved"`) {
		t.Errorf("a moved table must not be dropped")
	}
	if t.Failed() {
		t.Fatalf("plan:\n%s", sql)
	}
	for _, s := range steps {
		for _, w := range s.Plan.Warnings {
			t.Errorf("unexpected warning [%s] %s", s.Name, w.Message)
		}
		if err := db.ApplyInTx(ctx, pool, diff.Render(s.Plan)); err != nil {
			t.Fatalf("step %s: %v\n%s", s.Name, err, diff.Render(s.Plan))
		}
	}
	if rest := diff.Render(diff.PlanWith(introspect(), full, opts)); rest != "" {
		t.Errorf("the split migrations must converge, left:\n%s", rest)
	}
	var rows int
	if err := pool.QueryRow(ctx, "select count(*) from kind").Scan(&rows); err != nil || rows != 1 {
		t.Errorf("kind keeps one row, got %d (%v)", rows, err)
	}
}

func TestIntegrationPruneDataRowsAfterReferencingDrops(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	dir := t.TempDir()
	files := map[string]string{
		"a.yml": "schema public:\n  table source:\n    columns:\n      key: {type: text, primaryKey: true}\n    data:\n      rows:\n        - {key: new}\n",
		"b.yml": "schema public:\n  table keep:\n    columns:\n      id: {type: integer, primaryKey: true}\n      source_key: {type: text, nullable: true}\n",
		"c.yml": "schema public:\n  table other:\n    columns:\n      id: {type: integer, primaryKey: true}\n",
	}
	var paths []string
	for _, name := range []string{"a.yml", "b.yml", "c.yml"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(files[name]), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	full, err := schema.LoadAndMerge(paths)
	if err != nil {
		t.Fatal(err)
	}
	opts := diff.Options{Unsafe: true, Prune: true}
	for _, split := range []bool{true, false} {
		t.Run(fmt.Sprintf("split=%v", split), func(t *testing.T) {
			pool := freshDatabase(t, admin, "pgytest_prune_row_order")
			if _, err := pool.Exec(ctx, `
				create table source (key text primary key);
				insert into source values ('old'), ('new');
				create table other (id integer primary key);
				create table dem (id integer primary key, source_key text references source (key) on delete restrict);
				insert into dem values (1, 'old');
				create table keep (id integer primary key, source_key text, constraint keep_source_fk foreign key (source_key) references source (key) on delete restrict);
				insert into keep values (1, 'old');`); err != nil {
				t.Fatal(err)
			}
			introspect := func() *diff.Live {
				live, err := diff.Introspect(ctx, pool)
				if err != nil {
					t.Fatal(err)
				}
				if err := diff.IntrospectDataWith(ctx, pool, live, full, opts); err != nil {
					t.Fatal(err)
				}
				return live
			}
			steps := []group.Step{{Name: "all", Plan: diff.PlanWith(introspect(), full, opts)}}
			if split {
				groups, err := group.Split(paths, group.ModeFile)
				if err != nil {
					t.Fatal(err)
				}
				if steps, err = group.Plan(introspect(), paths, groups, opts); err != nil {
					t.Fatal(err)
				}
			}
			for _, s := range steps {
				if err := db.ApplyInTx(ctx, pool, diff.Render(s.Plan)); err != nil {
					t.Fatalf("step %s: %v\n%s", s.Name, err, group.Render(steps))
				}
			}
			if rest := diff.Render(diff.PlanWith(introspect(), full, opts)); rest != "" {
				t.Errorf("the migrations must converge, left:\n%s", rest)
			}
			var keys string
			if err := pool.QueryRow(ctx, "select string_agg(key, ',') from source").Scan(&keys); err != nil || keys != "new" {
				t.Errorf("source keeps only the declared row, got %q (%v)", keys, err)
			}
		})
	}
}

func TestIntegrationSplitReplacesPartsUsingLaterFunctionOnce(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	pool := freshDatabase(t, admin, "pgytest_split_replace")
	if _, err := pool.Exec(ctx, `
		create table item (id uuid primary key, legacy integer, constraint chk check (legacy > 0));
		create table note (id uuid primary key, item_id uuid, constraint item_id_fk foreign key (item_id) references item (id));
		create function noop() returns trigger language plpgsql as 'begin return new; end';
		create index idx on item ((legacy + 1));
		create trigger trg before update on item for each row when (new.id is not null) execute function noop();
		alter table item enable row level security;
		create policy read on item for select using (legacy > 0);`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	paths := []string{}
	for _, f := range [][2]string{
		{"item", `
schema public:
  function noop():
    returns: trigger
    language: plpgsql
    body: "begin return new; end"
  table item:
    columns:
      id: {type: uuid, primaryKey: true}
    rowLevelSecurity: true
    policies:
      read: {for: select, using: "public.opens(id)"}
    constraints:
      chk: {type: check, expression: "public.opens(id)"}
    indexes:
      idx: {columns: ["(public.opens(id))"]}
    triggers:
      trg: {timing: before, events: [update], level: row, when: "public.opens(new.id)", procedure: public.noop()}
`},
		{"note", `
schema public:
  table note:
    columns:
      id: {type: uuid, primaryKey: true}
      item_id: {type: uuid, nullable: true}
    foreignKeys:
      item_id_fk: {columns: [item_id], references: {table: item, columns: [id]}}
`},
		{"opens", `
schema public:
  function opens(p_id uuid):
    returns: boolean
    language: sql
    immutable: true
    dependsOn: [table note]
    body: select p_id is not null;
`},
		{"later", `
schema public:
  function first():
    returns: integer
    language: sql
    stable: true
    body: select count(*)::integer from public.note where public.opens(id);
`},
		{"latest", `
schema public:
  function second():
    returns: integer
    language: sql
    stable: true
    body: select public.first();
`},
	} {
		p := filepath.Join(dir, f[0]+".yaml")
		if err := os.WriteFile(p, []byte(f[1]), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	opts := diff.Options{Unsafe: true, Prune: true}
	live, err := diff.Introspect(ctx, pool)
	if err != nil {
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
	sql := group.Render(steps)
	for _, stmt := range []string{`drop policy "read"`, `create policy "read"`, `create trigger "trg"`, `add constraint "chk"`, `"idx" on`, `drop column "legacy"`} {
		if n := strings.Count(sql, stmt); n != 1 {
			t.Errorf("%s: want it once, got %d", stmt, n)
		}
	}
	for _, s := range steps {
		if err := db.ApplyInTx(ctx, pool, diff.Render(s.Plan)); err != nil {
			t.Fatalf("step %s: %v\n%s", s.Name, err, sql)
		}
		for _, stmt := range s.Plan.Concurrent {
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatalf("step %s: %v\n%s", s.Name, err, sql)
			}
		}
	}
	full, err := schema.LoadAndMerge(paths)
	if err != nil {
		t.Fatal(err)
	}
	if live, err = diff.Introspect(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if rest := diff.Render(diff.PlanWith(live, full, opts)); rest != "" {
		t.Errorf("the split migrations must converge, left:\n%s\nplan:\n%s", rest, sql)
	}
}
