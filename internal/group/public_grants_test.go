package group

import (
	"reflect"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/schema"
)

const publicGrantsTables = `
schema app:
  table one:
    columns:
      id: {type: int}
`

// planPublic plans paths one group per file under mode.
func planPublic(t *testing.T, live *diff.Live, paths []string, mode diff.PublicGrants) []Step {
	t.Helper()
	groups, err := Split(paths, ModeFile)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := Plan(live, paths, groups, diff.Options{PublicGrants: mode})
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func publicWarnings(steps []Step) int {
	n := 0
	for _, s := range steps {
		for _, w := range s.Plan.Warnings {
			if w.Kind == "public_revoke" {
				n++
			}
		}
	}
	return n
}

func TestPlanRevokesPublicOfNewObjectsOnce(t *testing.T) {
	_, p := writeSchemas(t, map[string]string{
		"base.yml": `
schema app:
  function f():
    returns: int
    language: sql
    grants: {app_user: [execute]}
    body: select 1
  procedure p():
    language: sql
    grants: {app_user: [execute]}
    body: select 1
  aggregate total(int):
    sfunc: int4pl
    stype: int
    grants: {app_user: [execute]}
  type mood:
    type: enum
    labels: [ok]
    grants: {app_user: [usage]}
  domain positive:
    type: int
    grants: {app_user: [usage]}
languages:
  plpgsql:
    grants: {app_user: [usage]}
`,
		"one.yml":   publicGrantsTables,
		"two.yml":   strings.ReplaceAll(publicGrantsTables, "one", "two"),
		"three.yml": "schema app: {}\n",
	})
	steps := planPublic(t, nil, p("base.yml", "one.yml", "three.yml", "two.yml"), diff.PublicAuthoritative)
	if got := stepNames(steps); !reflect.DeepEqual(got, []string{"base", "one", "two"}) {
		t.Errorf("a file without changes gets no migration, got %v:\n%s", got, Render(steps))
	}
	sql := Render(steps)
	for _, target := range []string{
		`execute on function "app"."f"()`, `execute on procedure "app"."p"()`, `execute on function "app"."total"(int)`,
		`usage on type "app"."mood"`, `usage on domain "app"."positive"`, `usage on language "plpgsql"`,
	} {
		if got := strings.Count(sql, "revoke "+target+" from public;"); got != 1 {
			t.Errorf("expected one revoke of %s, got %d:\n%s", target, got, sql)
		}
	}
	if got := publicWarnings(steps); got != 6 {
		t.Errorf("expected one warning for each of the 6 revokes, got %d", got)
	}
}

func TestPlanRevokesLivePublicPrivilegesOnce(t *testing.T) {
	const base = `
schema app:
  grants: {app_user: [usage]}
  table t:
    grants: {app_user: [select]%s}
    columns:
      id: {type: int}
      a: {type: int, grants: {app_user: [update]}}
  view v:
    query: select 1 as x
    grants: {app_user: [select]}
  sequence s:
    grants: {app_user: [usage]}
  function f():
    returns: int
    language: sql
    grants: {app_user: [execute]}
    body: select 1
`
	live := func(t *testing.T) *diff.Live {
		dir, _ := writeSchemas(t, map[string]string{"live.yml": strings.Replace(base, "%s", "", 1)})
		d, err := schema.LoadAndMerge([]string{dir + "/live.yml"})
		if err != nil {
			t.Fatal(err)
		}
		l := diff.Simulate(nil, d)
		l.SchemaGrants["app"]["public"] = map[string]bool{"usage": true}
		for _, rel := range []string{"app.t", "app.v"} {
			l.TableGrants[rel]["public"] = map[string]bool{"select": true, "insert": true}
		}
		l.TableGrants["app.s"]["public"] = map[string]bool{"usage": true}
		l.ColumnGrants["app.t"]["a"]["public"] = map[string]bool{"update": true}
		return l
	}
	for _, c := range []struct {
		name, public string
		mode         diff.PublicGrants
		want         []string
	}{
		{"by kind", "", diff.PublicByKind, []string{
			`usage on schema "app"`, `insert, select on table "app"."t"`, `update ("a") on table "app"."t"`, `insert, select on table "app"."v"`, `usage on sequence "app"."s"`,
		}},
		{"authoritative", "", diff.PublicAuthoritative, []string{
			`usage on schema "app"`, `insert, select on table "app"."t"`, `update ("a") on table "app"."t"`, `insert, select on table "app"."v"`, `usage on sequence "app"."s"`, `execute on function "app"."f"()`,
		}},
		{"explicit", ", public: [select]", diff.PublicExplicit, []string{`insert on table "app"."t"`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, p := writeSchemas(t, map[string]string{
				"base.yml": strings.Replace(base, "%s", c.public, 1),
				"one.yml":  publicGrantsTables,
				"two.yml":  strings.ReplaceAll(publicGrantsTables, "one", "two"),
			})
			steps := planPublic(t, live(t), p("base.yml", "one.yml", "two.yml"), c.mode)
			sql := Render(steps)
			for _, target := range c.want {
				if got := strings.Count(sql, "revoke "+target+" from public;"); got != 1 {
					t.Errorf("expected one revoke of %s, got %d:\n%s", target, got, sql)
				}
			}
			if got := strings.Count(sql, " from public;"); got != len(c.want) {
				t.Errorf("expected %d revokes from public, got %d:\n%s", len(c.want), got, sql)
			}
		})
	}
}

func TestPlanGrantsPublicAgainInLaterGroup(t *testing.T) {
	_, p := writeSchemas(t, map[string]string{
		"a.yml": "schema app:\n  table t:\n    primaryKey: [id]\n    grants: {app_user: [select]}\n    columns:\n      id: {type: int}\n",
		"b.yml": "schema app:\n  table t:\n    grants: {public: [select]}\n",
	})
	d, err := schema.LoadAndMerge(p("a.yml"))
	if err != nil {
		t.Fatal(err)
	}
	live := diff.Simulate(nil, d)
	live.TableGrants["app.t"]["public"] = map[string]bool{"select": true}
	steps := planPublic(t, live, p("a.yml", "b.yml"), diff.PublicByKind)
	sql := Render(steps)
	revoke, grant := strings.Index(sql, `revoke select on table "app"."t" from public;`), strings.Index(sql, `grant select on table "app"."t" to public;`)
	if revoke >= 0 && grant < revoke {
		t.Errorf("PUBLIC loses a privilege that b.yml declares:\n%s", sql)
	}
}
