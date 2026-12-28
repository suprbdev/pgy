package group

import (
	"slices"
	"testing"

	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/schema"
)

func TestOrderJoinsFilesOfARecreation(t *testing.T) {
	_, paths := writeSchemas(t, map[string]string{
		"a.yml": "schema public:\n  table item:\n    columns:\n      id: {type: int}\n",
		"b.yml": "schema public:\n  table other:\n    columns:\n      id: {type: int}\n",
		"c.yml": "schema public:\n  function f():\n    returns: int\n    language: sql\n    body: select 1\n",
	})
	names := paths("a.yml", "b.yml", "c.yml")
	groups, err := Split(names, ModeFile)
	if err != nil {
		t.Fatal(err)
	}
	files, dbs := map[string]*schema.Database{}, []*schema.Database{}
	for _, p := range names {
		d, err := schema.Load(p)
		if err != nil {
			t.Fatal(err)
		}
		files[p] = d
		dbs = append(dbs, d)
	}
	full := schema.Merge(dbs)
	var fn string
	for k := range full.Functions {
		fn = k
	}
	order := func(rc ...diff.Recreation) [][]string {
		var out [][]string
		for _, g := range order(groups, files, newIndex(full), rc, nil) {
			out = append(out, g.Files)
		}
		return out
	}
	f, item := diff.DeclaredObject{Kind: "function", Key: fn}, diff.DeclaredObject{Kind: "table", Key: "public.item"}
	if got := order(); len(got) != 3 {
		t.Errorf("without a recreation each file is a group, got %v", got)
	}
	if got := order(diff.Recreation{Objects: []diff.DeclaredObject{f, item}}); len(got) != 2 || !slices.ContainsFunc(got, func(g []string) bool { return slices.Equal(g, paths("a.yml", "c.yml")) }) {
		t.Errorf("the function and the table that uses it share a group, got %v", got)
	}
	if got := order(diff.Recreation{Objects: []diff.DeclaredObject{f}, Pruned: true}); len(got) != 3 || !slices.Equal(got[2], paths("c.yml")) {
		t.Errorf("a function that needs a pruned object gone comes last, got %v", got)
	}
}
