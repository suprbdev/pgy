package diff

import (
	"slices"
	"testing"

	"github.com/suprbdev/pgy/internal/schema"
)

func TestOwnersBetweenSchemaGrantsAndRevokes(t *testing.T) {
	live := emptyLive()
	live.CurrentUser = "app"
	live.Schemas = map[string]bool{"api": true, "aux": true}
	live.SchemaGrants = map[string]map[string]map[string]bool{"api": {"old": {"create": true}}}
	d := &schema.Database{
		SchemaOwners: map[string]string{"api": "boss"},
		SchemaGrants: map[string]map[string][]string{"api": {"definer": {"create"}}, "aux": {"definer": {"usage"}}},
		Functions: map[string]*schema.Function{
			"api.f()": {Schema: "api", Name: "f", ArgsSig: "()", Returns: "int", Language: "sql", Body: "select 1", Owner: "definer", Grants: map[string][]string{"reader": {"execute"}}},
		},
	}
	want := []string{
		`alter schema "api" owner to "boss";`,
		`grant create on schema "api" to "definer";`,
		`alter function "api"."f"() owner to "definer";`,
		`revoke create on schema "api" from "old";`,
		`grant usage on schema "aux" to "definer";`,
		`grant execute on function "api"."f"() to "reader";`,
	}
	if got := Plan(live, d, false).Alters; !slices.Equal(got, want) {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
}

func TestOrderGrantsAroundRestoredOwners(t *testing.T) {
	const (
		grant   = `grant create on schema "a.b" to "x";`
		revoke  = `revoke create on schema "a.b" from "y";`
		cascade = `revoke create on schema "a.b" from "y" cascade;`
		table   = `revoke select on table "a.b"."t" from "y";`
		owner   = `alter function "a.b"."f"(text) owner to "x";`
	)
	for _, c := range []struct {
		name              string
		revoke            string
		owners, restores  []string
		first, then, last []string
	}{
		{"no owner changes", revoke, nil, nil, nil, []string{revoke, table, grant}, nil},
		{"owner", revoke, []string{owner}, nil, []string{grant}, []string{revoke, table}, nil},
		{"owner and cascade", cascade, []string{owner}, nil, []string{grant}, []string{cascade, table, grant}, nil},
		{"restored owner", revoke, nil, []string{owner}, nil, []string{table, grant}, []string{revoke}},
		{"restored owner and cascade", cascade, nil, []string{owner}, nil, []string{table, grant}, []string{cascade, grant}},
		{"both and cascade", cascade, []string{owner}, []string{owner}, []string{grant}, []string{table}, []string{cascade, grant}},
	} {
		chunks := []grantChunk{{schema: "a.b", revokes: []string{c.revoke}, grants: []string{grant}}, {revokes: []string{table}}}
		first, then, last := orderGrants(chunks, c.owners, c.restores)
		if !slices.Equal(first, c.first) || !slices.Equal(then, c.then) || !slices.Equal(last, c.last) {
			t.Errorf("%s: got %q, %q, %q", c.name, first, then, last)
		}
	}
}
