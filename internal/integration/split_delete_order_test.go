package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/suprbdev/pgy/internal/db"
	"github.com/suprbdev/pgy/internal/diff"
	"github.com/suprbdev/pgy/internal/group"
	"github.com/suprbdev/pgy/internal/schema"
)

func TestIntegrationSplitPruneDataRowsReferencedByLaterGroups(t *testing.T) {
	table := func(name, column, key, rows string) string {
		out := "schema shop:\n  table " + name + ":\n    columns:\n      id: {type: text, primaryKey: true}\n"
		if column != "" {
			out += "      " + column + ": {type: text, nullable: true}\n"
		}
		if key != "" {
			out += "    foreignKeys:\n      " + name + "_fk: {columns: [" + column + "], references: " + key + "}\n"
		}
		return out + "    data:\n      rows: [" + rows + "]\n"
	}
	album := func(rows string) string { return table("album", "", "", rows) }
	toAlbum := func(options string) string { return "{table: shop.album, columns: [id]}" + options }
	photo := func(options, rows string) string { return table("photo", "album_id", toAlbum(options), rows) }
	tag := func(rows string) string { return table("tag", "photo_id", "{table: shop.photo, columns: [id]}", rows) }
	const (
		summer, winter = "{id: summer}", "{id: winter}"
		beach, ski     = "{id: beach, album_id: summer}", "{id: ski, album_id: winter}"
		sand, snow     = "{id: sand, photo_id: beach}", "{id: snow, photo_id: ski}"
		both           = summer + ", " + winter
		deferred       = ", deferrable: true, initiallyDeferred: true"
		cascade        = ", onDelete: cascade"
	)
	type files map[string]string
	for _, c := range []struct {
		name          string
		before, after files
		photos        string
	}{
		{"deleted rows", files{"album": album(both), "photo": photo("", beach+", "+ski)},
			files{"album": album(summer), "photo": photo("", beach)}, "beach:summer"},
		{"restrict", files{"album": album(both), "photo": photo(", onDelete: restrict", beach+", "+ski)},
			files{"album": album(summer), "photo": photo(", onDelete: restrict", beach)}, "beach:summer"},
		{"deferred", files{"album": album(both), "photo": photo(deferred, beach+", "+ski)},
			files{"album": album(summer), "photo": photo(deferred, beach)}, "beach:summer"},
		{"updated row", files{"album": album(both), "photo": photo("", ski)},
			files{"album": album(summer), "photo": photo("", "{id: ski, album_id: summer}")}, "ski:summer"},
		{"updated row with cascade", files{"album": album(both), "photo": photo(cascade, ski)},
			files{"album": album(summer), "photo": photo(cascade, "{id: ski, album_id: summer}")}, "ski:summer"},
		{"deleted and inserted rows", files{"album": album(both), "photo": photo("", beach+", "+ski)},
			files{"album": album(summer + ", {id: spring}"), "photo": photo("", beach+", {id: rain, album_id: spring}")}, "beach:summer,rain:spring"},
		{"new foreign key", files{"album": album(both), "photo": table("photo", "album_id", "", beach+", "+ski)},
			files{"album": album(summer), "photo": photo("", beach)}, "beach:summer"},
		{"changed foreign key", files{"album": album(both), "photo": photo("", beach+", "+ski)},
			files{"album": album(summer), "photo": photo(cascade, beach)}, "beach:summer"},
		{"three groups", files{"album": album(both), "photo": photo("", beach+", "+ski), "tag": tag(sand + ", " + snow)},
			files{"album": album(summer), "photo": photo("", beach), "tag": tag(sand)}, "beach:summer"},
		{"three groups with cascade", files{"album": album(both), "photo": photo(cascade, beach+", "+ski), "tag": tag(sand + ", " + snow)},
			files{"album": album(summer), "photo": photo(cascade, beach), "tag": tag(sand)}, "beach:summer"},
	} {
		for _, reversed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reversed=%v", c.name, reversed), func(t *testing.T) {
				ctx := context.Background()
				pool := freshDatabase(t, connect(t), "pgytest_split_delete_order")
				opts := diff.Options{Unsafe: true, Prune: true}
				apply := func(f files) int {
					t.Helper()
					dir, paths := t.TempDir(), []string{}
					for _, name := range []string{"album", "photo", "tag"} {
						if f[name] == "" {
							continue
						}
						p := filepath.Join(dir, name+".yml")
						if err := os.WriteFile(p, []byte(f[name]), 0o644); err != nil {
							t.Fatal(err)
						}
						paths = append(paths, p)
					}
					if reversed {
						slices.Reverse(paths)
					}
					full, err := schema.LoadAndMerge(paths)
					if err != nil {
						t.Fatal(err)
					}
					live := introspectAll(t, pool)
					if err := diff.IntrospectDataWith(ctx, pool, live, full, opts); err != nil {
						t.Fatal(err)
					}
					groups, err := group.Split(paths, group.ModeFile)
					if err != nil {
						t.Fatal(err)
					}
					steps, err := group.Plan(live, paths, groups, opts)
					if err != nil {
						t.Fatal(err)
					}
					for _, s := range steps {
						if err := db.ApplyInTx(ctx, pool, diff.Render(s.Plan)); err != nil {
							t.Fatalf("%s: %v\n%s", s.Name, err, group.Render(steps))
						}
						if sql := strings.Join(s.Plan.Concurrent, "\n"); sql != "" {
							if _, err := pool.Exec(ctx, sql); err != nil {
								t.Fatalf("%s: %v\n%s", s.Name, err, group.Render(steps))
							}
						}
					}
					return len(steps)
				}
				apply(c.before)
				apply(c.after)
				var photos string
				if err := pool.QueryRow(ctx, "select string_agg(id || ':' || album_id, ',' order by id) from shop.photo").Scan(&photos); err != nil {
					t.Fatal(err)
				}
				if photos != c.photos {
					t.Errorf("got the photos %s, want %s", photos, c.photos)
				}
				if n := apply(c.after); n > 0 {
					t.Errorf("the plan must converge, left %d steps", n)
				}
			})
		}
	}
}
