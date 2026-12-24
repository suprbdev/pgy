package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	prune := diff.Options{Unsafe: true, Prune: true}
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
			[]string{item, other}, diff.Options{Unsafe: true}},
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
		{"partitioned", `
			create table item (id text primary key, size int not null, colour text not null) partition by list (id);
			create table item_chair partition of item for values in ('chair');
			create table item_rest partition of item (constraint small check (size < 2)) default;
			insert into item values ('chair', 1, 'red')`,
			[]string{strings.Replace(item, "    data:", "    partitionBy: {type: list, columns: [id]}\n    data:", 1) +
				"  table item_chair:\n    partitionOf: item\n    forValues: {in: [chair]}\n" +
				"  table item_rest:\n    partitionOf: item\n    default: true\n", other}, prune},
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
