package diff

import (
	"slices"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/schema"
)

func routineDependentsFixture(dependents ...ExtensionDependent) (*Live, *schema.Database) {
	live := recreatedRoutineLive("a integer", "")
	live.FunctionDefs[normalizeFunctionSignature("app.f(a integer)")].Dependents = dependents
	lt := newLiveTable()
	lt.Columns["id"] = &LiveColumn{Type: "integer"}
	lt.Policies["read"] = &LivePolicy{Using: "app.f(id) > 0"}
	live.Tables["app.t"] = lt
	d := recreatedRoutineYAML("(a int)", "()", "bigint")
	d.Tables = map[string]*schema.Table{"app.t": {Name: "t", Columns: map[string]*schema.Column{"id": {Type: "integer"}}}}
	return live, d
}

func TestRecreatedRoutineDropsDeclaredPolicyFirst(t *testing.T) {
	policy := ExtensionDependent{Description: "policy read on table app.t", kind: "policy", relation: "app.t", name: "read"}
	live, d := routineDependentsFixture(policy)
	d.Tables["app.t"].Policies = []*schema.Policy{{Name: "read", Using: "true"}}
	plan := Plan(live, d, true)
	drop := slices.Index(plan.Creates, `drop policy "read" on "app"."t";`)
	fn := slices.Index(plan.Creates, `drop function "app"."f"(a int);`)
	if drop < 0 || fn < drop {
		t.Errorf("the policy goes before the function, got:\n%s", Render(plan))
	}
	if n := strings.Count(Render(plan), "policy \"read\""); n != 2 {
		t.Errorf("the policy is dropped and created once, got:\n%s", Render(plan))
	}
	if live.Tables["app.t"].Policies["read"] == nil {
		t.Error("the caller's snapshot changed")
	}
	if safe := Plan(live, d, false); strings.Contains(Render(safe), "drop function") {
		t.Errorf("without --unsafe the function stays, got:\n%s", Render(safe))
	}
}

func TestRecreatedRoutineNamesUndeclaredDependents(t *testing.T) {
	policy := ExtensionDependent{Description: "policy read on table app.t", kind: "policy", relation: "app.t", name: "read"}
	operator := ExtensionDependent{Description: "operator app.#(integer,integer)", kind: "operator", object: "app.#"}
	live, d := routineDependentsFixture(policy, operator)
	plan := Plan(live, d, true)
	if strings.Contains(Render(plan), "drop policy") {
		t.Errorf("an undeclared policy stays, got:\n%s", Render(plan))
	}
	var got []string
	for _, w := range plan.Warnings {
		if w.Kind == "dependents" {
			got = append(got, w.Message)
		}
	}
	if len(got) != 2 || !strings.Contains(got[0], "function app.f(a int)") || !strings.Contains(got[0], "policy read on table app.t uses it and isn't declared") || !strings.Contains(got[1], "operator app.#(integer,integer) uses it, which pgy can't drop and recreate") {
		t.Errorf("want a warning for the policy and one for the operator, got %q", got)
	}
}

func TestWithoutDropped(t *testing.T) {
	drops := []string{`drop policy "p" on "a"."t";`, `drop function "a"."f"(x numeric(1,2)), "a"."g"();`, `drop view "a"."v";`}
	got := withoutDropped(drops, map[string]bool{`drop function "a"."f"(x numeric(1,2))`: true})
	want := []string{drops[0], `drop function "a"."g"();`, drops[2]}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := withoutDropped(got, map[string]bool{`drop policy "p" on "a"."t"`: true}); !slices.Equal(got, want[1:]) {
		t.Errorf("got %q, want %q", got, want[1:])
	}
}
