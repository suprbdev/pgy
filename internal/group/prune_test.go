package group

import (
    "reflect"
    "strings"
    "testing"

    "github.com/suprbdev/pgy/internal/diff"
)

func planPruned(t *testing.T, live *diff.Live, paths []string) []Step {
    t.Helper()
    groups, err := Split(paths, ModeFile)
    if err != nil { t.Fatal(err) }
    steps, err := Plan(live, paths, groups, diff.Options{Unsafe: true, Prune: true})
    if err != nil { t.Fatal(err) }
    assertEmittedOnce(t, steps)
    return steps
}

func stepOf(t *testing.T, steps []Step, stmt string) string {
    t.Helper()
    found := ""
    for _, s := range steps {
        for _, got := range append(append(append([]string{}, s.Plan.Creates...), s.Plan.Alters...), s.Plan.Drops...) {
            if got != stmt { continue }
            if found != "" { t.Fatalf("%s is in both %q and %q", stmt, found, s.Name) }
            found = s.Name
        }
    }
    if found == "" { t.Fatalf("no step has %s:\n%s", stmt, Render(steps)) }
    return found
}

func pkTable(cols map[string]*diff.LiveColumn, pk string) *diff.LiveTable {
    return &diff.LiveTable{
        Columns:        cols,
        Constraints:    map[string]bool{pk: true},
        ConstraintDefs: map[string]string{pk: "PRIMARY KEY (id)"},
        HasPK:          true,
    }
}

const pruneParent = `
schema public:
  table parent:
    columns:
      key: {type: text, primaryKey: true}
`

const pruneChild = `
schema public:
  table child:
    columns:
      id: {type: integer, primaryKey: true}
      parent_key: {type: text, nullable: true}
    dependsOn: [table parent]
`

const pruneOther = `
schema public:
  table other:
    columns:
      id: {type: integer, primaryKey: true}
`

func pruneLive() *diff.Live {
    parent := pkTable(map[string]*diff.LiveColumn{"key": {Type: "text"}}, "parent_pkey")
    parent.ConstraintDefs["parent_pkey"] = "PRIMARY KEY (key)"
    return &diff.Live{Tables: map[string]*diff.LiveTable{
        "public.parent": parent,
        "public.child":  pkTable(map[string]*diff.LiveColumn{"id": {Type: "integer"}, "parent_key": {Type: "text", Nullable: true}}, "child_pkey"),
        "public.other":  pkTable(map[string]*diff.LiveColumn{"id": {Type: "integer"}}, "other_pkey"),
    }}
}

func TestSplitPruneForeignKeyInDeclaringGroup(t *testing.T) {
    _, p := writeSchemas(t, map[string]string{"a.yaml": pruneParent, "b.yaml": pruneChild, "c.yaml": pruneOther})
    live := pruneLive()
    child := live.Tables["public.child"]
    child.Constraints["parent_key_fk"] = true
    child.ConstraintDefs["parent_key_fk"] = "FOREIGN KEY (parent_key) REFERENCES parent(key)"
    steps := planPruned(t, live, p("a.yaml", "b.yaml", "c.yaml"))
    if got := stepOf(t, steps, `alter table "public"."child" drop constraint "parent_key_fk";`); got != "b" {
        t.Fatalf("the foreign key drop belongs to b, the file declaring child, got %q:\n%s", got, Render(steps))
    }
    if !strings.Contains(Render(steps), "-- pgy:group b\n") || strings.Contains(Render(steps), "-- pgy:group c\n") {
        t.Fatalf("only b has changes:\n%s", Render(steps))
    }
}

func TestSplitPruneTablePartsInDeclaringGroup(t *testing.T) {
    child := `
schema public:
  table child:
    columns:
      id: {type: integer, primaryKey: true}
      parent_key: {type: text, nullable: true}
    policies:
      own: {using: "true"}
    dependsOn: [table parent]
`
    _, p := writeSchemas(t, map[string]string{"a.yaml": pruneParent, "b.yaml": child, "c.yaml": pruneOther})
    live := pruneLive()
    lt := live.Tables["public.child"]
    lt.Columns["legacy"] = &diff.LiveColumn{Type: "text", Nullable: true}
    lt.Constraints["legacy_check"] = true
    lt.ConstraintDefs["legacy_check"] = "CHECK ((legacy <> ''::text))"
    lt.Indexes = map[string]bool{"child_parent_key_idx": true}
    lt.IndexDefs = map[string]*diff.LiveIndex{"child_parent_key_idx": {Method: "btree", Keys: []string{"parent_key"}}}
    lt.Triggers = map[string]string{"touch": ""}
    lt.Policies = map[string]*diff.LivePolicy{
        "own": {Cmd: "all", Using: "true"},
        "old": {Cmd: "all", Using: "true"},
    }
    steps := planPruned(t, live, p("a.yaml", "b.yaml", "c.yaml"))
    for _, stmt := range []string{
        `alter table "public"."child" drop column "legacy";`,
        `alter table "public"."child" drop constraint "legacy_check";`,
        `drop index "public"."child_parent_key_idx";`,
        `drop trigger "touch" on "public"."child";`,
        `drop policy "old" on "public"."child";`,
    } {
        if got := stepOf(t, steps, stmt); got != "b" { t.Errorf("%s belongs to b, got %q", stmt, got) }
    }
    if t.Failed() { t.Log(Render(steps)) }
}

func TestSplitPruneUndeclaredTableInLastGroup(t *testing.T) {
    _, p := writeSchemas(t, map[string]string{"a.yaml": pruneParent, "b.yaml": pruneChild, "c.yaml": pruneOther})
    live := pruneLive()
    live.Tables["public.gone"] = pkTable(map[string]*diff.LiveColumn{"id": {Type: "integer"}}, "gone_pkey")
    live.Tables["public.gone"].Constraints["gone_child_fk"] = true
    live.Tables["public.gone"].ConstraintDefs["gone_child_fk"] = "FOREIGN KEY (id) REFERENCES child(id)"
    steps := planPruned(t, live, p("a.yaml", "b.yaml", "c.yaml"))
    if got := stepOf(t, steps, `drop table "public"."gone";`); got != "c" {
        t.Fatalf("a table no file declares is dropped in the last group, got %q", got)
    }
    if strings.Contains(Render(steps), "gone_child_fk") { t.Fatalf("the dropped table's constraints go with it:\n%s", Render(steps)) }
}

func TestSplitPruneTableExtendedByLaterGroup(t *testing.T) {
    _, p := writeSchemas(t, map[string]string{
        "a.yaml": pruneParent,
        "b.yaml": pruneChild,
        "c.yaml": "schema public:\n  table child:\n    columns:\n      note: {type: text, nullable: true}\n    indexes:\n      child_note_idx: {columns: [note]}\n",
        "d.yaml": pruneOther,
    })
    live := pruneLive()
    lt := live.Tables["public.child"]
    lt.Columns["note"] = &diff.LiveColumn{Type: "text", Nullable: true}
    lt.Columns["legacy"] = &diff.LiveColumn{Type: "text", Nullable: true}
    lt.Indexes = map[string]bool{"child_note_idx": true, "child_legacy_idx": true}
    lt.IndexDefs = map[string]*diff.LiveIndex{"child_legacy_idx": {Method: "btree", Keys: []string{"legacy"}}}
    steps := planPruned(t, live, p("a.yaml", "b.yaml", "c.yaml", "d.yaml"))
    sql := Render(steps)
    for _, stmt := range []string{`alter table "public"."child" drop column "legacy";`, `drop index "public"."child_legacy_idx";`} {
        if got := stepOf(t, steps, stmt); got != "c" { t.Errorf("%s belongs to c, the last file declaring child, got %q", stmt, got) }
    }
    if strings.Contains(sql, `drop column "note"`) || strings.Contains(sql, `drop index "public"."child_note_idx"`) {
        t.Errorf("what a later file declares must not be dropped:\n%s", sql)
    }
    if t.Failed() { t.Log(sql) }
}

func TestSplitPruneSchemaMoveNotDropped(t *testing.T) {
    _, p := writeSchemas(t, map[string]string{
        "a.yaml": pruneParent,
        "b.yaml": "schema app:\n  table child:\n    renamedFrom: public.child\n    columns:\n      id: {type: integer, primaryKey: true}\n      parent_key: {type: text, nullable: true}\n    dependsOn: [table public.parent]\n",
        "c.yaml": pruneOther,
    })
    live := pruneLive()
    live.Schemas = map[string]bool{"public": true, "app": true}
    lt := live.Tables["public.child"]
    lt.Constraints["parent_key_fk"] = true
    lt.ConstraintDefs["parent_key_fk"] = "FOREIGN KEY (parent_key) REFERENCES parent(key)"
    steps := planPruned(t, live, p("a.yaml", "b.yaml", "c.yaml"))
    sql := Render(steps)
    if got := stepOf(t, steps, `alter table "public"."child" set schema "app";`); got != "b" { t.Fatalf("the move belongs to b, got %q:\n%s", got, sql) }
    if got := stepOf(t, steps, `alter table "app"."child" drop constraint "parent_key_fk";`); got != "b" { t.Fatalf("the foreign key drop belongs to b, got %q:\n%s", got, sql) }
    if strings.Contains(sql, "drop table") { t.Fatalf("a moved table must not be dropped:\n%s", sql) }
}

func TestSplitPruneDataRowsInDeclaringGroup(t *testing.T) {
    kinds := `
schema public:
  table kind:
    columns:
      id: {type: integer, primaryKey: true}
      name: {type: text}
    data:
      rows:
        - {id: 1, name: one}
`
    for name, files := range map[string]map[string]string{
        "declaring": {"a.yaml": kinds, "b.yaml": pruneOther},
        "extended":  {"a.yaml": kinds, "b.yaml": "schema public:\n  table kind:\n    columns:\n      note: {type: text, nullable: true}\n", "c.yaml": pruneOther},
    } {
        t.Run(name, func(t *testing.T) {
            _, p := writeSchemas(t, files)
            live := pruneLive()
            live.Tables["public.kind"] = pkTable(map[string]*diff.LiveColumn{"id": {Type: "integer"}, "name": {Type: "text"}, "note": {Type: "text", Nullable: true}}, "kind_pkey")
            live.TableData = map[string]*diff.LiveTableData{"public.kind": {Extra: []map[string]string{{"id": "2"}}}}
            paths := p("a.yaml", "b.yaml")
            want := "a"
            if len(files) == 3 { paths, want = p("a.yaml", "b.yaml", "c.yaml"), "b" }
            steps := planPruned(t, live, paths)
            if got := stepOf(t, steps, `delete from only "public"."kind" where "id" = '2';`); got != want {
                t.Fatalf("the row delete belongs to %s, got %q:\n%s", want, got, Render(steps))
            }
        })
    }
}

func TestSplitPruneColumnUsedByUndeclaredView(t *testing.T) {
    _, p := writeSchemas(t, map[string]string{"a.yaml": pruneParent, "b.yaml": pruneChild, "c.yaml": pruneOther})
    live := pruneLive()
    live.Views = map[string]bool{"public.legacy_view": true}
    live.Tables["public.child"].Columns["legacy"] = &diff.LiveColumn{Type: "text", Nullable: true}
    live.ColumnDependents = map[string][]diff.ColumnDependent{"public.child.legacy": {{Kind: "view", Name: "public.legacy_view"}}}
    steps := planPruned(t, live, p("a.yaml", "b.yaml", "c.yaml"))
    drop := `alter table "public"."child" drop column "legacy";`
    if got := stepOf(t, steps, drop); got != "c" {
        t.Fatalf("the column drop has to wait for the view drop in the last group, got %q:\n%s", got, Render(steps))
    }
    last := steps[len(steps)-1].Plan.Drops
    view := -1
    for i, s := range last {
        if s == `drop view "public"."legacy_view";` { view = i }
        if s == drop && (view < 0 || view > i) { t.Fatalf("the view must be dropped before the column: %v", last) }
    }
    for _, s := range steps {
        for _, w := range s.Plan.Warnings {
            if strings.Contains(w.Message, "legacy") { t.Fatalf("no warning expected, got [%s] %s", s.Name, w.Message) }
        }
    }
}

func TestSplitPruneRoutineUsedByEarlierTriggerDrop(t *testing.T) {
    _, p := writeSchemas(t, map[string]string{"a.yaml": pruneParent, "b.yaml": pruneChild, "c.yaml": pruneOther})
    live := pruneLive()
    live.Tables["public.child"].Triggers = map[string]string{"touch": ""}
    sig := "public.touch()"
    live.FunctionDefs = map[string]*diff.LiveFunction{sig: {
        Signature: sig, Kind: "f", Language: "plpgsql", Body: "begin return new; end", Returns: "trigger",
        Dependents: []diff.ExtensionDependent{{Description: "trigger touch on table public.child", RemovedBy: []string{`drop trigger "touch" on "public"."child"`, `drop table "public"."child"`}}},
    }}
    live.Functions = map[string]bool{sig: true}
    steps := planPruned(t, live, p("a.yaml", "b.yaml", "c.yaml"))
    if got := stepOf(t, steps, `drop trigger "touch" on "public"."child";`); got != "b" { t.Fatalf("the trigger drop belongs to b, got %q", got) }
    if got := stepOf(t, steps, `drop function "public"."touch"();`); got != "c" { t.Fatalf("the function drop belongs to the last group, got %q", got) }
    for _, s := range steps {
        for _, w := range s.Plan.Warnings {
            if strings.Contains(w.Message, "touch") { t.Fatalf("the trigger dropped in b no longer uses the function: [%s] %s", s.Name, w.Message) }
        }
    }
}

const pruneSource = `
schema public:
  table source:
    columns:
      key: {type: text, primaryKey: true}
    data:
      rows:
        - {key: new}
`

func sourceLive() *diff.Live {
    live := pruneLive()
    delete(live.Tables, "public.parent")
    delete(live.Tables, "public.child")
    source := pkTable(map[string]*diff.LiveColumn{"key": {Type: "text"}}, "source_pkey")
    source.ConstraintDefs["source_pkey"] = "PRIMARY KEY (key)"
    live.Tables["public.source"] = source
    dem := pkTable(map[string]*diff.LiveColumn{"id": {Type: "integer"}, "source_key": {Type: "text", Nullable: true}}, "dem_pkey")
    dem.Constraints["source_key_fk"] = true
    dem.ConstraintDefs["source_key_fk"] = "FOREIGN KEY (source_key) REFERENCES source(key) ON DELETE RESTRICT"
    live.Tables["public.dem"] = dem
    live.TableData = map[string]*diff.LiveTableData{"public.source": {Extra: []map[string]string{{"key": "old"}}}}
    return live
}

const sourceDelete = `delete from only "public"."source" where "key" = 'old';`

func assertBefore(t *testing.T, stmts []string, first, then string) {
    t.Helper()
    i, j := indexOf(stmts, first), indexOf(stmts, then)
    if i < 0 || j < 0 || i > j { t.Fatalf("%s must come before %s:\n%s", first, then, strings.Join(stmts, "\n")) }
}

func indexOf(stmts []string, s string) int {
    for i, got := range stmts {
        if got == s { return i }
    }
    return -1
}

func TestSplitPruneDataRowsAfterReferencingTableDrop(t *testing.T) {
    _, p := writeSchemas(t, map[string]string{"a_source.yaml": pruneSource, "b_other.yaml": pruneOther})
    steps := planPruned(t, sourceLive(), p("a_source.yaml", "b_other.yaml"))
    drop := `drop table "public"."dem";`
    if got := stepOf(t, steps, sourceDelete); got != "b_other" {
        t.Fatalf("the row delete waits for the drop of dem in the last group, got %q:\n%s", got, Render(steps))
    }
    if got := stepOf(t, steps, drop); got != "b_other" { t.Fatalf("dem is dropped in the last group, got %q", got) }
    assertBefore(t, steps[len(steps)-1].Plan.Drops, drop, sourceDelete)
}

func TestSplitPruneDataRowsAfterReferencingForeignKeyDrop(t *testing.T) {
    dem := `
schema public:
  table dem:
    columns:
      id: {type: integer, primaryKey: true}
      source_key: {type: text, nullable: true}
`
    _, p := writeSchemas(t, map[string]string{"a.yaml": pruneSource, "b.yaml": dem, "c.yaml": pruneOther})
    steps := planPruned(t, sourceLive(), p("a.yaml", "b.yaml", "c.yaml"))
    if got := stepOf(t, steps, `alter table "public"."dem" drop constraint "source_key_fk";`); got != "b" {
        t.Fatalf("the foreign key drop belongs to b, the file declaring dem, got %q:\n%s", got, Render(steps))
    }
    if got := stepOf(t, steps, sourceDelete); got != "c" {
        t.Fatalf("the row delete waits for b's foreign key drop, got %q:\n%s", got, Render(steps))
    }
}

func TestSplitPruneDataRowsBeforeKeptReference(t *testing.T) {
    dem := `
schema public:
  table dem:
    columns:
      id: {type: integer, primaryKey: true}
      source_key: {type: text, nullable: true}
    foreignKeys:
      source_key_fk: {columns: [source_key], references: {table: source, columns: [key]}, onDelete: restrict}
    dependsOn: [table source]
`
    for name, files := range map[string]map[string]string{
        "no reference": {"a.yaml": pruneSource, "b.yaml": pruneOther},
        "kept foreign key": {"a.yaml": pruneSource, "b.yaml": dem, "c.yaml": pruneOther},
    } {
        t.Run(name, func(t *testing.T) {
            _, p := writeSchemas(t, files)
            live := sourceLive()
            paths := p("a.yaml", "b.yaml", "c.yaml")
            if len(files) == 2 {
                delete(live.Tables, "public.dem")
                paths = p("a.yaml", "b.yaml")
            }
            steps := planPruned(t, live, paths)
            if got := stepOf(t, steps, sourceDelete); got != "a" {
                t.Fatalf("nothing dropped references source, so its row delete stays in a, got %q:\n%s", got, Render(steps))
            }
        })
    }
}

const replacedNote = `
schema public:
  table note:
    columns:
      id: {type: integer, primaryKey: true}
    dependsOn: [table item]
`

const replacedOpens = `
schema public:
  function opens(p_id integer):
    returns: boolean
    language: sql
    immutable: true
    dependsOn: [table note]
    body: select p_id > 0;
  table owner:
    columns:
      id: {type: integer, primaryKey: true}
    dependsOn: [table note]
`

const replacedLater = `
schema public:
  function first():
    returns: integer
    language: sql
    dependsOn: [function opens]
    body: select 1;
`

const replacedLatest = `
schema public:
  function second():
    returns: integer
    language: sql
    dependsOn: [function first]
    body: select 2;
`

func planReplaced(t *testing.T, live *diff.Live, item string, opts diff.Options) []Step {
    t.Helper()
    _, p := writeSchemas(t, map[string]string{"item.yaml": item, "note.yaml": replacedNote, "opens.yaml": replacedOpens, "later.yaml": replacedLater, "latest.yaml": replacedLatest})
    paths := p("item.yaml", "note.yaml", "opens.yaml", "later.yaml", "latest.yaml")
    groups, err := Split(paths, ModeFile)
    if err != nil { t.Fatal(err) }
    steps, err := Plan(live, paths, groups, opts)
    if err != nil { t.Fatal(err) }
    if got := stepNames(steps); !reflect.DeepEqual(got, []string{"opens", "later", "latest"}) && !reflect.DeepEqual(got, []string{"item", "opens", "later", "latest"}) {
        t.Fatalf("got steps %v:\n%s", got, Render(steps))
    }
    assertEmittedOnce(t, steps)
    return steps
}

func replacedLive(table string) *diff.Live {
    item := pkTable(map[string]*diff.LiveColumn{"id": {Type: "integer"}}, "item_pkey")
    item.RLSEnabled = true
    item.Policies = map[string]*diff.LivePolicy{"read": {Cmd: "select", Using: "true"}}
    return &diff.Live{Tables: map[string]*diff.LiveTable{
        table:         item,
        "public.note": pkTable(map[string]*diff.LiveColumn{"id": {Type: "integer"}}, "note_pkey"),
    }}
}

func TestSplitReplacesPolicyOnceInTheGroupOfItsFunction(t *testing.T) {
    item := `
schema public:
  table item:
    columns:
      id: {type: integer, primaryKey: true}
    rowLevelSecurity: true
    policies:
      read: {for: select, using: "public.opens(id)"}
`
    for _, opts := range []diff.Options{{}, {Unsafe: true}, {Unsafe: true, Prune: true}} {
        steps := planReplaced(t, replacedLive("public.item"), item, opts)
        drop, create := `drop policy "read" on "public"."item";`, `create policy "read" on "public"."item" for select using (public.opens(id));`
        if d, c := stepOf(t, steps, drop), stepOf(t, steps, create); d != "opens" || c != "opens" {
            t.Fatalf("%+v: the policy is replaced in opens, got the drop in %q and the create in %q:\n%s", opts, d, c, Render(steps))
        }
    }

    renamed := strings.Replace(item, "table item:", "table item:\n    renamedFrom: thing", 1)
    steps := planReplaced(t, replacedLive("public.thing"), renamed, diff.Options{Unsafe: true})
    if d := stepOf(t, steps, `drop policy "read" on "public"."item";`); d != "opens" {
        t.Fatalf("the policy of a renamed table is replaced in opens, got the drop in %q:\n%s", d, Render(steps))
    }
}

func TestSplitPruneReplacesTablePartsOnceInTheGroupTheyWaitFor(t *testing.T) {
    item := `
schema public:
  function noop():
    returns: trigger
    language: plpgsql
    body: "begin return new; end"
  table item:
    columns:
      id: {type: integer, primaryKey: true}
`
    for name, tc := range map[string]struct{ yaml, drop string; live func(*diff.LiveTable) }{
        "trigger": {
            `    triggers: {part: {timing: before, events: [update], level: row, when: "public.opens(new.id)", procedure: public.noop()}}`,
            `drop trigger "part" on "public"."item";`,
            func(lt *diff.LiveTable) { lt.Triggers = map[string]string{"part": "CREATE TRIGGER part BEFORE UPDATE ON public.item FOR EACH ROW EXECUTE FUNCTION noop()"} },
        },
        "check": {
            `    constraints: {part: {type: check, expression: "public.opens(id)"}}`,
            `alter table "public"."item" drop constraint "part";`,
            func(lt *diff.LiveTable) { lt.Constraints["part"], lt.ConstraintDefs["part"] = true, "CHECK ((id > 0))" },
        },
        "foreign key": {
            `    foreignKeys: {part: {columns: [id], references: {table: owner, columns: [id]}}}`,
            `alter table "public"."item" drop constraint "part";`,
            func(lt *diff.LiveTable) { lt.Constraints["part"], lt.ConstraintDefs["part"] = true, "FOREIGN KEY (id) REFERENCES note(id)" },
        },
        "index": {
            `    indexes: {part: {columns: ["(public.opens(id))"]}}`,
            `drop index "public"."part";`,
            func(lt *diff.LiveTable) {
                lt.Indexes = map[string]bool{"part": true}
                lt.IndexDefs = map[string]*diff.LiveIndex{"part": {Method: "btree", Keys: []string{"id"}}}
            },
        },
    } {
        t.Run(name, func(t *testing.T) {
            live := replacedLive("public.item")
            lt := live.Tables["public.item"]
            tc.live(lt)
            lt.Columns["legacy"] = &diff.LiveColumn{Type: "text", Nullable: true}
            steps := planReplaced(t, live, item+tc.yaml+"\n", diff.Options{Unsafe: true, Prune: true})
            for _, stmt := range []string{tc.drop, `alter table "public"."item" drop column "legacy";`} {
                if got := stepOf(t, steps, stmt); got != "opens" { t.Errorf("%s belongs to opens, got %q:\n%s", stmt, got, Render(steps)) }
            }
        })
    }
}
