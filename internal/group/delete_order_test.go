package group

import (
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/schema"
)

func TestSplitPruneDataRowsWaitForLaterGroups(t *testing.T) {
	const album = `schema shop:
  table album:
    columns:
      id: {type: text, primaryKey: true}
    data:
      rows: [{id: summer}]
`
	const photo = `schema shop:
  table photo:
    columns:
      id: {type: text, primaryKey: true}
      title: {type: text, nullable: true}
      album_id: {type: text, nullable: true}
    foreignKeys:
      photo_album_id_fk: {columns: [album_id], references: {table: shop.album, columns: [id]}OPTIONS}
    data:
      rows: [{id: beach, title: Beach, album_id: summer}]
`
	const tag = `schema shop:
  table tag:
    columns:
      id: {type: text, primaryKey: true}
      photo_id: {type: text, nullable: true}
    foreignKeys:
      tag_photo_id_fk: {columns: [photo_id], references: {table: shop.photo, columns: [id]}}
    data:
      rows: [{id: sand, photo_id: beach}]
`
	const other = "schema shop:\n  table other:\n    columns:\n      id: {type: text, primaryKey: true}\n    dependsOn: [table shop.tag]\n"
	const (
		liveKey     = "FOREIGN KEY (album_id) REFERENCES shop.album(id)"
		notEnforced = ", enforced: false"
	)
	extra := func(id string) *diff.LiveTableData {
		return &diff.LiveTableData{Extra: []map[string]string{{"id": id}}}
	}
	changed := func(col string) *diff.LiveTableData {
		return &diff.LiveTableData{Changed: map[int][]string{0: {col}}}
	}
	for _, c := range []struct {
		name, options, def   string
		photos, tags         *diff.LiveTableData
		wantAlbum, wantPhoto string
	}{
		{"nothing else changes", "", liveKey, nil, nil, "album", ""},
		{"rows of a later group deleted", "", liveKey, extra("ski"), nil, "other", "photo"},
		{"through a group in between", "", liveKey, extra("ski"), extra("snow"), "other", "other"},
		{"reference updated", "", liveKey, changed("album_id"), nil, "other", ""},
		{"another column updated", "", liveKey, changed("title"), nil, "album", ""},
		{"cascade", ", onDelete: cascade", liveKey + " ON DELETE CASCADE", extra("ski"), nil, "other", "photo"},
		{"deferred", ", deferrable: true, initiallyDeferred: true", liveKey + " DEFERRABLE INITIALLY DEFERRED", extra("ski"), nil, "other", "photo"},
		{"new foreign key", "", "", extra("ski"), nil, "other", "photo"},
		{"not enforced", notEnforced, liveKey + " NOT ENFORCED", extra("ski"), nil, "album", "photo"},
		{"enforced in the database only", notEnforced, liveKey, extra("ski"), nil, "other", "photo"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, p := writeSchemas(t, map[string]string{
				"album.yml": album, "photo.yml": strings.Replace(photo, "OPTIONS", c.options, 1), "tag.yml": tag, "other.yml": other,
			})
			paths := p("album.yml", "photo.yml", "tag.yml", "other.yml")
			full, err := schema.LoadAndMerge(paths)
			if err != nil {
				t.Fatal(err)
			}
			live := diff.Simulate(&diff.Live{Tables: map[string]*diff.LiveTable{}}, full)
			delete(live.Tables["shop.photo"].Constraints, "photo_album_id_fk")
			delete(live.Tables["shop.photo"].ConstraintDefs, "photo_album_id_fk")
			if c.def != "" {
				live.Tables["shop.photo"].Constraints["photo_album_id_fk"] = true
				live.Tables["shop.photo"].ConstraintDefs["photo_album_id_fk"] = c.def
			}
			live.TableData = map[string]*diff.LiveTableData{"shop.album": extra("winter"), "shop.photo": {}, "shop.tag": {}}
			if c.photos != nil {
				live.TableData["shop.photo"] = c.photos
			}
			if c.tags != nil {
				live.TableData["shop.tag"] = c.tags
			}
			steps := planPruned(t, live, paths)
			const albumDelete, photoDelete = `delete from only "shop"."album" where "id" = 'winter';`, `delete from only "shop"."photo" where "id" = 'ski';`
			if got := stepOf(t, steps, albumDelete); got != c.wantAlbum {
				t.Errorf("album: got the delete in %q, want %q:\n%s", got, c.wantAlbum, Render(steps))
			}
			if c.wantPhoto == "" {
				return
			}
			if got := stepOf(t, steps, photoDelete); got != c.wantPhoto {
				t.Errorf("photo: got the delete in %q, want %q:\n%s", got, c.wantPhoto, Render(steps))
			}
			if c.wantAlbum == c.wantPhoto {
				assertBefore(t, steps[len(steps)-1].Plan.Drops, photoDelete, albumDelete)
			}
		})
	}
}
