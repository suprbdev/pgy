package diff

import (
	"reflect"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/schema"
)

func itemWithLiveColour() (*Live, *schema.Database) {
	live := emptyLive()
	lt := newLiveTable()
	lt.HasPK = true
	lt.Columns["id"] = &LiveColumn{Type: "text"}
	lt.Columns["colour"] = &LiveColumn{Type: "text"}
	lt.Constraints["item_pkey"], lt.ConstraintDefs["item_pkey"] = true, "PRIMARY KEY (id)"
	lt.Constraints["short"], lt.ConstraintDefs["short"] = true, "CHECK ((length(id) < 5))"
	live.Tables["public.item"] = lt
	live.TableData = map[string]*LiveTableData{"public.item": {Missing: []int{0}}}
	return live, &schema.Database{Tables: map[string]*schema.Table{"public.item": {
		Name:       "item",
		Columns:    map[string]*schema.Column{"id": {Type: "text"}},
		PrimaryKey: []string{"id"},
		Data:       &schema.TableData{Rows: []map[string]any{{"id": "table"}}},
	}}}
}

func TestDataRowsComeAfterWhatRejectsThem(t *testing.T) {
	live, desired := itemWithLiveColour()
	p := PlanWith(live, desired, Options{Unsafe: true, Prune: true})
	want := `alter table "public"."item" drop constraint "short";
alter table "public"."item" alter column "colour" drop not null;
insert into "public"."item" ("id") values ('table');
alter table "public"."item" drop column "colour";
`
	if got := Render(p); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if early := []string{`alter table "public"."item" drop constraint "short";`}; !reflect.DeepEqual(p.EarlyDrops, early) {
		t.Errorf("EarlyDrops = %q, want %q", p.EarlyDrops, early)
	}
}

func TestDataRowsComeAfterWhatGoesWithADroppedColumn(t *testing.T) {
	live, desired := itemWithLiveColour()
	lt := live.Tables["public.item"]
	lt.Columns["colour"].Nullable = true
	lt.Constraints["coloured"], lt.ConstraintDefs["coloured"] = true, "CHECK ((colour IS NOT NULL))"
	lt.ConstraintColumns["coloured"], lt.ConstraintColumns["short"] = []string{"colour"}, []string{"id"}
	want := `alter table "public"."item" drop constraint "coloured";
insert into "public"."item" ("id") values ('table');
alter table "public"."item" drop column "colour";
`
	if got := Render(PlanWith(live, desired, Options{Unsafe: true})); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	want = `insert into "public"."item" ("id") values ('table');
`
	if got := Render(PlanWith(live, desired, Options{})); got != want {
		t.Errorf("without --unsafe, got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenamesFollowTheColumnsOfConstraintsAndIndexes(t *testing.T) {
	live, desired := itemWithLiveColour()
	lt := live.Tables["public.item"]
	lt.Constraints["coloured"], lt.ConstraintDefs["coloured"] = true, "CHECK ((colour IS NOT NULL))"
	lt.ConstraintColumns["coloured"] = []string{"colour"}
	lt.Indexes["item_colour"], lt.IndexDefs["item_colour"] = true, &LiveIndex{Unique: true, Method: "btree", Keys: []string{"colour"}, Columns: []string{"colour"}}
	dt := desired.Tables["public.item"]
	dt.Columns["shade"] = &schema.Column{Type: "text", RenamedFrom: "colour"}
	dt.Constraints = []*schema.Constraint{{Name: "shaded", RenamedFrom: "coloured", Type: "check", Expression: "shade is not null"}}
	renamed := AfterRenames(live, desired).Tables["public.item"]
	want := []string{"shade"}
	if got := renamed.ConstraintColumns["shaded"]; !reflect.DeepEqual(got, want) {
		t.Errorf("ConstraintColumns = %v, want %v for shaded", renamed.ConstraintColumns, want)
	}
	if got := renamed.IndexDefs["item_colour"].Columns; !reflect.DeepEqual(got, want) {
		t.Errorf("index columns = %q, want %q", got, want)
	}
	if got := lt.ConstraintColumns["coloured"]; !reflect.DeepEqual(got, []string{"colour"}) {
		t.Errorf("the live table was changed: %q", got)
	}
}

func TestDropsStayLastWithoutDataWrites(t *testing.T) {
	live, desired := itemWithLiveColour()
	live.TableData["public.item"].Missing = nil
	p := PlanWith(live, desired, Options{Unsafe: true, Prune: true})
	want := []string{`alter table "public"."item" drop constraint "short";`, `alter table "public"."item" drop column "colour";`}
	if !reflect.DeepEqual(p.Drops, want) || len(p.Alters)+len(p.EarlyDrops) > 0 {
		t.Errorf("want only the drops %q, got:\n%s", want, Render(p))
	}
}

func TestDataInsertWarnsAboutUndeclaredNotNullColumn(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(*Live)
		opts   Options
		warns  bool
	}{
		{"kept", func(*Live) {}, Options{}, true},
		{"dropped", func(*Live) {}, Options{Unsafe: true}, false},
		{"nullable", func(l *Live) { l.Tables["public.item"].Columns["colour"].Nullable = true }, Options{}, false},
		{"default", func(l *Live) { l.Tables["public.item"].Columns["colour"].Default = "'red'::text" }, Options{}, false},
		{"no insert", func(l *Live) { l.TableData["public.item"].Missing = nil }, Options{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			live, desired := itemWithLiveColour()
			c.change(live)
			p := PlanWith(live, desired, c.opts)
			warned := false
			for _, w := range p.Warnings {
				warned = warned || strings.Contains(w.Message, "column colour is NOT NULL without a default and is not declared")
			}
			if warned != c.warns {
				t.Errorf("warned = %v, want %v: %v", warned, c.warns, p.Warnings)
			}
		})
	}
}
