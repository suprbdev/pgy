package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
)

// singleTransactionSandbox returns a pool on PGY_TEST_DSN, a migrations
// directory, a runner for pgy migrate with cfg's settings over that
// directory, and the names recorded for versions 9401-9409.
func singleTransactionSandbox(t *testing.T, cfg GlobalConfig) (*pgxpool.Pool, string, func(args ...string) error, func() []string) {
	t.Helper()
	dsn := os.Getenv("PGY_TEST_DSN")
	if dsn == "" {
		t.Skip("PGY_TEST_DSN not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cleanup := func() error {
		_, dropErr := pool.Exec(ctx, `drop table if exists public.pgytest_st_a, public.pgytest_st_b`)
		_, deleteErr := pool.Exec(ctx, `delete from pgy.migrations where version between 9401 and 9409`)
		return errors.Join(dropErr, deleteErr)
	}
	_ = cleanup()
	t.Cleanup(func() {
		if err := cleanup(); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	dir := t.TempDir()
	cfg.DSN, cfg.MigrationsDir, cfg.Quiet = dsn, dir, true
	run := func(args ...string) error {
		c := cmdMigrate()
		c.SetArgs(args)
		c.SilenceUsage, c.SilenceErrors = true, true
		conf := cfg
		return c.ExecuteContext(context.WithValue(ctx, ctxKey{}, &conf))
	}
	recorded := func() []string {
		rows, err := pool.Query(ctx, `select name from pgy.migrations where version between 9401 and 9409 order by version`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := []string{}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return out
	}
	return pool, dir, run, recorded
}

func tableExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(context.Background(), `select to_regclass($1) is not null`, name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestMigrateSingleTransactionFailureAppliesNothing(t *testing.T) {
	pool, dir, run, recorded := singleTransactionSandbox(t, GlobalConfig{})
	writeFiles(t, dir, map[string]string{
		"9401_a.sql": "create table public.pgytest_st_a (id int);\n",
		"9402_b.sql": "create table public.pgytest_st_b (id int);\ninsert into public.pgytest_st_missing values (1);\n",
	})
	err := run("--single-transaction")
	if err == nil {
		t.Fatal("the failing second migration must fail the run")
	}
	for _, want := range []string{"9402_b.sql", "statement 2 of 2", "insert into public.pgytest_st_missing", "no migration was applied"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if got := recorded(); len(got) != 0 {
		t.Errorf("nothing may be recorded, got %v", got)
	}
	if tableExists(t, pool, "public.pgytest_st_a") || tableExists(t, pool, "public.pgytest_st_b") {
		t.Error("the first migration's table must be rolled back")
	}
}

func TestMigrateSingleTransactionSuccessRecordsAll(t *testing.T) {
	pool, dir, run, recorded := singleTransactionSandbox(t, GlobalConfig{})
	writeFiles(t, dir, map[string]string{
		"9401_a.sql": "create table public.pgytest_st_a (id int);\n",
		"9402_b.sql": "create table public.pgytest_st_b as select current_setting('lock_timeout') as lt from public.pgytest_st_a;\n",
	})
	if err := run("--single-transaction", "--lock-timeout", "4s"); err != nil {
		t.Fatal(err)
	}
	if got := recorded(); len(got) != 2 || got[0] != "9401_a.sql" || got[1] != "9402_b.sql" {
		t.Errorf("both migrations must be recorded, got %v", got)
	}
	if !tableExists(t, pool, "public.pgytest_st_b") {
		t.Error("the second migration was not applied")
	}
	if err := run("--single-transaction"); err != nil {
		t.Errorf("nothing pending: %v", err)
	}
}

func TestMigrateSingleTransactionRefusesBeforeStarting(t *testing.T) {
	pool, dir, run, recorded := singleTransactionSandbox(t, GlobalConfig{})
	writeFiles(t, dir, map[string]string{
		"9401_a.sql": "create table public.pgytest_st_a (id int);\n",
		"9402_b.sql": "create index concurrently pgytest_st_a_id on public.pgytest_st_a (id);\n",
	})
	for _, args := range [][]string{{"--single-transaction"}, {"--single-transaction", "--dry-run"}} {
		err := run(args...)
		if err == nil || !strings.Contains(err.Error(), "9402_b.sql") || !strings.Contains(err.Error(), "CREATE INDEX CONCURRENTLY") {
			t.Errorf("%v: want a refusal naming 9402_b.sql, got %v", args, err)
		}
	}
	if got := recorded(); len(got) != 0 || tableExists(t, pool, "public.pgytest_st_a") {
		t.Errorf("a refused run must apply nothing, recorded %v", got)
	}
	if err := run("--single-transaction", "--until", "9401"); err != nil {
		t.Errorf("--until stopping before the refused file: %v", err)
	}
	if got := recorded(); len(got) != 1 {
		t.Errorf("--until 9401: recorded %v", got)
	}
}

func TestMigrateSingleTransactionChecksumsFirst(t *testing.T) {
	pool, dir, run, recorded := singleTransactionSandbox(t, GlobalConfig{})
	writeFiles(t, dir, map[string]string{
		"9401_a.sql": "create table public.pgytest_st_a (id int);\n",
		"9402_b.sql": "-- checksum 0000\n\ncreate table public.pgytest_st_b (id int);\n",
	})
	if err := run("--single-transaction"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), "9402_b.sql") {
		t.Errorf("want a checksum mismatch for 9402_b.sql, got %v", err)
	}
	if got := recorded(); len(got) != 0 || tableExists(t, pool, "public.pgytest_st_a") {
		t.Errorf("a checksum mismatch must apply nothing, recorded %v", got)
	}
}

func TestMigrateSingleTransactionFromConfig(t *testing.T) {
	pool, dir, run, recorded := singleTransactionSandbox(t, GlobalConfig{SingleTransaction: true})
	writeFiles(t, dir, map[string]string{
		"9401_a.sql": "create table public.pgytest_st_a (id int);\n",
		"9402_b.sql": "select this is not sql;\n",
	})
	if err := run(); err == nil || !strings.Contains(err.Error(), "no migration was applied") {
		t.Errorf("the config's single_transaction must apply: %v", err)
	}
	if got := recorded(); len(got) != 0 {
		t.Errorf("recorded %v", got)
	}
	if err := run("--single-transaction=false"); err == nil || !strings.Contains(err.Error(), "9402_b.sql") {
		t.Errorf("want 9402_b.sql to fail, got %v", err)
	}
	if got := recorded(); len(got) != 1 || !tableExists(t, pool, "public.pgytest_st_a") {
		t.Errorf("--single-transaction=false applies each migration on its own: recorded %v", got)
	}
}

func TestConfigMigrateSingleTransaction(t *testing.T) {
	for _, k := range []string{"PGY_SCHEMA_ROOT", "PGY_SCHEMAS", "PGY_CONFIG", "PGY_DSN", "PGY_SINGLE_TRANSACTION"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "pgy.yaml"), "migrate:\n  single_transaction: true\n")
	fc, _, err := loadFileConfig(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if fc.Migrate == nil || fc.Migrate.SingleTransaction == nil || !*fc.Migrate.SingleTransaction {
		t.Fatalf("migrate.single_transaction not parsed: %+v", fc.Migrate)
	}
	resolved := func() bool {
		t.Helper()
		var got bool
		root := &cobra.Command{Use: "pgy", SilenceUsage: true, SilenceErrors: true}
		AttachGlobalFlags(root)
		root.AddCommand(&cobra.Command{Use: "probe", RunE: func(cmd *cobra.Command, args []string) error {
			got = FromContext(cmd.Context()).SingleTransaction
			return nil
		}})
		wd, _ := os.Getwd()
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		defer os.Chdir(wd) //nolint:errcheck
		root.SetArgs([]string{"probe"})
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if !resolved() {
		t.Error("migrate.single_transaction: true must turn the mode on")
	}
	t.Setenv("PGY_SINGLE_TRANSACTION", "0")
	if resolved() {
		t.Error("PGY_SINGLE_TRANSACTION=0 must override the config")
	}
	writeFile(t, filepath.Join(dir, "pgy.yaml"), "dsn: x\n")
	t.Setenv("PGY_SINGLE_TRANSACTION", "1")
	if !resolved() {
		t.Error("PGY_SINGLE_TRANSACTION=1 must turn the mode on")
	}
}
