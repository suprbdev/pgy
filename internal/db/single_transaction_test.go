package db

import (
	"errors"
	"strings"
	"testing"
)

func TestSingleTransactionCheckRefusesStatements(t *testing.T) {
	for _, stmt := range []string{
		"vacuum analyze t",
		"VACUUM",
		"create index concurrently i on t (a)",
		"CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS i ON t (a)",
		"drop index concurrently if exists i",
		"reindex index concurrently i",
		"reindex (verbose) table concurrently t",
		"reindex (concurrently) index i",
		"reindex schema app",
		"reindex database app",
		"create database app",
		"drop database if exists app",
		"create tablespace ts location '/x'",
		"drop tablespace ts",
		"alter database app set tablespace ts",
		"alter system set work_mem = '64MB'",
		"alter table p detach partition p1 concurrently",
		"cluster",
		"discard all",
		"create subscription s connection 'host=x' publication p",
		"alter subscription s refresh publication",
		"alter subscription s set publication p",
		"begin",
		"start transaction",
		"commit",
		"end",
		"rollback",
		"abort",
		"prepare transaction 'x'",
		"-- note\n/* block */ commit",
	} {
		err := CheckSingleTransaction([]Migration{{Name: "0001_a.sql", SQL: "create table t (a int);\n" + stmt + ";\n"}}, false)
		if err == nil || !strings.Contains(err.Error(), "0001_a.sql") {
			t.Errorf("%q: want a refusal naming the file, got %v", stmt, err)
		}
	}
}

func TestSingleTransactionCheckAllowsStatements(t *testing.T) {
	for _, stmt := range []string{
		"create index i on t (a)",
		"create table concurrently (a int)",
		"reindex index i",
		"reindex table t",
		"analyze t",
		"cluster t using i",
		"alter database app set search_path = app, public",
		"alter table p detach partition p1",
		"create subscription s connection 'host=x' publication p with (create_slot = false, enabled = false)",
		"create subscription s connection 'host=x' publication p with (connect = false)",
		"alter subscription s set publication p with (refresh = false)",
		"alter subscription s disable",
		"savepoint s",
		"rollback to savepoint s",
		"release savepoint s",
		"refresh materialized view concurrently v",
		"do $$ begin perform 1; end $$",
		"create function f() returns void language sql begin atomic select 1; end",
		"comment on table t is 'vacuum; commit'",
		"-- vacuum\nselect 1",
		"alter table t validate constraint c",
	} {
		if err := CheckSingleTransaction([]Migration{{Name: "0001_a.sql", SQL: stmt + ";\n"}}, false); err != nil {
			t.Errorf("%q: unexpected refusal: %v", stmt, err)
		}
	}
}

func TestSingleTransactionCheckRefusesDirectives(t *testing.T) {
	for _, d := range []string{NoTransactionDirective, NewSessionDirective} {
		ms := []Migration{
			{Name: "0001_a.sql", SQL: "create table t (a int);\n"},
			{Name: "0002_b.sql", SQL: "-- checksum x\n" + d + "\nalter table t add column b int;\n"},
		}
		err := CheckSingleTransaction(ms, false)
		if err == nil || !strings.Contains(err.Error(), "0002_b.sql") || !strings.Contains(err.Error(), d) {
			t.Errorf("%s: want a refusal naming 0002_b.sql, got %v", d, err)
		}
	}
}

func TestSingleTransactionCheckIncludesNoTransaction(t *testing.T) {
	check := func(all bool, body string) error {
		return CheckSingleTransaction([]Migration{
			{Name: "0001_a.sql", SQL: "alter type st add value 'c';\nalter table t add constraint c check (a > 0) not valid;\n"},
			{Name: "0002_a_concurrent.sql", SQL: "-- checksum x\n\n" + body},
		}, all)
	}
	validate := "alter table t validate constraint c;\n"
	if err := check(true, NoTransactionDirective+"\n"+validate); err != nil {
		t.Errorf("VALIDATE CONSTRAINT can run in a transaction: %v", err)
	}
	if err := check(false, NoTransactionDirective+"\n"+validate); err == nil || !strings.Contains(err.Error(), "--single-transaction=all") {
		t.Errorf("the refusal must name the opt-in, got %v", err)
	}
	if err := check(true, NewSessionDirective+"\n"+validate); err == nil || !strings.Contains(err.Error(), NewSessionDirective) {
		t.Errorf("a new-session migration must stay refused, got %v", err)
	}
	for stmt, want := range map[string]string{
		"create index concurrently i on t (a)":  "CREATE INDEX CONCURRENTLY",
		"alter table t alter s set default 'c'": "enum value 'c'",
	} {
		for _, all := range []bool{false, true} {
			err := check(all, NoTransactionDirective+"\n"+validate+stmt+";\n")
			if err == nil || !strings.Contains(err.Error(), "0002_a_concurrent.sql") || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), stmt) {
				t.Errorf("all=%v: want a refusal naming %q, got %v", all, stmt, err)
			}
			if err != nil && strings.Contains(err.Error(), "=all") {
				t.Errorf("all=%v: =all would not help: %v", all, err)
			}
		}
	}
}

func TestSingleTransactionCheckEnumValueUsed(t *testing.T) {
	ms := []Migration{
		{Name: "0001_st_enum_values.sql", SQL: `alter type "app"."st" add value if not exists 'c' after 'b';` + "\n"},
		{Name: "0002_st.sql", SQL: "alter table app.t alter column s set default 'c';\n"},
	}
	err := CheckSingleTransaction(ms, false)
	if err == nil || !strings.Contains(err.Error(), "0002_st.sql") || !strings.Contains(err.Error(), "0001_st_enum_values.sql") || !strings.Contains(err.Error(), "'c'") {
		t.Errorf("want a refusal naming both files and the value, got %v", err)
	}
	for _, use := range []string{
		"insert into app.t (s) values ('c')",
		"do $$ begin perform 'c'::app.st; end $$",
		"create function app.f() returns app.st language sql as $$ select 'c'::app.st $$",
	} {
		ms[1].SQL = use + ";\n"
		if err := CheckSingleTransaction(ms, false); err == nil {
			t.Errorf("%q: want a refusal", use)
		}
	}
}

func TestSingleTransactionCheckEnumValueUnused(t *testing.T) {
	for _, later := range []string{
		"alter table app.t alter column s set default 'b'",
		"alter type app.st add value 'd' after 'c'",
		"create function app.f() returns app.st language plpgsql as $$ begin return 'c'; end $$",
		"-- 'c'\nselect 1",
	} {
		ms := []Migration{
			{Name: "0001_a.sql", SQL: "alter type app.st add value 'c';\n"},
			{Name: "0002_b.sql", SQL: later + ";\n"},
		}
		if err := CheckSingleTransaction(ms, false); err != nil {
			t.Errorf("%q: unexpected refusal: %v", later, err)
		}
	}
}

func TestStatementSummary(t *testing.T) {
	if got := StatementSummary("-- checksum abc\n\n/* x */ create   table t\n  (a int)"); got != "create table t (a int)" {
		t.Errorf("got %q", got)
	}
	if got := StatementSummary("select '" + strings.Repeat("x", 100) + "'"); len(got) != 80 || !strings.HasSuffix(got, "...") {
		t.Errorf("long statement not cut to 80 characters: %q", got)
	}
}

func TestStatementErrorUnwraps(t *testing.T) {
	inner := errors.New("boom")
	err := error(&StatementError{Migration: "0002_b.sql", Index: 2, Count: 3, Statement: "-- h\ncreate table t (a int)", Err: inner})
	if !errors.Is(err, inner) {
		t.Error("StatementError does not unwrap to its cause")
	}
	if want := "0002_b.sql: statement 2 of 3 (create table t (a int)): boom"; err.Error() != want {
		t.Errorf("got %q, want %q", err.Error(), want)
	}
}
