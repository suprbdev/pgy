package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/diff"
)

// TestIntegrationPruneDropOrder prunes objects of different kinds that use
// each other: every object is dropped after those that use it, the plan
// applies without CASCADE, and a second diff is empty.
func TestIntegrationPruneDropOrder(t *testing.T) {
	admin := connect(t)
	ctx := context.Background()
	const y = `
schema public:
  table item:
    columns:
      id: {type: bigint, primaryKey: true}
`
	for _, tc := range []struct{ name, setup, want string }{
		{"function with row type argument", `
create table basket (id bigint primary key);
create function basket_is_open(b basket) returns boolean language sql stable as 'select b.id > 0';`, `
drop function "public"."basket_is_open"(b basket);
drop table "public"."basket";`},
		{"routines returning the row type", `
create table basket (id bigint primary key);
create function f1() returns setof basket language sql as 'select * from basket';
create function f2() returns basket language sql as 'select * from basket limit 1';
create function f3(b basket[]) returns int language sql as 'select 1';
create function f4() returns table (b basket) language sql as 'select basket from basket';
create procedure p(b basket) language sql as 'select 1';`, `
drop function "public"."f1"(), "public"."f2"(), "public"."f3"(b basket[]), "public"."f4"();
drop procedure "public"."p"(IN b basket);
drop table "public"."basket";`},
		{"views used by functions and using them", `
create table basket (id bigint primary key);
create view v as select id from basket;
create materialized view mv as select id from basket;
create function fv(v) returns boolean language sql as 'select true';
create function fmv(mv) returns boolean language sql as 'select true';
create view w as select fv(v.*) as ok from v;`, `
drop view "public"."w";
drop function "public"."fmv"(mv), "public"."fv"(v);
drop view "public"."v";
drop materialized view "public"."mv";
drop table "public"."basket";`},
		{"tables using functions on other tables", `
create table a (id int primary key);
create function fa(a) returns int language sql immutable as 'select 1';
create table b (id int primary key default fa(null));
create function fb(b) returns int language sql immutable as 'select 1';
create table c (id int primary key check (fb(null) = id), b_id int references b (id));`, `
drop table "public"."c";
drop function "public"."fb"(b);
drop table "public"."b";
drop function "public"."fa"(a);
drop table "public"."a";`},
		{"tables referencing each other stay in one statement", `
create table a (id int primary key, b_id int);
create table b (id int primary key, a_id int references a (id));
alter table a add foreign key (b_id) references b (id);
create function fa(a) returns int language sql as 'select 1';`, `
drop function "public"."fa"(a);
drop table "public"."a", "public"."b";`},
		{"parts of a table using its row type", `
create table basket (id bigint primary key, n int);
create function f(basket) returns boolean language sql immutable as 'select true';
create function tg() returns trigger language plpgsql as 'begin return new; end';
create policy p on basket using (f(basket));
alter table basket add constraint c check (f(basket));
create trigger t before insert on basket for each row when (f(new)) execute function tg();
create rule r as on delete to basket where f(old) do instead nothing;
create index i on basket (id) where f(null::basket);
create statistics st on (f(null::basket)), id from basket;
alter table basket alter column n set default f(null)::int;`, `
alter table "public"."basket" alter column "n" drop default;
alter table "public"."basket" drop constraint "c";
drop index "public"."i";
drop policy "p" on "public"."basket";
drop rule "r" on "public"."basket";
drop statistics "public"."st";
drop trigger "t" on "public"."basket";
drop function "public"."f"(basket), "public"."tg"();
drop table "public"."basket";`},
		{"partitions", `
create table ev (id int, at date not null) partition by range (at);
create table ev1 partition of ev for values from ('2024-01-01') to ('2025-01-01');
create function fe(ev) returns boolean language sql immutable as 'select true';
create function f1(ev1) returns boolean language sql immutable as 'select true';
create policy p on ev1 using (f1(ev1));
alter table ev add constraint c check (fe(null));
create index i on ev (at) where fe(null::ev);`, `
alter table "public"."ev" drop constraint "c";
drop index "public"."i";
drop function "public"."fe"(ev);
drop policy "p" on "public"."ev1";
drop function "public"."f1"(ev1);
drop table "public"."ev";`},
		{"generated column and exclusion constraint", `
create table a (id int primary key);
create table b (id int primary key, d int);
create function fa(a) returns int4range language sql immutable as $$ select '[1,2)'::int4range $$;
create function fb(b) returns int language sql immutable as 'select 1';
alter table a add column g int generated always as (fb(null)) stored;
alter table a add constraint ex exclude using gist (fa(null::a) with &&);
alter table b alter column d set default lower(fa(null));`, `
alter table "public"."b" alter column "d" drop default;
alter table "public"."a" drop constraint "ex";
drop function "public"."fa"(a);
drop table "public"."a";
drop function "public"."fb"(b);
drop table "public"."b";`},
		{"SQL-standard bodies", `
create table t (id serial primary key, k int);
create sequence s;
create function f() returns bigint language sql begin atomic select max(id) from t; end;
create function g() returns bigint language sql begin atomic select nextval('t_id_seq') + nextval('s'); end;
alter table t alter column k set default f();`, `
drop function "public"."g"();
drop sequence "public"."s";
alter table "public"."t" alter column "k" drop default;
drop function "public"."f"();
drop table "public"."t";`},
		{"domains and types", `
create function positive(int) returns boolean language sql immutable as 'select $1 > 0';
create domain pos as int check (positive(value));
create type comp as (a pos, b int);
create table t (id int primary key, c comp);
create type tcomp as (t t);
create function ft(tcomp) returns int language sql as 'select 1';`, `
drop function "public"."ft"(tcomp);
drop type "public"."tcomp";
drop table "public"."t";
drop type "public"."comp";
drop domain "public"."pos";
drop function "public"."positive"(integer);`},
		{"aggregates", `
create table t (id int primary key);
create function sf(int, t) returns int language sql immutable as 'select 1';
create aggregate ag(t) (sfunc = sf, stype = int, initcond = '0');
create function f() returns int language sql begin atomic select ag(t.*) from t; end;`, `
drop function "public"."f"();
drop aggregate "public"."ag"(t);
drop function "public"."sf"(integer, t);
drop table "public"."t";`},
		{"text search configuration of a generated column", `
create text search configuration cfg (copy = simple);
create table t (id int primary key, b text, v tsvector generated always as (to_tsvector('cfg'::regconfig, b)) stored);`, `
drop table "public"."t";
drop text search configuration "public"."cfg";`},
		{"column of a kept table", `
create table gone (id int primary key);
create function f(gone) returns int language sql immutable as 'select 1';
alter table item add column x int default f(null);
create view v as select id, x from item;
create function fv(v) returns int language sql immutable as 'select 1';`, `
drop function "public"."fv"(v);
drop view "public"."v";
alter table "public"."item" drop column "x";
drop function "public"."f"(gone);
drop table "public"."gone";`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := freshDatabase(t, admin, "pgytest_prune_order")
			if _, err := db.Exec(ctx, "create table item (id bigint primary key);"+tc.setup); err != nil {
				t.Fatal(err)
			}
			prune := diff.Options{Unsafe: true, Prune: true}
			plan := planExtensionsLive(t, db, y, prune)
			if got, want := strings.Join(plan.Drops, "\n"), strings.TrimSpace(tc.want); got != want {
				t.Errorf("drops:\n%s\nwant:\n%s", got, want)
			}
			applyPlan(t, db, plan)
			if sql := diff.Render(planExtensionsLive(t, db, y, prune)); sql != "" {
				t.Errorf("a second diff must be empty, got:\n%s", sql)
			}
		})
	}
}
