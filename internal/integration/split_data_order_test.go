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

func TestIntegrationSplitDataRowsOfFilesThatReferenceEachOther(t *testing.T) {
	const (
		album = `schema public:
  table album:
    columns:
      id: {type: text, primaryKey: true}
      cover_id: {type: text, nullable: true}
`
		albumKey = `    foreignKeys:
      album_cover_id_fk: {columns: [cover_id], references: {table: photo, columns: [id]}, deferrable: true, initiallyDeferred: true}
`
		photo = `schema public:
  table photo:
    columns:
      id: {type: text, primaryKey: true}
      album_id: {type: text, nullable: true}
`
		photoKey = `    foreignKeys:
      photo_album_id_fk: {columns: [album_id], references: {table: album, columns: [id]}}
`
		albumLink = "schema public:\n  table album:\n" + albumKey
		photoLink = "schema public:\n  table photo:\n" + photoKey
		albumSeed = "schema public:\n  table album:\n"
		photoSeed = "schema public:\n  table photo:\n"
	)
	data := func(rows string) string { return "    data:\n      rows: [" + rows + "]\n" }
	type files map[string]string
	inline := func(albums, photos string) files {
		return files{"album": album + albumKey + data(albums), "photo": photo + photoKey + data(photos)}
	}
	linked := func(albums, photos string) files {
		return files{"album": album + data(albums), "photo": photo + data(photos), "links": albumLink + strings.TrimPrefix(photoLink, "schema public:\n")}
	}
	seeded := func(albums, photos string) files {
		return files{"album": album + albumKey, "photo": photo + photoKey, "album_seed": albumSeed + data(albums), "photo_seed": photoSeed + data(photos)}
	}
	const summer, beach = "{id: summer}", "{id: beach, album_id: summer}"
	for _, c := range []struct {
		name          string
		before, after files
		want          []string
	}{
		{"one reference", inline(summer, beach), inline(summer+", {id: winter}", beach+", {id: ski, album_id: winter}"), []string{"album", "photo"}},
		{"deferred reference", inline(summer, beach), inline(summer+", {id: winter, cover_id: ski}", beach+", {id: ski}"), []string{"photo", "album"}},
		{"changed row", inline(summer, beach), inline(summer+", {id: winter}", "{id: beach, album_id: winter}"), []string{"album", "photo"}},
		{"rows that reference each other", inline(summer, beach), inline(summer+", {id: winter, cover_id: ski}", beach+", {id: ski, album_id: winter}"), []string{"album+photo"}},
		{"rows that reference existing rows", inline(summer, beach), inline(summer+", {id: winter, cover_id: beach}", beach+", {id: ski, album_id: winter}"), []string{"album", "photo"}},
		{"new tables", nil, inline("{id: winter, cover_id: ski}", "{id: ski, album_id: winter}"), nil},
		{"new foreign keys", files{"album": album + data(summer), "photo": photo + data("{id: beach}")},
			inline(summer+", {id: winter, cover_id: ski}", "{id: beach}, {id: ski, album_id: winter}"), []string{"album+photo"}},
		{"new foreign keys in a file of their own", files{"album": album + data(summer), "photo": photo + data("{id: beach}")},
			linked(summer+", {id: winter, cover_id: ski}", "{id: beach}, {id: ski, album_id: winter}"), nil},
		{"foreign keys in a file of their own", linked(summer, beach), linked(summer+", {id: winter}", beach+", {id: ski, album_id: winter}"), []string{"album", "photo"}},
		{"new rows in files of their own", nil, seeded("{id: winter}", "{id: ski, album_id: winter}"), nil},
		{"rows in files of their own", seeded(summer, beach), seeded(summer+", {id: winter}", beach+", {id: ski, album_id: winter}"), []string{"album_seed", "photo_seed"}},
		{"rows in files of their own that reference each other", seeded(summer, beach),
			seeded(summer+", {id: winter, cover_id: ski}", beach+", {id: ski, album_id: winter}"), []string{"album_seed+photo_seed"}},
	} {
		for _, reversed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reversed=%v", c.name, reversed), func(t *testing.T) {
				ctx := context.Background()
				pool := freshDatabase(t, connect(t), "pgytest_split_data_order")
				apply := func(f files) []string {
					t.Helper()
					dir, paths := t.TempDir(), []string{}
					for _, name := range []string{"links", "album", "photo", "album_seed", "photo_seed"} {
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
					if err := diff.IntrospectData(ctx, pool, live, full); err != nil {
						t.Fatal(err)
					}
					groups, err := group.Split(paths, group.ModeFile)
					if err != nil {
						t.Fatal(err)
					}
					steps, err := group.Plan(live, paths, groups, diff.Options{})
					if err != nil {
						t.Fatal(err)
					}
					names := []string{}
					for _, s := range steps {
						if err := db.ApplyInTx(ctx, pool, diff.Render(s.Plan)); err != nil {
							t.Fatalf("%s: %v\n%s", s.Name, err, group.Render(steps))
						}
						for _, stmt := range s.Plan.Concurrent {
							if _, err := pool.Exec(ctx, stmt); err != nil {
								t.Fatalf("%s: %v\n%s", s.Name, err, group.Render(steps))
							}
						}
						parts := strings.Split(s.Name, "+")
						slices.Sort(parts)
						names = append(names, strings.Join(parts, "+"))
					}
					return names
				}
				if c.before != nil {
					apply(c.before)
				}
				if got := apply(c.after); c.want != nil && !slices.Equal(got, c.want) {
					t.Errorf("got the groups %v, want %v", got, c.want)
				}
				if rest := apply(c.after); len(rest) > 0 {
					t.Errorf("the plan must converge, left %v", rest)
				}
			})
		}
	}
}
