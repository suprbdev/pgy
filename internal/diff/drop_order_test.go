package diff

import (
	"strings"
	"testing"
)

func usedBy(kind string, names ...string) ExtensionDependent {
	return newExtensionDependent(dependentAddress{kind: kind, names: names}, kind+" "+strings.Join(names, "."))
}

func functionDependent(name, args string) ExtensionDependent {
	return newExtensionDependent(dependentAddress{kind: "function", names: []string{"app", name}, args: args}, "function "+name)
}

func TestOrderDrops(t *testing.T) {
	const f = `drop function "app"."f"(a, b text)`
	for _, tc := range []struct {
		name        string
		dependents  map[string][]ExtensionDependent
		functionF   []ExtensionDependent
		drops, want []string
	}{
		{
			name:  "nothing in the way",
			drops: []string{`drop policy "p" on "app"."keep";`, `drop table "app"."a", "app"."b";`, f + `;`},
			want:  []string{`drop policy "p" on "app"."keep";`, `drop table "app"."a", "app"."b";`, f + `;`},
		},
		{
			name:       "a statement moves back as a whole",
			dependents: map[string][]ExtensionDependent{`drop table "app"."a"`: {functionDependent("f", "a, b text")}},
			drops:      []string{`drop table "app"."a", "app"."b";`, `delete from "app"."keep" where "id" = '1, "2"';`, f + `, "app"."g"();`, `drop type "app"."t";`},
			want:       []string{`delete from "app"."keep" where "id" = '1, "2"';`, f + `, "app"."g"();`, `drop table "app"."a", "app"."b";`, `drop type "app"."t";`},
		},
		{
			name:       "a statement is split when its objects cannot go together",
			dependents: map[string][]ExtensionDependent{`drop table "app"."a"`: {functionDependent("f", "a, b text")}},
			functionF:  []ExtensionDependent{usedBy("default value", "app", "b", "x")},
			drops:      []string{`drop table "app"."a", "app"."b", "app"."c";`, f + `;`},
			want:       []string{`drop table "app"."b", "app"."c";`, f + `;`, `drop table "app"."a";`},
		},
		{
			name:       "a circle is opened by dropping a part",
			dependents: map[string][]ExtensionDependent{`drop table "app"."a"`: {functionDependent("f", "a, b text")}},
			functionF:  []ExtensionDependent{usedBy("policy", "app", "a", "p"), usedBy("policy", "app", "a", "p")},
			drops:      []string{`drop table "app"."a";`, f + `;`},
			want:       []string{`drop policy "p" on "app"."a";`, f + `;`, `drop table "app"."a";`},
		},
		{
			name: "a circle without such a part keeps its order",
			dependents: map[string][]ExtensionDependent{
				`drop table "app"."a"`: {functionDependent("f", "a, b text")},
			},
			functionF: []ExtensionDependent{usedBy("table column", "app", "a", "x")},
			drops:     []string{`drop table "app"."a";`, f + `;`},
			want:      []string{`drop table "app"."a";`, f + `;`},
		},
		{
			name:       "what the plan does not drop is not waited for",
			dependents: map[string][]ExtensionDependent{`drop table "app"."a"`: {functionDependent("other", "a")}},
			drops:      []string{`drop table "app"."a";`, f + `;`},
			want:       []string{`drop table "app"."a";`, f + `;`},
		},
		{
			name:       "a partition's row type",
			dependents: map[string][]ExtensionDependent{`drop table "app"."part"`: {functionDependent("f", "a, b text")}},
			drops:      []string{`drop table "app"."parted";`, f + `;`},
			want:       []string{f + `;`, `drop table "app"."parted";`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := emptyLive()
			live.Partitions = map[string][]string{"app.parted": {"app.part"}}
			live.FunctionDefs["app.f(a, text)"] = &LiveFunction{Kind: "f", Signature: "app.f(a, b text)", Dependents: tc.functionF}
			if got := orderDrops(live, tc.drops); strings.Join(got, "\n") != strings.Join(tc.drops, "\n") {
				t.Errorf("without DropDependents the order stays, got:\n%s", strings.Join(got, "\n"))
			}
			live.DropDependents = tc.dependents
			if live.DropDependents == nil {
				live.DropDependents = map[string][]ExtensionDependent{}
			}
			if got := orderDrops(live, tc.drops); strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestPruneDropsColumnAfterTheViewWaitingForAFunction(t *testing.T) {
	live, desired := pruneLive(), pruneDesired()
	live.Tables["app.keep"].Columns["legacy"] = &LiveColumn{Type: "text"}
	live.ColumnDependents = map[string][]ColumnDependent{"app.keep.legacy": {{Kind: "view", Name: "app.v_gone", Table: "app.v_gone"}}}
	live.DropDependents = map[string][]ExtensionDependent{`drop view "app"."v_gone"`: {functionDependent("f_gone", "a integer, b text")}}
	drops := strings.Join(PlanWith(live, desired, Options{Unsafe: true, Prune: true}).Drops, "\n")
	last := -1
	for _, stmt := range []string{`drop function "app"."f_gone"(a integer, b text);`, `drop view "app"."v_gone";`, `alter table "app"."keep" drop column "legacy";`} {
		at := strings.Index(drops, stmt)
		if at <= last {
			t.Fatalf("%s is missing or out of order:\n%s", stmt, drops)
		}
		last = at
	}
}
