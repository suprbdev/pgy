package diff

import (
	"testing"

	"github.com/suprbdev/pgy/internal/schema"
)

func TestRowReferences(t *testing.T) {
	type row = map[string]any
	summer, winter := row{"id": "summer"}, row{"id": "winter"}
	missing := func(i ...int) *LiveTableData { return &LiveTableData{Missing: i} }
	changed := func(i int, cols ...string) *LiveTableData {
		return &LiveTableData{Changed: map[int][]string{i: cols}}
	}
	for _, c := range []struct {
		name           string
		albums, photos []row
		album, photo   *LiveTableData
		change         func(live *Live, d *schema.Database)
		want           bool
	}{
		{"new row references a new row", []row{summer, winter}, []row{{"id": "ski", "album": "winter"}}, missing(1), missing(0), nil, true},
		{"new row references an existing row", []row{summer, winter}, []row{{"id": "ski", "album": "summer"}}, missing(1), missing(0), nil, false},
		{"new row references an undeclared row", []row{summer, winter}, []row{{"id": "ski", "album": "spring"}}, missing(1), missing(0), nil, true},
		{"null", []row{winter}, []row{{"id": "ski", "album": nil}}, missing(0), missing(0), nil, false},
		{"column left out", []row{winter}, []row{{"id": "ski"}}, missing(0), missing(0), nil, false},
		{"column left out with a default", []row{winter}, []row{{"id": "ski"}}, missing(0), missing(0),
			func(_ *Live, d *schema.Database) { d.Tables["shop.photo"].Columns["album"].Default = "'winter'" }, true},
		{"nothing written to the referenced table", []row{winter}, []row{{"id": "ski", "album": "winter"}}, missing(), missing(0), nil, false},
		{"changed reference", []row{winter}, []row{{"id": "ski", "album": "winter"}}, missing(0), changed(0, "album"), nil, true},
		{"another column changed", []row{winter}, []row{{"id": "ski", "album": "winter"}}, missing(0), changed(0, "id"), nil, false},
		{"referenced row changed in another column", []row{winter}, []row{{"id": "ski", "album": "winter"}}, changed(0, "cover"), missing(0), nil, false},
		{"referenced key changed", []row{winter}, []row{{"id": "ski", "album": "winter"}}, changed(0, "id"), missing(0), nil, true},
		{"rows not compared", []row{winter}, []row{{"id": "ski", "album": "winter"}}, nil, nil, nil, true},
		{"deferred", []row{winter}, []row{{"id": "ski", "album": "winter"}}, missing(0), missing(0),
			func(_ *Live, d *schema.Database) {
				d.Tables["shop.photo"].ForeignKeys[0].InitiallyDeferred = true
			}, true},
		{"not enforced", []row{winter}, []row{{"id": "ski", "album": "winter"}}, missing(0), missing(0),
			func(live *Live, d *schema.Database) {
				d.Tables["shop.photo"].ForeignKeys[0].NotEnforced = true
				live.Tables["shop.photo"].ConstraintDefs["photo_album"] = "FOREIGN KEY (album) REFERENCES shop.album(id) NOT ENFORCED"
			}, false},
		{"enforced in the database only", []row{winter}, []row{{"id": "ski", "album": "winter"}}, missing(0), missing(0),
			func(live *Live, d *schema.Database) {
				d.Tables["shop.photo"].ForeignKeys[0].NotEnforced = true
				live.Tables["shop.photo"].ConstraintDefs["photo_album"] = "FOREIGN KEY (album) REFERENCES shop.album(id)"
			}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := cyclicDataDB(schema.ForeignKey{}, schema.ForeignKey{})
			d.Tables["shop.album"].ForeignKeys = nil
			d.Tables["shop.album"].Data.Rows, d.Tables["shop.photo"].Data.Rows = c.albums, c.photos
			live := Simulate(emptyLive(), d)
			live.TableData = map[string]*LiveTableData{"shop.album": c.album, "shop.photo": c.photo}
			if c.change != nil {
				c.change(live, d)
			}
			got := RowReferences(live, d)
			if (len(got) > 0) != c.want {
				t.Fatalf("got %+v, want a reference: %v", got, c.want)
			}
			if want := (RowReference{Table: "shop.photo", RefTable: "shop.album", ForeignKey: "photo_album", Live: true, RefLive: true}); c.want && (len(got) != 1 || got[0] != want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}
