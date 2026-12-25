package diff

import (
	"slices"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/schema"
)

func cyclicDataDB(album, photo schema.ForeignKey) *schema.Database {
	album.Name, album.Columns, album.RefTable, album.RefColumns = "album_cover", []string{"cover"}, "shop.photo", []string{"id"}
	photo.Name, photo.Columns, photo.RefTable, photo.RefColumns = "photo_album", []string{"album"}, "shop.album", []string{"id"}
	table := func(name, ref string, fk *schema.ForeignKey) *schema.Table {
		return &schema.Table{Name: name, ColumnOrder: []string{"id", ref},
			Columns:     map[string]*schema.Column{"id": {Type: "text"}, ref: {Type: "text", Nullable: true}},
			PrimaryKey:  []string{"id"},
			ForeignKeys: []*schema.ForeignKey{fk},
			Data:        &schema.TableData{Rows: []map[string]any{{"id": "new"}}}}
	}
	return &schema.Database{Tables: map[string]*schema.Table{
		"shop.album": table("album", "cover", &album),
		"shop.photo": table("photo", "album", &photo),
	}}
}

func TestDataOrderInForeignKeyCycle(t *testing.T) {
	immediate, deferred := schema.ForeignKey{}, schema.ForeignKey{InitiallyDeferred: true}
	const liveImmediate = "FOREIGN KEY (x) REFERENCES shop.y(id)"
	const liveDeferred = liveImmediate + " DEFERRABLE INITIALLY DEFERRED"
	for _, c := range []struct {
		name               string
		album, photo       schema.ForeignKey
		albumDef, photoDef string
		unsafe             bool
		first              string
	}{
		{"album deferred", deferred, immediate, "", "", false, "album"},
		{"photo deferred", immediate, deferred, "", "", false, "photo"},
		{"album not enforced", schema.ForeignKey{NotEnforced: true}, immediate, "", "", false, "album"},
		{"album deferred in the database", immediate, immediate, liveDeferred, liveImmediate, false, "album"},
		{"album not enforced in the database", immediate, immediate, liveImmediate + " NOT ENFORCED", liveImmediate, false, "album"},
		{"photo deferred in the database only", deferred, immediate, liveImmediate, liveDeferred, false, "photo"},
		{"album becomes deferred", deferred, immediate, liveImmediate, liveImmediate, true, "album"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := cyclicDataDB(c.album, c.photo)
			live := Simulate(emptyLive(), d)
			for fq, def := range map[string]string{"shop.album": c.albumDef, "shop.photo": c.photoDef} {
				if def != "" {
					live.Tables[fq].ConstraintDefs[d.Tables[fq].ForeignKeys[0].Name] = def
				}
				live.TableData[fq] = &LiveTableData{Missing: []int{0}}
			}
			sql := Render(PlanWith(live, d, Options{Unsafe: c.unsafe}))
			album, photo := strings.Index(sql, `insert into "shop"."album"`), strings.Index(sql, `insert into "shop"."photo"`)
			if album < 0 || photo < 0 || (album < photo) != (c.first == "album") {
				t.Errorf("expected the rows of %s first:\n%s", c.first, sql)
			}
		})
	}
}

func TestDataOrderIgnoresForeignKeysThePlanAdds(t *testing.T) {
	d := cyclicDataDB(schema.ForeignKey{}, schema.ForeignKey{})
	live := Simulate(emptyLive(), d)
	delete(live.Tables["shop.album"].Constraints, "album_cover")
	for fq := range d.Tables {
		live.TableData[fq] = &LiveTableData{Missing: []int{0}}
	}
	sql := Render(PlanWith(live, d, Options{}))
	if strings.Index(sql, `insert into "shop"."album"`) > strings.Index(sql, `insert into "shop"."photo"`) {
		t.Errorf("the foreign key of album is added after the rows:\n%s", sql)
	}
}

func TestDataOrderFollowsDeferredForeignKeysOutsideCycles(t *testing.T) {
	d := cyclicDataDB(schema.ForeignKey{InitiallyDeferred: true}, schema.ForeignKey{})
	d.Tables["shop.photo"].ForeignKeys = nil
	all := func(needs bool) []string {
		return dataTableOrder(d, func(string, *schema.ForeignKey) bool { return needs })
	}
	want := []string{"shop.photo", "shop.album"}
	if got := all(false); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := all(true); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestDataOrderInLongerCycle(t *testing.T) {
	table := func(refs ...string) *schema.Table {
		dt := &schema.Table{Data: &schema.TableData{}}
		for _, ref := range refs {
			name, deferred := strings.CutSuffix(ref, "?")
			dt.ForeignKeys = append(dt.ForeignKeys, &schema.ForeignKey{Name: name, RefTable: "app." + name, InitiallyDeferred: deferred})
		}
		return dt
	}
	d := &schema.Database{Tables: map[string]*schema.Table{
		"app.a": table("b?"), "app.b": table("c"), "app.c": table("a", "d?"), "app.d": table("d"),
	}}
	got := dataTableOrder(d, func(_ string, fk *schema.ForeignKey) bool { return !fk.InitiallyDeferred })
	if want := []string{"app.a", "app.d", "app.c", "app.b"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestDataDeleteOrderInForeignKeyCycle(t *testing.T) {
	const allDeferred, allImmediate = "set constraints all deferred;", "set constraints all immediate;"
	fk := func(onDelete string, deferred bool) schema.ForeignKey {
		return schema.ForeignKey{OnDelete: onDelete, InitiallyDeferred: deferred}
	}
	for _, c := range []struct {
		name         string
		album, photo schema.ForeignKey
		writes       bool
		want         []string
	}{
		{"album deferred", fk("", true), fk("", false), false, []string{"photo", "album", allImmediate}},
		{"photo deferred", fk("", false), fk("", true), false, []string{"album", "photo", allImmediate}},
		{"restrict is never deferred", fk("restrict", true), fk("no action", true), false, []string{"album", "photo", allImmediate}},
		{"set null leaves nothing to check", fk("set null", false), fk("", false), false, []string{"photo", "album"}},
		{"cascade leaves nothing to check", fk("", false), fk("cascade", false), false, []string{"album", "photo"}},
		{"after writes", fk("", true), fk("", false), true, []string{allDeferred, "photo", "album", allImmediate}},
		{"after writes with set null", fk("set null", true), fk("", false), true, []string{"photo", "album", allImmediate}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := cyclicDataDB(c.album, c.photo)
			live := Simulate(emptyLive(), d)
			for fq, dt := range d.Tables {
				live.Tables[fq].ConstraintDefs[dt.ForeignKeys[0].Name] = renderFKDef(dt.ForeignKeys[0])
				live.TableData[fq] = &LiveTableData{Extra: []map[string]string{{"id": "old"}}}
				if c.writes {
					live.TableData[fq].Missing = []int{0}
				}
			}
			var got []string
			for _, s := range PlanWith(live, d, Options{Unsafe: true, Prune: true}).Drops {
				if m := strings.TrimPrefix(s, `delete from only "shop"."`); m != s {
					s, _, _ = strings.Cut(m, `"`)
				}
				got = append(got, s)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}
