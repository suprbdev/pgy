package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const verifyYAML = `
schema shop:
  table item:
    columns:
      id: {type: bigint, identity: always}
      name: {type: text}
    primaryKey: [id]
    indexes:
      item_name_idx: {columns: [name], concurrently: true}
`

const verifyCreate = `create schema shop;
create table shop.item (id bigint generated always as identity primary key, name text not null);
`

const verifyIndex = "-- pgy:no-transaction\ncreate index concurrently item_name_idx on shop.item (name);\n"

// verifyProject writes a project with the schema file yaml and the given
// migrations, clears the environment pgy reads and returns the directory.
func verifyProject(t *testing.T, yaml string, migrations map[string]string) string {
	t.Helper()
	for _, k := range []string{"PGY_SCHEMA_ROOT", "PGY_SCHEMAS", "PGY_CONFIG", "PGY_DSN", "PGY_SCRATCH_DSN", "PGY_MIGRATIONS_DIR", "PGY_MIGRATIONS_TABLE", "PGY_JSON", "PGY_QUIET", "PGY_STRICT", "PGY_SINGLE_TRANSACTION"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{"schema.yml": yaml})
	writeFiles(t, filepath.Join(dir, "migrations"), migrations)
	return dir
}

func verifyExitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var code *exitCodeError
	if !errors.As(err, &code) {
		t.Fatalf("unexpected error: %v", err)
	}
	return code.code
}

func scratchPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("PGY_TEST_DSN")
	if dsn == "" {
		t.Skip("PGY_TEST_DSN not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, dsn
}

func scratchDatabases(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `select count(*) from pg_database where starts_with(datname, $1)`, scratchPrefix).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestVerifyErrorsWithoutDatabase(t *testing.T) {
	const unreachable = "postgres://pgy@127.0.0.1:1/scratch?connect_timeout=1"
	for name, c := range map[string]struct {
		yaml       string
		migrations map[string]string
		args       []string
		want       string
	}{
		"no scratch DSN":    {verifyYAML, nil, nil, "--scratch-dsn or PGY_SCRATCH_DSN is required"},
		"edited migration":  {verifyYAML, map[string]string{"0001_a.sql": "-- checksum 00ff\n\nselect 1;\n"}, []string{"--scratch-dsn", unreachable}, "checksum mismatch"},
		"duplicate version": {verifyYAML, map[string]string{"0001_a.sql": "select 1;\n", "0001_b.sql": "select 2;\n"}, []string{"--scratch-dsn", unreachable}, "share version 1"},
		"invalid schema":    {"schema shop:\n  table item:\n    columnz: {}\n", nil, []string{"--scratch-dsn", unreachable}, "exit 1"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := verifyProject(t, c.yaml, c.migrations)
			if _, err := runRoot(t, dir, append([]string{"verify"}, c.args...)...); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("want an error with %q, got %v", c.want, err)
			}
		})
	}
}

func TestVerifyScratchDSNPrecedence(t *testing.T) {
	dir := verifyProject(t, verifyYAML, nil)
	writeFiles(t, dir, map[string]string{".pgy.yml": "scratch_dsn: postgres://pgy@127.0.0.1:1/from_config?connect_timeout=1\n"})
	run := func(want string, args ...string) {
		t.Helper()
		if _, err := runRoot(t, dir, append([]string{"verify"}, args...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an attempt to connect to %s, got %v", want, err)
		}
	}
	run("from_config")
	t.Setenv("PGY_SCRATCH_DSN", "postgres://pgy@127.0.0.1:1/from_env?connect_timeout=1")
	run("from_env")
	run("from_flag", "--scratch-dsn", "postgres://pgy@127.0.0.1:1/from_flag?connect_timeout=1")
}

func TestVerifyComparesMigrationsWithYAML(t *testing.T) {
	pool, dsn := scratchPool(t)
	before := scratchDatabases(t, pool)
	clean := map[string]string{"0001_create.sql": verifyCreate, "0002_index.sql": verifyIndex}
	with := func(name, sql string) map[string]string {
		out := map[string]string{name: sql}
		for k, v := range clean {
			if _, ok := out[k]; !ok {
				out[k] = v
			}
		}
		return out
	}
	for name, c := range map[string]struct {
		migrations map[string]string
		args       []string
		code       int
		want       string
	}{
		"clean":                   {clean, nil, 0, ""},
		"no migrations":           {nil, nil, 2, `create table if not exists "shop"."item"`},
		"missing migration":       {map[string]string{"0001_create.sql": verifyCreate}, nil, 2, "item_name_idx"},
		"extra column":            {with("0003_extra.sql", "alter table shop.item add column note text;\n"), nil, 2, `drop column`},
		"extra table":             {with("0003_extra.sql", "create table shop.leftover (id int);\n"), nil, 2, `"leftover"`},
		"extra table, no prune":   {with("0003_extra.sql", "create table shop.leftover (id int);\n"), []string{"--no-prune"}, 0, ""},
		"different type":          {with("0001_create.sql", strings.Replace(verifyCreate, "name text", "name varchar(20)", 1)), nil, 2, "type text"},
		"custom migrations table": {clean, []string{"--migrations-table", "shop.applied"}, 1, "already exists"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := verifyProject(t, verifyYAML, c.migrations)
			out, err := runRoot(t, dir, append([]string{"verify", "--quiet", "--scratch-dsn", dsn}, c.args...)...)
			if c.code == 1 {
				if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "0001_create.sql") {
					t.Errorf("want a failure of 0001_create.sql with %q, got %v", c.want, err)
				}
				return
			}
			if code := verifyExitCode(t, err); code != c.code || !strings.Contains(out, c.want) || c.code == 0 && out != "" {
				t.Errorf("exit code %d, want %d with %q on stdout, got:\n%s", code, c.code, c.want, out)
			}
		})
	}
	if after := scratchDatabases(t, pool); after != before {
		t.Errorf("%d scratch databases before, %d after", before, after)
	}
}

// TestVerifyIgnoresReplace checks that replace: true, with which every diff
// emits the object again, is no difference, while a view whose query differs
// from the migrations' is one.
func TestVerifyIgnoresReplace(t *testing.T) {
	_, dsn := scratchPool(t)
	const yaml = `
schema shop:
  table item:
    columns:
      id: {type: bigint}
    rules:
      item_no_delete: {event: delete, instead: true, do: nothing, replace: true}
  view big:
    query: select id from shop.item where id > 10
    replace: true
  function twice(x int):
    returns: int
    language: sql
    body: return x * 2
    replace: true
  procedure noop():
    language: sql
    body: begin atomic select 1; end
    replace: true
`
	const migration = `create schema shop;
create table shop.item (id bigint not null);
create rule item_no_delete as on delete to shop.item do instead nothing;
create view shop.big as select id from shop.item where id > 10;
create function shop.twice(x int) returns int language sql return x * 2;
create procedure shop.noop() language sql begin atomic select 1; end;
`
	for _, c := range []struct {
		sql, want string
		code      int
	}{
		{migration, "", 0},
		{strings.Replace(migration, "id > 10", "id > 11", 1), "id > 10", 2},
	} {
		dir := verifyProject(t, yaml, map[string]string{"0001_create.sql": c.sql})
		out, err := runRoot(t, dir, "verify", "--quiet", "--scratch-dsn", dsn)
		if code := verifyExitCode(t, err); code != c.code || !strings.Contains(out, c.want) || c.code == 0 && out != "" {
			t.Errorf("exit code %d, want %d with %q on stdout, got:\n%s", code, c.code, c.want, out)
		}
	}
}

func TestVerifyJSON(t *testing.T) {
	_, dsn := scratchPool(t)
	dir := verifyProject(t, verifyYAML, map[string]string{"0001_create.sql": verifyCreate})
	out, err := runRoot(t, dir, "verify", "--json", "--quiet", "--scratch-dsn", dsn)
	if code := verifyExitCode(t, err); code != 2 {
		t.Errorf("exit code %d, want 2", code)
	}
	var got struct {
		Clean      bool
		Migrations int
		SQL        string
		Warnings   []any
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got.Clean || got.Migrations != 1 || !strings.Contains(got.SQL, "item_name_idx") || got.Warnings == nil {
		t.Errorf("unexpected output:\n%s", out)
	}
}

func TestVerifyInPlace(t *testing.T) {
	pool, dsn := scratchPool(t)
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		t.Skip("PGY_TEST_DSN is not a URL")
	}
	ctx := context.Background()
	const name = "pgytest_cli_verify"
	drop := func() error {
		_, err := pool.Exec(context.Background(), `drop database if exists `+name+` with (force)`)
		return err
	}
	_ = drop()
	t.Cleanup(func() {
		if err := drop(); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	if _, err := pool.Exec(ctx, `create database `+name); err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	target, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if _, err := target.Exec(ctx, `create extension hstore; create extension pg_stat_statements`); err != nil {
		t.Fatal(err)
	}
	dir := verifyProject(t, verifyYAML, map[string]string{"0001_create.sql": verifyCreate, "0002_index.sql": verifyIndex})
	run := func() error {
		_, err := runRoot(t, dir, "verify", "--quiet", "--in-place", "--scratch-dsn", u.String())
		return err
	}
	for _, obj := range [][2]string{
		{"table public.t (id int)", "relation public.t"},
		{"function public.f() returns int language sql as 'select 1'", "routine public.f"},
		{"type public.e as enum ('a')", "type public.e"},
		{"schema s", "schema s"},
	} {
		if _, err := target.Exec(ctx, "create "+obj[0]); err != nil {
			t.Fatal(err)
		}
		if err := run(); err == nil || !strings.Contains(err.Error(), name+" holds "+obj[1]) {
			t.Errorf("a database with %s must be refused, got %v", obj[1], err)
		}
		if _, err := target.Exec(ctx, "drop "+map[string]string{"relation": "table", "routine": "function", "type": "type", "schema": "schema"}[strings.Fields(obj[1])[0]]+" "+strings.Fields(obj[1])[1]); err != nil {
			t.Fatal(err)
		}
	}
	if code := verifyExitCode(t, run()); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	var applied int
	if err := target.QueryRow(ctx, `select count(*) from pgy.migrations`).Scan(&applied); err != nil || applied != 2 {
		t.Errorf("%d migrations recorded in the database, want 2 (%v)", applied, err)
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "needs an empty database") {
		t.Errorf("a second run in place must be refused, got %v", err)
	}
}

// TestVerifyDropsDatabaseWhenCancelled cancels verify while a migration
// runs, as an interrupt does.
func TestVerifyDropsDatabaseWhenCancelled(t *testing.T) {
	pool, dsn := scratchPool(t)
	dir := verifyProject(t, verifyYAML, map[string]string{"0001_sleep.sql": "select pg_sleep(60);\n"})
	before := scratchDatabases(t, pool)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &GlobalConfig{SchemaRoot: dir, Schemas: []string{"schema.yml"}, MigrationsDir: filepath.Join(dir, "migrations"), ScratchDSN: dsn, Quiet: true}
	c := cmdVerify()
	c.SetArgs([]string{})
	c.SilenceUsage, c.SilenceErrors = true, true
	done := make(chan error, 1)
	go func() { done <- c.ExecuteContext(context.WithValue(ctx, ctxKey{}, cfg)) }()
	for running := false; !running; {
		select {
		case err := <-done:
			t.Fatalf("verify ended before the migration ran: %v", err)
		default:
		}
		if err := pool.QueryRow(ctx, `select exists (select from pg_stat_activity where starts_with(datname, $1) and query like 'select pg_sleep(60)%')`, scratchPrefix).Scan(&running); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("want context.Canceled, got %v", err)
	}
	if after := scratchDatabases(t, pool); after != before {
		t.Errorf("%d scratch databases before, %d after", before, after)
	}
}
