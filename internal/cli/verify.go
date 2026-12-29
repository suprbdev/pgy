package cli

import (
    "context"
    "encoding/json"
    "fmt"
    "os"
    "os/signal"
    "syscall"

    "github.com/jackc/pgx/v5/pgxpool"
    "github.com/spf13/cobra"

    "github.com/suprbdev/pgy/internal/db"
    "github.com/suprbdev/pgy/internal/diff"
    "github.com/suprbdev/pgy/internal/schema"
)

// scratchPrefix starts the name of every database pgy verify creates.
const scratchPrefix = "pgy_verify_"

func cmdVerify() *cobra.Command {
    var scratchDSN string
    var inPlace bool
    var noPrune bool
    c := &cobra.Command{
        Use:   "verify",
        Short: "Check that the migrations produce the schema the YAML describes",
        Long: `Check that the migrations produce the schema the YAML describes.

Creates a temporary database on the server --scratch-dsn connects to, applies
every migration in --migrations-dir to it, compares the result with the YAML
and drops the database again. The role needs CREATEDB. With --in-place the
migrations are applied to the database --scratch-dsn names instead, which must
be empty and is left as it is afterwards. --dsn is never used.

The SQL that would bring the result to the YAML is printed to stdout, and
everything else to stderr. It includes what pgy diff needs --unsafe and
--prune for, so an object the migrations create and the YAML doesn't declare
is a difference too; --no-prune ignores those. What pgy diff applies only with
replace: true, the actions of rules and SQL-standard routine bodies, is not
compared.

Migrations run as pgy migrate runs them, each in its own transaction unless it
is marked otherwise, also when migrate.single_transaction is set. Roles belong
to the whole server, so the ones migrations create stay behind: use a server
that holds nothing else.

Exit codes:
  0  The migrations produce the schema the YAML describes
  2  They don't; the remaining SQL is printed
  1  A migration failed, errors in the schema files, or an unexpected error`,
        Args: cobra.NoArgs,
        RunE: func(cmd *cobra.Command, args []string) error {
            ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
            defer stop()
            context.AfterFunc(ctx, stop)
            cfg := FromContext(ctx)
            if scratchDSN == "" { scratchDSN = cfg.ScratchDSN }
            if scratchDSN == "" { return fmt.Errorf("--scratch-dsn or PGY_SCRATCH_DSN is required") }
            schemaPaths, err := schemaFiles(cfg)
            if err != nil { return err }
            compiled, _, err := startSchemaLoad(schemaPaths, cfg.External).wait()
            if err != nil { return err }
            clearReplace(compiled)
            migrations, err := loadMigrations(cfg)
            if err != nil { return err }

            var pool *pgxpool.Pool
            if inPlace {
                if pool, err = db.Connect(ctx, scratchDSN); err != nil { return err }
                defer pool.Close()
                found, err := db.FirstObject(ctx, pool)
                if err != nil { return err }
                if found != "" { return fmt.Errorf("--in-place needs an empty database, and %s holds %s", pool.Config().ConnConfig.Database, found) }
            } else {
                scratch, err := db.CreateScratchDatabase(ctx, scratchDSN, scratchPrefix)
                if err != nil { return err }
                defer func() {
                    if err := scratch.Drop(ctx); err != nil { fmt.Fprintln(os.Stderr, "warning:", err) }
                }()
                pool = scratch.Pool
            }

            if err := applyAll(ctx, cfg, pool, migrations); err != nil { return err }
            plan, err := planRemaining(ctx, cfg, pool, compiled, !noPrune)
            if err != nil { return err }
            return reportVerify(cfg, plan, len(migrations))
        },
    }
    c.Flags().StringVar(&scratchDSN, "scratch-dsn", "", "PostgreSQL DSN of the server to create the temporary database on; default: PGY_SCRATCH_DSN, then the config's scratch_dsn")
    c.Flags().BoolVar(&inPlace, "in-place", false, "Apply the migrations to the database --scratch-dsn names, which must be empty, instead of creating and dropping one")
    c.Flags().BoolVar(&noPrune, "no-prune", false, "Ignore objects the migrations create that the YAML doesn't declare")
    return c
}

// clearReplace unsets replace on the views, routines and rules of d, which
// makes every plan emit them again, also when nothing changed.
func clearReplace(d *schema.Database) {
    rules := func(rs []*schema.Rule) {
        for _, r := range rs {
            if r != nil { r.Replace = false }
        }
    }
    for _, t := range d.Tables {
        if t != nil { rules(t.Rules) }
    }
    for _, v := range d.Views {
        if v != nil { v.Replace = false; rules(v.Rules) }
    }
    for _, f := range d.Functions {
        if f != nil { f.Replace = false }
    }
    for _, p := range d.Procedures {
        if p != nil { p.Replace = false }
    }
}

// loadMigrations reads every migration in cfg's migrations directory and
// verifies its checksum.
func loadMigrations(cfg *GlobalConfig) ([]db.Migration, error) {
    files, err := readMigrationFiles(cfg.MigrationsDir)
    if err != nil { return nil, err }
    schemaName, tableName := cfg.migrationsTable()
    out := make([]db.Migration, 0, len(files))
    for _, f := range files {
        m, err := loadMigration(f, schemaName+"."+tableName, cfg.Migrate.LockTimeout, cfg.Migrate.StatementTimeout)
        if err != nil { return nil, err }
        out = append(out, m)
    }
    return out, nil
}

// applyAll creates cfg's migrations table and applies migrations in order,
// under the advisory lock.
func applyAll(ctx context.Context, cfg *GlobalConfig, pool *pgxpool.Pool, migrations []db.Migration) error {
    schemaName, tableName := cfg.migrationsTable()
    if err := db.EnsureMigrationsTable(ctx, pool, schemaName, tableName); err != nil { return err }
    return db.WithAdvisoryLock(ctx, pool, func(ctx context.Context) error {
        for _, m := range migrations {
            if err := db.ApplyMigration(ctx, pool, m); err != nil { return fmt.Errorf("%s: %w", m.Name, err) }
            if cfg.Verbose { fmt.Fprintf(os.Stderr, "applied %s\n", m.Name) }
        }
        return nil
    })
}

// planRemaining plans what brings the database to compiled, unsafe changes
// included, and with prune the drops of what compiled doesn't declare.
func planRemaining(ctx context.Context, cfg *GlobalConfig, pool *pgxpool.Pool, compiled *schema.Database, prune bool) (*diff.PlanDiff, error) {
    migSchema, migTable := cfg.migrationsTable()
    opts := diff.Options{Unsafe: true, Prune: prune, MigrationsTable: migSchema + "." + migTable, PublicGrants: cfg.Migrate.PublicGrants, KeepExtensions: cfg.KeepExtensions, External: cfg.External}
    live, err := diff.Introspect(ctx, pool)
    if err != nil { return nil, err }
    if err := introspectDeclared(ctx, pool, live, compiled, opts, cfg.Migrate.StrictExpressions, false); err != nil { return nil, err }
    return diff.PlanWith(live, compiled, opts), nil
}

// reportVerify prints plan, what is left to do after applied migrations, and
// returns an *exitCodeError with code 2 unless it is empty. The plan's lock
// and public_revoke warnings are left out: they are about running it on a
// database in use.
func reportVerify(cfg *GlobalConfig, plan *diff.PlanDiff, applied int) error {
    sql := renderPlan(plan)
    strict := &strictFindings{}
    warnings := []diff.Warning{}
    for _, w := range plan.Warnings {
        if w.Kind == "lock" || w.Kind == "public_revoke" { continue }
        warnings = append(warnings, w)
        fmt.Fprintln(os.Stderr, "warning:", w.Message)
        if cfg.failsOn(w.Kind) { strict.add(w.Kind, w.Message) }
    }
    if cfg.JSON {
        enc := json.NewEncoder(os.Stdout)
        enc.SetIndent("", "  ")
        if err := enc.Encode(map[string]any{"clean": sql == "", "migrations": applied, "sql": sql, "warnings": warnings}); err != nil { return err }
    } else if _, err := os.Stdout.WriteString(sql); err != nil {
        return err
    }
    if sql == "" {
        if !cfg.Quiet { fmt.Fprintf(os.Stderr, "the migrations in %s (%d) produce the schema the YAML describes\n", cfg.MigrationsDir, applied) }
        return strict.err(nil)
    }
    if !cfg.Quiet { fmt.Fprintf(os.Stderr, "the migrations in %s (%d) do not produce the schema the YAML describes; the SQL on stdout is what is missing\n", cfg.MigrationsDir, applied) }
    return strict.err(&exitCodeError{code: 2})
}
