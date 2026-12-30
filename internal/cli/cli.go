package cli

import (
    "context"
    "fmt"
    "os"
    "path/filepath"
    "runtime/debug"
    "slices"
    "strings"

    "github.com/spf13/cobra"

    "github.com/suprbdev/pgy/internal/schema"
    "github.com/suprbdev/pgy/internal/validate"
)

type GlobalConfig struct {
    ConfigPath    string
    DSN           string
    // ScratchDSN (PGY_SCRATCH_DSN, scratch_dsn) is pgy verify's default for
    // --scratch-dsn.
    ScratchDSN    string
    SchemaRoot    string
    Schemas       []string
    MigrationsDir string
    // MigrationsTable is the "schema.table" recording applied migrations
    // (default pgy.migrations); an unqualified name lives in schema pgy.
    MigrationsTable string
    BufferPath    string
    Quiet         bool
    Verbose       bool
    JSON          bool
    // Strict (--strict / PGY_STRICT) makes commands fail on the findings in
    // FailOn, and refuse --unsafe and --prune when ForbidUnsafe is set.
    Strict        bool
    FailOn        map[string]bool
    ForbidUnsafe  bool
    // Policy holds the rules of the config's policy: block, and Migrate its
    // other settings.
    Policy        validate.Policy
    Migrate       migratePolicy
    // KeepExtensions lists the extensions of the config's
    // prune.keep_extensions, which pgy diff --prune never drops.
    KeepExtensions []string
    // External holds the patterns of the config's external: block; nil
    // without one.
    External *schema.External
    // SingleTransaction (PGY_SINGLE_TRANSACTION, migrate.single_transaction)
    // is pgy migrate's default for --single-transaction.
    SingleTransaction singleTransactionMode
}

// failsOn reports whether a --strict run fails on a finding of kind.
func (c *GlobalConfig) failsOn(kind string) bool {
    return c.Strict && (c.FailOn[kind] || c.FailOn["all"])
}

func AttachGlobalFlags(root *cobra.Command) {
    // env helpers
    getenv := func(key, def string) string {
        if v := os.Getenv(key); v != "" {
            return v
        }
        return def
    }

    var cfg GlobalConfig
    root.PersistentFlags().StringVar(&cfg.ConfigPath, "config", getenv("PGY_CONFIG", ""), "Config file path (default: pgy.yaml, pgy.yml, .pgy.yaml, .pgy.yml)")
    root.PersistentFlags().StringVar(&cfg.DSN, "dsn", getenv("PGY_DSN", ""), "PostgreSQL DSN")
    root.PersistentFlags().StringVar(&cfg.SchemaRoot, "schema-root", getenv("PGY_SCHEMA_ROOT", "."), "Schema root directory")
    root.PersistentFlags().StringSliceVar(&cfg.Schemas, "schemas", splitCSV(getenv("PGY_SCHEMAS", "")), "Comma-separated YAML schema files (relative to schema-root unless absolute)")
    root.PersistentFlags().StringVar(&cfg.MigrationsDir, "migrations-dir", getenv("PGY_MIGRATIONS_DIR", "./migrations"), "Migrations directory")
    root.PersistentFlags().StringVar(&cfg.MigrationsTable, "migrations-table", getenv("PGY_MIGRATIONS_TABLE", defaultMigrationsTable), "Table recording applied migrations (schema.table)")
    root.PersistentFlags().StringVar(&cfg.BufferPath, "buffer", getenv("PGY_BUFFER", "./.pgy.buffer.sql"), "Buffer SQL file path")
    root.PersistentFlags().BoolVar(&cfg.Quiet, "quiet", os.Getenv("PGY_QUIET") == "1", "Suppress non-essential output")
    root.PersistentFlags().BoolVar(&cfg.Verbose, "verbose", os.Getenv("PGY_VERBOSE") == "1", "Verbose output")
    root.PersistentFlags().BoolVar(&cfg.JSON, "json", os.Getenv("PGY_JSON") == "1", "JSON output where applicable")
    cfg.SingleTransaction = singleTransactionFromEnv(os.Getenv("PGY_SINGLE_TRANSACTION"))
    cfg.ScratchDSN = os.Getenv("PGY_SCRATCH_DSN")
    root.PersistentFlags().BoolVar(&cfg.Strict, "strict", isTruthy(os.Getenv("PGY_STRICT")), "Fail on the findings listed in the config's ci.fail_on (default: lock, public_revoke, validate) and refuse --unsafe/--prune unless ci.forbid_unsafe is false; for CI")

    // store on context for subcommands
    root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
        // Commands that need no schema/DB config: skip config load and the
        // schema-root walk entirely.
        switch cmd.Name() {
        case "version", "help":
            return nil
        }

        // Load config file and merge with precedence: flags > env > config > defaults
        fc, configPath, err := loadFileConfig(".", cfg.ConfigPath)
        if err != nil {
            return err
        }
        f := cmd.Flags()
        // DSN
        if !f.Changed("dsn") && os.Getenv("PGY_DSN") == "" && fc.DSN != "" {
            cfg.DSN = fc.DSN
        }
        if cfg.ScratchDSN == "" {
            cfg.ScratchDSN = fc.ScratchDSN
        }
        // schema-root
        if !f.Changed("schema-root") && os.Getenv("PGY_SCHEMA_ROOT") == "" && fc.SchemaRoot != "" {
            cfg.SchemaRoot = fc.SchemaRoot
        }
        // schemas
        if !f.Changed("schemas") && os.Getenv("PGY_SCHEMAS") == "" && len(cfg.Schemas) == 0 && len(fc.Schemas) > 0 {
            cfg.Schemas = fc.Schemas
        }
        // migrations-dir
        if !f.Changed("migrations-dir") && os.Getenv("PGY_MIGRATIONS_DIR") == "" && fc.MigrationsDir != "" {
            cfg.MigrationsDir = fc.MigrationsDir
        }
        if !f.Changed("migrations-table") && os.Getenv("PGY_MIGRATIONS_TABLE") == "" && fc.MigrationsTable != "" {
            cfg.MigrationsTable = fc.MigrationsTable
        }
        // buffer
        if !f.Changed("buffer") && os.Getenv("PGY_BUFFER") == "" && fc.BufferPath != "" {
            cfg.BufferPath = fc.BufferPath
        }
        // quiet/verbose/json
        if !f.Changed("quiet") && os.Getenv("PGY_QUIET") == "" && fc.Quiet != nil {
            cfg.Quiet = *fc.Quiet
        }
        if !f.Changed("verbose") && os.Getenv("PGY_VERBOSE") == "" && fc.Verbose != nil {
            cfg.Verbose = *fc.Verbose
        }
        if !f.Changed("json") && os.Getenv("PGY_JSON") == "" && fc.JSON != nil {
            cfg.JSON = *fc.JSON
        }
        if os.Getenv("PGY_SINGLE_TRANSACTION") == "" && fc.Migrate != nil && fc.Migrate.SingleTransaction != nil {
            cfg.SingleTransaction = *fc.Migrate.SingleTransaction
        }
        if cfg.FailOn, cfg.ForbidUnsafe, err = strictSettings(fc.CI); err != nil {
            return err
        }
        if cfg.Policy, err = resolvePolicy(fc.Policy); err != nil {
            return err
        }
        if cfg.Migrate, err = resolveMigratePolicy(fc.Policy); err != nil {
            return err
        }
        if cfg.KeepExtensions, err = resolvePrune(fc.Prune); err != nil {
            return err
        }
        if cfg.External, err = resolveExternal(fc.External); err != nil {
            return err
        }

        if len(cfg.Schemas) == 0 {
            cfg.Schemas = discoverSchemas(cfg.SchemaRoot, configPath)
        }
        ctx := context.WithValue(cmd.Context(), ctxKey{}, &cfg)
        cmd.SetContext(ctx)
        return nil
    }
}

const defaultMigrationsTable = "pgy.migrations"

// migrationsTable returns the configured migrations table as schema and
// table name; an unqualified name is placed in schema pgy.
func (c *GlobalConfig) migrationsTable() (string, string) {
    name := strings.TrimSpace(c.MigrationsTable)
    if name == "" { name = defaultMigrationsTable }
    if schema, table, ok := strings.Cut(name, "."); ok { return schema, table }
    return "pgy", name
}

type ctxKey struct{}

func FromContext(ctx context.Context) *GlobalConfig {
    v := ctx.Value(ctxKey{})
    if v == nil {
        return &GlobalConfig{}
    }
    return v.(*GlobalConfig)
}

func RegisterCommands(ctx context.Context, root *cobra.Command) {
    root.AddCommand(cmdInit())
    root.AddCommand(cmdDiff())
    root.AddCommand(cmdBuffer())
    root.AddCommand(cmdCommit())
    root.AddCommand(cmdMigrate())
    root.AddCommand(cmdMarkApplied())
    root.AddCommand(cmdStatus())
    root.AddCommand(cmdVerify())
    root.AddCommand(cmdValidate())
    root.AddCommand(cmdPull())
    root.AddCommand(&cobra.Command{Use: "version", Run: func(cmd *cobra.Command, args []string) { fmt.Println(VersionString()) }})
}

func splitCSV(v string) []string {
    if v == "" {
        return nil
    }
    parts := strings.Split(v, ",")
    out := make([]string, 0, len(parts))
    for _, p := range parts {
        p = strings.TrimSpace(p)
        if p != "" {
            out = append(out, p)
        }
    }
    return out
}

// version is set at build time via -ldflags "-X .../internal/cli.version=...".
// When it is empty (e.g. `go install`, `go run`, or a plain `go build`), it is
// derived from the module build info instead.
var version = ""

func VersionString() string {
    return fmt.Sprintf("pgy %s", resolveVersion())
}

func resolveVersion() string {
    if version != "" {
        return version
    }
    info, ok := debug.ReadBuildInfo()
    if !ok {
        return "dev"
    }
    // Module version is set for `go install module@version` builds.
    if v := info.Main.Version; v != "" && v != "(devel)" {
        return v
    }
    // Otherwise fall back to VCS stamps recorded by the toolchain.
    var revision, dirty string
    for _, s := range info.Settings {
        switch s.Key {
        case "vcs.revision":
            revision = s.Value
        case "vcs.modified":
            if s.Value == "true" {
                dirty = "-dirty"
            }
        }
    }
    if revision != "" {
        if len(revision) > 12 {
            revision = revision[:12]
        }
        return revision + dirty
    }
    return "dev"
}



// isTruthy reports whether an environment value means on: 1, true or yes.
func isTruthy(v string) bool {
    switch strings.ToLower(strings.TrimSpace(v)) {
    case "1", "true", "yes", "on":
        return true
    }
    return false
}

// discoverSchemas lists the .yml and .yaml files under root, relative to it,
// for when no schema list is given. It skips dot-directories, node_modules
// and vendor, dotfiles such as .golangci.yml, pgy config files, and
// configPath, the config file in use.
func discoverSchemas(root, configPath string) []string {
    absConfig := ""
    if configPath != "" {
        absConfig, _ = filepath.Abs(configPath)
    }
    out := []string{}
    _ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
        if err != nil {
            return nil
        }
        n := d.Name()
        if d.IsDir() {
            // Never descend into dot-dirs or dependency trees; walking an
            // unpruned "." (e.g. $HOME) is pathologically slow.
            if path != root && (strings.HasPrefix(n, ".") || n == "node_modules" || n == "vendor") {
                return filepath.SkipDir
            }
            return nil
        }
        if !strings.HasSuffix(n, ".yml") && !strings.HasSuffix(n, ".yaml") || strings.HasPrefix(n, ".") || slices.Contains(configCandidates, n) {
            return nil
        }
        if absConfig != "" {
            if abs, absErr := filepath.Abs(path); absErr == nil && abs == absConfig {
                return nil
            }
        }
        if rel, relErr := filepath.Rel(root, path); relErr == nil {
            out = append(out, rel)
        }
        return nil
    })
    return out
}
