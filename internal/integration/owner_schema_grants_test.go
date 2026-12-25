package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/group"
	"github.com/suprbdev/pgy/internal/schema"
)

// ownerDatabase creates a database that app, a role that is not a superuser
// and is a member of definer and other, owns, runs setup in it as a superuser
// and returns a pool connected as app.
func ownerDatabase(t *testing.T, name, app, definer, other, setup string) *pgxpool.Pool {
	t.Helper()
	admin := connect(t)
	ctx := context.Background()
	dropBeforeAndAfter(t, admin, fmt.Sprintf("drop role if exists %s, %s, %s", app, definer, other))
	for _, stmt := range []string{
		"create role " + definer,
		"create role " + other,
		"create role " + app + " login createrole password 'pgy'",
		"grant " + definer + ", " + other + " to " + app,
	} {
		if _, err := admin.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	db := freshDatabase(t, admin, name)
	if _, err := db.Exec(ctx, fmt.Sprintf("alter database %s owner to %s; %s", name, app, setup)); err != nil {
		t.Fatal(err)
	}
	cfg := db.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = app, "pgy"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestIntegrationOwnerNeedsCreateOnSchema gives objects to roles as a role
// that is not a superuser, so PostgreSQL checks that the new owner has CREATE
// on the schema while ALTER ... OWNER TO runs.
func TestIntegrationOwnerNeedsCreateOnSchema(t *testing.T) {
	const app, definer, other = "pgytest_own_app", "pgytest_own_definer", "pgytest_own_other"
	const function = "  function %s():\n    returns: %s\n    language: sql\n    body: select null::%[2]s\n"
	owned := func(name, owner string) string {
		return fmt.Sprintf(function, name, "text") + "    owner: " + owner + "\n"
	}
	grants := func(definerPrivs, otherPrivs string) string {
		return fmt.Sprintf("schema api:\n  grants:\n    %s: [%s]\n    %s: [%s]\n", definer, definerPrivs, other, otherPrivs)
	}
	live := func(sql string) string { return "set role " + app + "; create schema api; " + sql + " reset role;" }
	const liveFunction = "create function api.f() returns text language sql as 'select null::text';"

	cases := []struct {
		name, setup, yaml string
		create            map[string]bool
	}{
		{
			name: "granted",
			yaml: grants("usage, create", "usage") + owned("f", definer) + `
  procedure p():
    language: sql
    body: select 1
    owner: ` + definer + `
  table t:
    owner: ` + definer + `
    columns:
      id: {type: bigint}
  view v:
    owner: ` + definer + `
    query: select 1 as one
  sequence s: {owner: ` + definer + `}
  type mood: {type: enum, labels: [ok], owner: ` + definer + `}
  domain d: {type: text, owner: ` + definer + `}
`,
			create: map[string]bool{definer: true, other: false},
		},
		{
			name:   "schema owner",
			yaml:   "schema api:\n  owner: " + definer + "\n  grants:\n    " + other + ": [usage, create]\n" + owned("f", definer) + owned("g", other),
			create: map[string]bool{definer: true, other: true},
		},
		{
			name:   "revoked",
			setup:  live("grant usage, create on schema api to " + definer + ";"),
			yaml:   grants("usage", "usage, create") + owned("f", definer) + owned("g", other),
			create: map[string]bool{definer: false, other: true},
		},
		{
			name:   "revoked from the owner of a recreated function",
			setup:  live("grant usage, create on schema api to " + definer + "; " + liveFunction + " alter function api.f() owner to " + definer + ";"),
			yaml:   grants("usage", "usage") + fmt.Sprintf(function, "f", "integer"),
			create: map[string]bool{definer: false, other: false},
		},
		{
			name: "revoked with the grants that depend on it",
			setup: live("grant usage on schema api to " + definer + "; grant create on schema api to " + definer + " with grant option; set role " + definer +
				"; grant create on schema api to " + other + ";"),
			yaml:   grants("usage", "usage, create") + owned("f", definer) + owned("g", other),
			create: map[string]bool{definer: false, other: true},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool := ownerDatabase(t, "pgytest_owner_create", app, definer, other, c.setup)
			opts := diff.Options{Unsafe: true}
			applyPlan(t, pool, planExtensionsLive(t, pool, c.yaml, opts))
			if rest := diff.Render(planExtensionsLive(t, pool, c.yaml, opts)); rest != "" {
				t.Errorf("the migration must converge, left:\n%s", rest)
			}
			assertCreateOnSchema(t, pool, c.create)
		})
	}

	splits := []struct {
		name, setup string
		files       []string
		create      map[string]bool
	}{
		{
			name:   "split, granted in a later file",
			files:  []string{"schema api:\n" + owned("f", definer), "schema api:\n" + owned("g", other), grants("usage, create", "usage, create")},
			create: map[string]bool{definer: true, other: true},
		},
		{
			name:   "split, owner of the schema in a later file",
			files:  []string{"schema api:\n" + owned("f", definer), "schema api:\n  owner: " + definer + "\n"},
			create: map[string]bool{definer: true},
		},
		{
			name:   "split, revoked in a later file",
			setup:  live("grant usage, create on schema api to " + definer + ";"),
			files:  []string{"schema api:\n" + owned("f", definer), "schema api:\n" + owned("g", definer), grants("usage", "usage")},
			create: map[string]bool{definer: false, other: false},
		},
		{
			name:   "split, revoked in an earlier file",
			setup:  live("grant usage, create on schema api to " + definer + ";"),
			files:  []string{grants("usage", "usage"), "schema api:\n" + owned("f", definer), "schema api:\n" + owned("g", definer)},
			create: map[string]bool{definer: false, other: false},
		},
	}
	for _, c := range splits {
		t.Run(c.name, func(t *testing.T) {
			pool := ownerDatabase(t, "pgytest_owner_create", app, definer, other, c.setup)
			ctx := context.Background()
			dir := t.TempDir()
			var paths []string
			for i, body := range c.files {
				p := filepath.Join(dir, fmt.Sprintf("f%d.yml", i))
				if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				paths = append(paths, p)
			}
			groups, err := group.Split(paths, group.ModeFile)
			if err != nil {
				t.Fatal(err)
			}
			live, err := diff.Introspect(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			steps, err := group.Plan(live, paths, groups, diff.Options{})
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range steps {
				if stmt, err := applyAsMigrations(ctx, pool, s.Plan); err != nil {
					t.Fatalf("step %s: %s: %v\n%s", s.Name, stmt, err, group.Render(steps))
				}
			}
			full, err := schema.LoadAndMerge(paths)
			if err != nil {
				t.Fatal(err)
			}
			if live, err = diff.Introspect(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if rest := diff.Render(diff.Plan(live, full, false)); strings.TrimSpace(rest) != "" {
				t.Errorf("the split migrations must converge, left:\n%s\nafter:\n%s", rest, group.Render(steps))
			}
			assertCreateOnSchema(t, pool, c.create)
		})
	}
}

func assertCreateOnSchema(t *testing.T, pool *pgxpool.Pool, want map[string]bool) {
	t.Helper()
	for role, create := range want {
		var got bool
		if err := pool.QueryRow(context.Background(), `select has_schema_privilege($1, 'api', 'create')`, role).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != create {
			t.Errorf("%s has CREATE on the schema: %v, want %v", role, got, create)
		}
	}
}
