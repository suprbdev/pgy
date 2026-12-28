package group

import (
	"slices"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/schema"
)

func TestPlanOrdersGroupsByTheRowsTheyWrite(t *testing.T) {
	const album = `schema shop:
  table album:
    columns:
      id: {type: text, primaryKey: true}
      cover_id: {type: text, nullable: true}
    foreignKeys:
      album_cover_id_fk: {columns: [cover_id], references: {table: shop.photo, columns: [id]}, deferrable: true, initiallyDeferred: true}
    data:
      rows: [{id: summer}, ROW]
`
	const photo = `schema shop:
  table photo:
    columns:
      id: {type: text, primaryKey: true}
      album_id: {type: text, nullable: true}
    foreignKeys:
      photo_album_id_fk: {columns: [album_id], references: {table: shop.album, columns: [id]}}
    data:
      rows: [{id: beach, album_id: summer}, ROW]
`
	for _, c := range []struct {
		name, album, photo string
		want               []string
	}{
		{"photo references album", "{id: winter}", "{id: ski, album_id: winter}", []string{"album", "photo"}},
		{"album references photo", "{id: winter, cover_id: ski}", "{id: ski}", []string{"photo", "album"}},
		{"both", "{id: winter, cover_id: ski}", "{id: ski, album_id: winter}", []string{"photo+album"}},
		{"one of them an existing row", "{id: winter, cover_id: beach}", "{id: ski, album_id: winter}", []string{"album", "photo"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, p := writeSchemas(t, map[string]string{
				"album.yml": strings.Replace(album, "ROW", c.album, 1),
				"photo.yml": strings.Replace(photo, "ROW", c.photo, 1),
			})
			for _, order := range [][]string{{"photo.yml", "album.yml"}, {"album.yml", "photo.yml"}} {
				paths := p(order...)
				full, err := schema.LoadAndMerge(paths)
				if err != nil {
					t.Fatal(err)
				}
				live := diff.Simulate(&diff.Live{Tables: map[string]*diff.LiveTable{}}, full)
				for fq := range full.Tables {
					live.TableData[fq] = &diff.LiveTableData{Missing: []int{1}}
				}
				got := stepNames(planFiles(t, live, paths, ModeFile, false))
				if len(got) == 1 {
					got = strings.Split(got[0], "+")
					slices.Sort(got)
					got = []string{got[1] + "+" + got[0]}
				}
				if !slices.Equal(got, c.want) {
					t.Errorf("%v: got %v, want %v", order, got, c.want)
				}
			}
		})
	}
}

func TestPlanKeepsGroupsOfNewTablesWithRowsThatReferenceEachOther(t *testing.T) {
	table := func(name, ref string) string {
		return `schema shop:
  table ` + name + `:
    columns:
      id: {type: text, primaryKey: true}
      ref: {type: text}
    foreignKeys:
      ` + name + `_fk: {columns: [ref], references: {table: shop.` + ref + `, columns: [id]}}
    data:
      rows: [{id: x, ref: x}]
`
	}
	_, p := writeSchemas(t, map[string]string{"a.yml": table("a", "b"), "b.yml": table("b", "a")})
	steps := planFiles(t, nil, p("b.yml", "a.yml"), ModeFile, false)
	if got := stepNames(steps); !slices.Equal(got, []string{"b", "a"}) {
		t.Errorf("the foreign keys are added after the rows, so the groups stay apart, got %v", got)
	}
}
