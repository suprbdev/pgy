package cli

import (
    "context"
    "fmt"
    "os"
    "time"
    "path/filepath"
    "strings"
    "testing"
)

func TestSlugify(t *testing.T) {
    cases := map[string]string{
        "Users & Auth": "users_auth",
        "  Hello-World  ": "hello_world",
        "": "",
    }
    for in, want := range cases {
        if got := slugify(in); got != want {
            t.Fatalf("slugify(%q)=%q want %q", in, got, want)
        }
    }
}

func TestNextMigrationNumber(t *testing.T) {
    dir := t.TempDir()
    // empty -> 1
    n, err := nextMigrationNumber(dir)
    if err != nil || n != 1 { t.Fatalf("got %d %v", n, err) }
    // create some files
    for _, name := range []string{"0001_init.sql", "0002_more.sql"} {
        if err := os.WriteFile(filepath.Join(dir, name), []byte(""), 0o644); err != nil { t.Fatal(err) }
    }
    n, err = nextMigrationNumber(dir)
    if err != nil || n != 3 { t.Fatalf("got %d %v", n, err) }
}

func runCommit(t *testing.T, buffer string, args ...string) (string, error) {
    t.Helper()
    dir := t.TempDir()
    cfg := &GlobalConfig{BufferPath: filepath.Join(dir, "buffer.sql"), MigrationsDir: filepath.Join(dir, "migrations"), Quiet: true}
    if err := os.MkdirAll(cfg.MigrationsDir, 0o755); err != nil { t.Fatal(err) }
    if err := os.WriteFile(filepath.Join(cfg.MigrationsDir, "0001_existing.sql"), []byte("select 1;\n"), 0o644); err != nil { t.Fatal(err) }
    if err := os.WriteFile(cfg.BufferPath, []byte(buffer), 0o644); err != nil { t.Fatal(err) }
    c := cmdCommit()
    c.SetArgs(args)
    err := c.ExecuteContext(context.WithValue(context.Background(), ctxKey{}, cfg))
    return cfg.MigrationsDir, err
}

func TestCommitGroupedBuffer(t *testing.T) {
    buffer := "-- pgy:group modules/core/user\ncreate table a (id int);\n\n-- pgy:group links/empty\n\n-- pgy:group links/a_b\nalter table a add column b int;\n"
    dir, err := runCommit(t, buffer, "init")
    if err != nil { t.Fatal(err) }
    files, err := readMigrationFiles(dir)
    if err != nil { t.Fatal(err) }
    var names []string
    for _, f := range files { names = append(names, filepath.Base(f)) }
    want := []string{"0001_existing.sql", "0002_init_modules_core_user.sql", "0003_init_links_a_b.sql"}
    if strings.Join(names, ",") != strings.Join(want, ",") { t.Fatalf("got %v want %v", names, want) }
    for _, f := range files[1:] {
        b, err := os.ReadFile(f)
        if err != nil { t.Fatal(err) }
        if hx := parseChecksumHeader(string(b)); hx == "" || hx != checksumBody(b) { t.Fatalf("checksum mismatch in %s", f) }
        if strings.Contains(string(b), "pgy:group") { t.Fatalf("group marker leaked into %s", f) }
    }
    b, _ := os.ReadFile(files[2])
    if !strings.HasSuffix(string(b), "\n\nalter table a add column b int;\n") { t.Fatalf("unexpected body: %q", b) }
}

func TestCommitGroupedBufferWithoutName(t *testing.T) {
    dir, err := runCommit(t, "-- pgy:group users\nselect 1;\n")
    if err != nil { t.Fatal(err) }
    if _, err := os.Stat(filepath.Join(dir, "0002_users.sql")); err != nil { t.Fatal(err) }
}

func TestMigrationSlug(t *testing.T) {
    ring := make([]string, 16)
    for i := range ring { ring[i] = fmt.Sprintf("customer_table_%02d", i) }
    joined := strings.Join(ring, "+")
    long := strings.Repeat("x", 300)
    first := "first_customer_table_00_customer_table_01_customer_table_02_customer_table_03_customer_table_04"
    cases := []struct{ name, section, want string }{
        {"init", "core/user", "init_core_user"},
        {"init", "a+b_enum_values", "init_a_b_enum_values"},
        {"upd", "enum_values", "upd_enum_values"},
        {"", "", ""},
        {"first", joined, first + "_customer_table_05_and_10_more"},
        {"first", joined + "_enum_values", first + "_and_11_more_enum_values"},
        {"first", joined + "_concurrent", first + "_and_11_more_concurrent"},
        {"first", joined + "_extension_updates", first + "_and_11_more_extension_updates"},
        {long, "", long[:maxSlug]},
        {long, "concurrent", long[:maxSlug-len("_concurrent")] + "_concurrent"},
        {"", long + "+b_concurrent", long[:maxSlug-len("_and_1_more_concurrent")] + "_and_1_more_concurrent"},
        {"first", long + "_concurrent", "first_" + long[:maxSlug-len("first__concurrent")] + "_concurrent"},
    }
    for _, c := range cases {
        got := migrationSlug(c.name, c.section)
        if got != c.want { t.Errorf("migrationSlug(%q, %q)\n got %s\nwant %s", c.name, c.section, got, c.want) }
        if len(got) > maxSlug { t.Errorf("migrationSlug(%q, %q) has %d bytes", c.name, c.section, len(got)) }
    }
}

func TestCommitShortensLongNames(t *testing.T) {
    ring := make([]string, 16)
    for i := range ring { ring[i] = fmt.Sprintf("customer_table_%02d", i) }
    joined := strings.Join(ring, "+")
    dir, err := runCommit(t, "-- pgy:group "+joined+"_enum_values\nselect 1;\n\n-- pgy:group "+joined+"\nselect 2;\n", "first")
    if err != nil { t.Fatal(err) }
    files, err := readMigrationFiles(dir)
    if err != nil { t.Fatal(err) }
    if len(files) != 3 || !strings.HasSuffix(files[1], "_more_enum_values.sql") || !strings.HasSuffix(files[2], "_more.sql") { t.Fatalf("got %v", files) }
}

func TestCommitGroupedBufferAllEmpty(t *testing.T) {
    if _, err := runCommit(t, "-- pgy:group a\n\n-- pgy:group b\n"); err == nil || !strings.Contains(err.Error(), "empty") {
        t.Fatalf("expected empty buffer error, got %v", err)
    }
}

func TestCommitPlainBuffer(t *testing.T) {
    dir, err := runCommit(t, "create table a (id int);\n", "Users & Auth")
    if err != nil { t.Fatal(err) }
    b, err := os.ReadFile(filepath.Join(dir, "0002_users_auth.sql"))
    if err != nil { t.Fatal(err) }
    if parseChecksumHeader(string(b)) != checksumBody(b) { t.Fatal("checksum mismatch") }
}

func TestStaleSchemaFiles(t *testing.T) {
    dir := t.TempDir()
    writeFile(t, filepath.Join(dir, "a.yml"), "schema app: {}\n")
    writeFile(t, filepath.Join(dir, "b.yml"), "schema app: {}\n")
    buffer := filepath.Join(dir, "buffer.sql")
    writeFile(t, buffer, "select 1;\n")
    past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
    if err := os.Chtimes(filepath.Join(dir, "a.yml"), past, past); err != nil { t.Fatal(err) }
    if err := os.Chtimes(filepath.Join(dir, "b.yml"), future, future); err != nil { t.Fatal(err) }
    got := staleSchemaFiles(&GlobalConfig{SchemaRoot: dir, Schemas: []string{"a.yml", "b.yml"}, BufferPath: buffer})
    if len(got) != 1 || filepath.Base(got[0]) != "b.yml" {
        t.Errorf("got %v, want only b.yml", got)
    }
}
