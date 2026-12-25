package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/db"
	"github.com/suprbdev/pgy/internal/diff"
)

func TestIntegrationDataRowsOfTablesThatReferenceEachOther(t *testing.T) {
	const tables = `schema public:
  table album:
    columns:
      id: {type: text, primaryKey: true}
      cover_id: {type: text, nullable: true}
    foreignKeys:
      album_cover_id_fk: {columns: [cover_id], references: {table: photo, columns: [id]}, ALBUM}
    data:
      rows: [ALBUMS]
  table photo:
    columns:
      id: {type: text, primaryKey: true}
      album_id: {type: text, nullable: true}
    foreignKeys:
      photo_album_id_fk: {columns: [album_id], references: {table: album, columns: [id]}, PHOTO}
    data:
      rows: [PHOTOS]
`
	const deferred, immediate = "initiallyDeferred: true", "deferrable: false"
	type rows struct{ albums, photos string }
	summer := rows{"{id: summer, cover_id: null}", "{id: beach, album_id: summer}"}
	winter := rows{"{id: winter, cover_id: null}", "{id: ski, album_id: winter}"}
	covered := rows{"{id: winter, cover_id: ski}", "{id: ski, album_id: winter}"}
	other := rows{"{id: city, cover_id: night}", "{id: night, album_id: city}"}
	reversed := rows{"{id: winter, cover_id: ski}", "{id: ski, album_id: null}"}
	join := func(a, b rows) rows { return rows{a.albums + ", " + b.albums, a.photos + ", " + b.photos} }
	for _, c := range []struct {
		name, album, photo string
		before, after      rows
	}{
		{"insert, album deferred", deferred, immediate, summer, join(summer, winter)},
		{"insert, photo deferred", immediate, deferred, summer, join(summer, reversed)},
		{"insert rows that reference each other", deferred, immediate, summer, join(summer, covered)},
		{"delete, album deferred", deferred, immediate, join(summer, winter), summer},
		{"delete, photo deferred", immediate, deferred, join(summer, reversed), summer},
		{"delete rows that reference each other", deferred, immediate, join(summer, covered), summer},
		{"delete, album deferred with restrict", deferred + ", onDelete: restrict", deferred, join(summer, reversed), summer},
		{"delete, photo deferred with restrict", deferred, deferred + ", onDelete: restrict", join(summer, winter), summer},
		{"delete, album set null", immediate + ", onDelete: set null", immediate, join(summer, winter), summer},
		{"replace rows that reference each other", deferred, immediate, join(summer, covered), join(summer, other)},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			pool := freshDatabase(t, connect(t), "pgytest_data_order")
			apply := func(r rows) string {
				t.Helper()
				desired := loadYAML(t, "public", strings.NewReplacer("ALBUMS", r.albums, "PHOTOS", r.photos, "ALBUM", c.album, "PHOTO", c.photo).Replace(tables))
				live := introspectAll(t, pool)
				if err := diff.IntrospectData(ctx, pool, live, desired); err != nil {
					t.Fatal(err)
				}
				plan := diff.PlanWith(live, desired, diff.Options{Unsafe: true, Prune: true})
				sql := diff.Render(plan)
				if err := db.ApplyInTx(ctx, pool, sql); err != nil {
					t.Fatalf("%v\n%s", err, sql)
				}
				return sql
			}
			apply(c.before)
			first := apply(c.after)
			if first == "" {
				t.Error("expected data statements")
			}
			if rest := apply(c.after); rest != "" {
				t.Errorf("the plan must converge, left:\n%s\nafter:\n%s", rest, first)
			}
		})
	}
}
