package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/db"
	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/group"
	"github.com/suprbdev/pgy/internal/schema"
)

func TestIntegrationDataRowsRejectedByWhatThePlanDrops(t *testing.T) {
	const item = `schema public:
  table item:
    columns:
      id: {type: text, primaryKey: true}
      size: {type: int}
    data:
      rows:
        - {id: chair, size: 1}
        - {id: table, size: 2}
`
	const other = "schema public:\n  table other:\n    columns:\n      id: {type: int, primaryKey: true}\n"
	partitioned := strings.Replace(item, "    data:", "    partitionBy: {type: list, columns: [id]}\n    data:", 1) +
		"  table item_chair:\n    partitionOf: item\n    forValues: {in: [chair]}\n" +
		"  table item_rest:\n    partitionOf: item\n    default: true\n"
	prune, noPrune := diff.Options{Unsafe: true, Prune: true}, diff.Options{Unsafe: true}
	for _, c := range []struct {
		name, live string
		files      []string
		opts       diff.Options
	}{
		{"not null", `
			create table item (id text primary key, size int not null, colour text not null);
			insert into item values ('chair', 1, 'red')`,
			[]string{item, other}, prune},
		{"not null without prune", `
			create table item (id text primary key, size int not null, colour text not null);
			insert into item values ('chair', 1, 'red')`,
			[]string{item, other}, noPrune},
		{"column a pruned view uses", `
			create table item (id text primary key, size int not null, colour text not null);
			insert into item values ('chair', 1, 'red');
			create view colours as select colour from item`,
			[]string{item, other}, prune},
		{"primary key column", `
			create table item (id text, size int not null, colour text, primary key (id, colour));
			insert into item values ('chair', 1, 'red')`,
			[]string{item, other}, prune},
		{"check", `
			create table item (id text primary key, size int not null, constraint small check (size < 2));
			insert into item values ('chair', 1)`,
			[]string{item, other}, prune},
		{"check an update violates", `
			create table item (id text primary key, size int not null, constraint big check (size > 2));
			insert into item values ('chair', 3), ('table', 4)`,
			[]string{item, other}, prune},
		{"check on the dropped column", `
			create table item (id text primary key, size int not null, colour text, constraint coloured check (colour is not null));
			insert into item values ('chair', 1, 'red')`,
			[]string{item, other}, prune},
		{"unique constraint", `
			create table item (id text primary key, size int not null, shape int not null default 1 unique);
			insert into item (id, size) values ('chair', 1)`,
			[]string{item, other}, prune},
		{"unique index", `
			create table item (id text primary key, size int not null);
			create unique index item_one on item ((size > 0));
			insert into item values ('chair', 1)`,
			[]string{item, other}, prune},
		{"foreign key", `
			create table other (id int primary key);
			create table item (id text primary key, size int not null constraint item_size references other (id));
			insert into other values (1);
			insert into item values ('chair', 1)`,
			[]string{item, other}, prune},
		{"foreign key to a unique column an update changes", `
			create table item (id text primary key, size int not null constraint item_size unique);
			create table other (id int primary key constraint other_size references item (size));
			insert into item values ('chair', 3);
			insert into other values (3)`,
			[]string{item, other}, prune},
		{"foreign key to another table", `
			create table old (id int primary key);
			create table item (id text primary key, size int not null constraint item_size references old (id));
			insert into old values (1);
			insert into item values ('chair', 1)`,
			[]string{strings.Replace(item, "    data:", "    foreignKeys:\n      item_size: {columns: [size], references: {table: other, columns: [id]}}\n    data:", 1),
				other + "    data:\n      rows: [{id: 1}, {id: 2}]\n"}, prune},
		{"check on the dropped column without prune", `
			create table item (id text primary key, size int not null, colour text, constraint coloured check (colour is not null));
			insert into item values ('chair', 1, 'red')`,
			[]string{item, other}, noPrune},
		{"check on a quoted column and one that stays", `
			create table item (id text primary key, size int not null, "Old Colour" text, constraint coloured check ("Old Colour" is not null and size > 0));
			insert into item values ('chair', 1, 'red')`,
			[]string{item, other}, noPrune},
		{"changed check that no longer uses the dropped column", `
			create table item (id text primary key, size int not null, colour text, constraint coloured check (colour is not null));
			insert into item values ('chair', 1, 'red')`,
			[]string{strings.Replace(item, "    data:", "    constraints:\n      coloured: {type: check, expression: size > 0}\n    data:", 1), other}, noPrune},
		{"unique constraint with a dropped column", `
			create table item (id text primary key, size int not null, colour text, constraint coloured unique nulls not distinct (colour));
			insert into item values ('chair', 1, null)`,
			[]string{item, other}, noPrune},
		{"unique constraint that includes a dropped column", `
			create table item (id text primary key, size int, colour text, constraint coloured unique nulls not distinct (size) include (colour));
			insert into item values ('chair', 2, 'red')`,
			[]string{item, other}, noPrune},
		{"unique index on a dropped column", `
			create table item (id text primary key, size int not null, colour text default 'Red');
			create unique index item_colour on item ((lower(colour)));
			insert into item values ('chair', 1)`,
			[]string{item, other}, noPrune},
		{"exclusion constraint on a dropped column", `
			create table item (id text primary key, size int not null, colour text default 'red', constraint coloured exclude (colour with =));
			insert into item values ('chair', 1)`,
			[]string{item, other}, noPrune},
		{"foreign key with a dropped column", `
			create table other (id int primary key, colour text, unique (id, colour));
			create table item (id text primary key, size int, colour text, constraint coloured foreign key (size, colour) references other (id, colour) match full);
			insert into other values (1, 'red');
			insert into item values ('chair', 1, 'red')`,
			[]string{item, strings.Replace(other, "id: {type: int, primaryKey: true}", "id: {type: int, primaryKey: true}\n      colour: {type: text}", 1)}, noPrune},
		{"foreign key from a dropped column to a row an update changes", `
			create table item (id text primary key, size int not null constraint item_size unique);
			create table other (id int primary key, item_size int constraint other_size references item (size));
			insert into item values ('chair', 3);
			insert into other values (1, 3)`,
			[]string{item, other}, noPrune},
		{"replica identity on a dropped column", `
			create table item (id text primary key, size int not null, colour text not null constraint coloured unique);
			alter table item replica identity using index coloured;
			create publication items for table item;
			insert into item values ('chair', 3, 'red'), ('table', 2, 'blue')`,
			[]string{item, other}, noPrune},
		{"partition's check on a dropped column", `
			create table item (id text primary key, size int not null, colour text) partition by list (id);
			create table item_chair partition of item for values in ('chair');
			create table item_rest partition of item (constraint coloured check (colour is not null)) default;
			insert into item values ('chair', 1, 'red')`,
			[]string{partitioned, other}, noPrune},
		{"partitioned table's check on a dropped column", `
			create table item (id text primary key, size int not null, colour text, constraint coloured check (colour is not null)) partition by list (id);
			create table item_chair partition of item for values in ('chair');
			create table item_rest partition of item default;
			insert into item values ('chair', 1, 'red')`,
			[]string{partitioned, other}, noPrune},
		{"partitioned", `
			create table item (id text primary key, size int not null, colour text not null) partition by list (id);
			create table item_chair partition of item for values in ('chair');
			create table item_rest partition of item (constraint small check (size < 2)) default;
			insert into item values ('chair', 1, 'red')`,
			[]string{partitioned, other}, prune},
	} {
		for _, split := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/split=%v", c.name, split), func(t *testing.T) {
				ctx := context.Background()
				pool := freshDatabase(t, connect(t), "pgytest_data_drops")
				if _, err := pool.Exec(ctx, c.live); err != nil {
					t.Fatal(err)
				}
				dir, paths := t.TempDir(), []string{}
				for i, content := range c.files {
					p := filepath.Join(dir, fmt.Sprintf("f%d.yml", i))
					if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
					paths = append(paths, p)
				}
				full, err := schema.LoadAndMerge(paths)
				if err != nil {
					t.Fatal(err)
				}
				steps := func() []group.Step {
					live, err := diff.Introspect(ctx, pool)
					if err != nil {
						t.Fatal(err)
					}
					if err := diff.IntrospectExtensions(ctx, pool, live, full, c.opts); err != nil {
						t.Fatal(err)
					}
					if err := diff.IntrospectDataWith(ctx, pool, live, full, c.opts); err != nil {
						t.Fatal(err)
					}
					if !split {
						return []group.Step{{Plan: diff.PlanWith(live, full, c.opts)}}
					}
					groups, err := group.Split(paths, group.ModeFile)
					if err != nil {
						t.Fatal(err)
					}
					out, err := group.Plan(live, paths, groups, c.opts)
					if err != nil {
						t.Fatal(err)
					}
					return out
				}
				apply := func() string {
					sql := ""
					for _, s := range steps() {
						for _, w := range s.Plan.Warnings {
							if strings.Contains(w.Message, "inserts data rows") {
								t.Errorf("unexpected warning: %s", w.Message)
							}
						}
						stmts := diff.Render(s.Plan)
						sql += stmts + diff.RenderConcurrent(s.Plan)
						if err := db.ApplyInTx(ctx, pool, stmts); err != nil {
							t.Fatalf("%v\n%s", err, stmts)
						}
						for _, stmt := range s.Plan.Concurrent {
							if _, err := pool.Exec(ctx, stmt); err != nil {
								t.Fatalf("%s: %v", stmt, err)
							}
						}
					}
					return sql
				}
				first := apply()
				var rows string
				if err := pool.QueryRow(ctx, `select string_agg(id || size, ',' order by id) from item`).Scan(&rows); err != nil || rows != "chair1,table2" {
					t.Errorf("rows: %s (%v)\n%s", rows, err, first)
				}
				if c.name == "primary key column" {
					apply()
				}
				if rest := apply(); rest != "" {
					t.Errorf("the plan must converge, left:\n%s\nafter:\n%s", rest, first)
				}
			})
		}
	}
}

func TestIntegrationDataRowsKeepWhatNoDroppedColumnTakesAlong(t *testing.T) {
	const files = `schema public:
  table item:
    columns:
      id: {type: text, primaryKey: true}
      size: {type: int}
    data:
      rows: [{id: chair, size: 1}, {id: table, size: 2}]
  table old:
    columns:
      id: {type: text, nullable: true}
  table own:
    inherits: [old]
    columns:
      size: {type: int}
    data:
      key: [size]
      rows: [{size: 1}, {size: 2}]
  table loose:
    inherits: []
    columns:
      size: {type: int, primaryKey: true}
    data:
      rows: [{size: 1}, {size: 2}]
  table parted:
    partitionBy: {type: list, columns: [id]}
    columns:
      id: {type: text}
      size: {type: int}
  table others:
    partitionBy: {type: list, columns: [id]}
    columns:
      id: {type: text}
      size: {type: int}
      colour: {type: text, nullable: true}
  table moved:
    partitionOf: others
    forValues: {in: [a]}
    data:
      key: [size]
      rows: [{id: a, size: 1}, {id: a, size: 2}]
`
	ctx := context.Background()
	pool := freshDatabase(t, connect(t), "pgytest_data_drops")
	if _, err := pool.Exec(ctx, `
		create table item (id text primary key, size int, colour text,
			constraint named check (id <> 'colour'),
			constraint whole check (item is distinct from null),
			constraint sized unique (size),
			constraint coloured check (colour is null or size > 0));
		create unique index item_upper on item ((upper(id)));
		insert into item values ('chair', 1, 'red');
		create table old (id text, colour text);
		create table own (size int unique, colour text, constraint own_coloured check (colour is null)) inherits (old);
		insert into own (id, size) values ('a', 1);
		create table loose (size int primary key, constraint loose_coloured check (colour is null)) inherits (old);
		create table parted (id text, size int, colour text) partition by list (id);
		create table others (id text, size int, colour text) partition by list (id);
		create table moved partition of parted (size unique, constraint moved_coloured check (colour is null)) for values in ('a')`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "schema.yml")
	if err := os.WriteFile(path, []byte(files), 0o644); err != nil {
		t.Fatal(err)
	}
	full, err := schema.LoadAndMerge([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	opts := diff.Options{Unsafe: true}
	live, err := diff.Introspect(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := diff.IntrospectDataWith(ctx, pool, live, full, opts); err != nil {
		t.Fatal(err)
	}
	p := diff.PlanWith(live, full, opts)
	stmts := diff.Render(p)
	for _, want := range []string{
		`alter table "public"."loose" no inherit "public"."old";`,
		`alter table "public"."parted" detach partition "public"."moved";`,
		`alter table "public"."old" drop column "colour";`,
		`alter table "public"."parted" drop column "colour";`,
	} {
		if !strings.Contains(stmts, want) {
			t.Errorf("missing %s in:\n%s", want, stmts)
		}
	}
	if want := []string{`alter table "public"."item" drop constraint "coloured";`}; !slices.Equal(p.EarlyDrops, want) {
		t.Errorf("EarlyDrops = %q, want %q\n%s", p.EarlyDrops, want, stmts)
	}
	if err := db.ApplyInTx(ctx, pool, stmts); err != nil {
		t.Fatalf("%v\n%s", err, stmts)
	}
	var kept string
	if err := pool.QueryRow(ctx, `select string_agg(conname, ',' order by conname) from pg_constraint where conname in ('loose_coloured', 'moved_coloured', 'named', 'own_coloured', 'sized', 'whole')`).Scan(&kept); err != nil || kept != "loose_coloured,moved_coloured,named,own_coloured,sized,whole" {
		t.Errorf("kept: %s (%v)", kept, err)
	}
}
