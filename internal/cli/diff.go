package cli

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "os"
    "path/filepath"
    "strings"

    "github.com/jackc/pgx/v5/pgxpool"
    "github.com/spf13/cobra"

    "github.com/suprbdev/pgy/internal/db"
    "github.com/suprbdev/pgy/internal/diff"
    "github.com/suprbdev/pgy/internal/group"
    "github.com/suprbdev/pgy/internal/schema"
    "github.com/suprbdev/pgy/internal/validate"
)

func cmdDiff() *cobra.Command {
    var unsafe bool
    var prune bool
    var jsonOut bool
    var fromEmpty bool
    var split string
    var noWarnings bool
    var strictExpressions bool
    c := &cobra.Command{
        Use:   "diff",
        Short: "Generate SQL diff between YAML schema and live DB",
        Long: `Generate SQL diff between YAML schema and live DB.

Statements that lock or rewrite an existing table (an index built without
concurrently, a foreign key or check added validated or enforced in one step,
SET NOT NULL, a rewriting type change, SET EXPRESSION, SET LOGGED/UNLOGGED, an
added column whose value is computed per row) are reported on stderr. Use
--no-warnings to silence them. The schema files are checked as pgy validate
checks them, and an error there fails the diff: it is printed on stderr, and
nothing is written.

Declared expressions (defaults, checks, index expressions and predicates,
policies, triggers and the like) are compared as text, and through the server
where the text differs or matches only because a cast or a schema was left
out on one side. --strict-expressions, or policy.strict_expressions in the
config, compares every one through the server. Declared types of columns,
composite attributes and domains are compared through the server where the
text differs (numeric(10) is the stored numeric(10,0)).

With --buffer - the SQL is printed to stdout instead of written to the
buffer file, and status messages go to stderr.

Exit codes:
  0  No changes detected (schema matches live DB)
  2  Changes detected and written to the buffer file or stdout (not an error)
  1  Errors in the schema files, or an unexpected error`,
        Args: cobra.NoArgs,
        RunE: func(cmd *cobra.Command, args []string) error {
            ctx := cmd.Context()
            cfg := FromContext(ctx)
            if prune && !unsafe {
                return fmt.Errorf("--prune drops objects and requires --unsafe")
            }
            toStdout := cfg.BufferPath == "-"
            if toStdout && (jsonOut || cfg.JSON) {
                return fmt.Errorf("--buffer - prints the SQL to stdout and cannot be combined with --json")
            }
            migSchema, migTable := cfg.migrationsTable()
            if cfg.Strict && cfg.ForbidUnsafe && (unsafe || prune) {
                return fmt.Errorf("--strict refuses --unsafe and --prune (set ci.forbid_unsafe: false in the config to allow them)")
            }
            strict := &strictFindings{}
            opts := diff.Options{Unsafe: unsafe, Prune: prune, MigrationsTable: migSchema + "." + migTable, PublicGrants: cfg.Migrate.PublicGrants, KeepExtensions: cfg.KeepExtensions, External: cfg.External}
            schemaPaths, err := schemaFiles(cfg)
            if err != nil {
                return err
            }
            loading := startSchemaLoad(schemaPaths, cfg.External)
            var conn interface{ Close() }
            var pool *pgxpool.Pool
            var live *diff.Live
            if fromEmpty || cfg.DSN == "" {
                if !fromEmpty {
                    return fmt.Errorf("--dsn or PGY_DSN is required (or use --from-empty)")
                }
                live = &diff.Live{
                    Schemas: map[string]bool{}, 
                    Tables: map[string]*diff.LiveTable{},
                    Types: map[string]bool{},
                    Functions: map[string]bool{},
                    Extensions: map[string]bool{},
                    Offline: true,
                }
            } else {
                p, err2 := db.Connect(ctx, cfg.DSN)
                if err2 != nil {
                    return err2
                }
                pool = p
                conn = pool
                defer conn.Close()
                live, err = diff.Introspect(ctx, pool)
                if err != nil {
                    return err
                }
            }

            compiled, validated, err := loading.wait()
            if err != nil {
                if _, ok := AsExitCode(err); ok { cmd.SilenceUsage = true }
                return err
            }
            for _, is := range validated {
                if cfg.failsOn("validate") { strict.add("validate", is.String()) }
            }
            if !cfg.Policy.Empty() {
                for _, is := range validate.CheckPolicy(compiled, cfg.Policy) {
                    if !noWarnings { fmt.Fprintln(os.Stderr, "warning:", is.String()) }
                    if cfg.failsOn("policy") { strict.add("policy", is.String()) }
                }
            }
            if pool != nil {
                everyExpression := strictExpressions || !cmd.Flags().Changed("strict-expressions") && cfg.Migrate.StrictExpressions
                if err := introspectDeclared(ctx, pool, live, compiled, opts, everyExpression, noWarnings); err != nil {
                    return err
                }
            }
            var steps []group.Step
            var plan *diff.PlanDiff
            makePlan := func() error {
                if split == "" {
                    planner := diff.PlanReportingUnsafe
                    if fromEmpty { planner = diff.PlanWith }
                    plan = planner(live, compiled, opts)
                    return nil
                }
                g, err := group.Split(schemaPaths, split)
                if err != nil {
                    return err
                }
                if steps, err = group.Plan(live, schemaPaths, g, opts); err != nil {
                    return err
                }
                if extra := diff.UnsafeOnly(liveOrNil(live, fromEmpty), compiled, opts); len(extra) > 0 {
                    if len(steps) == 0 { steps = append(steps, group.Step{Plan: &diff.PlanDiff{}}) }
                    last := steps[len(steps)-1].Plan
                    last.Warnings = append(last.Warnings, extra...)
                }
                return nil
            }
            if err := makePlan(); err != nil {
                return err
            }
            var sql string
            var summary any
            groups := 0
            if split != "" {
                sql = group.Render(steps)
                summary = splitSummary(steps)
                for _, s := range steps {
                    if s.Name != "" || len(s.Plan.Creates)+len(s.Plan.Alters)+len(s.Plan.Drops)+len(s.Plan.Concurrent)+len(s.Plan.Prelude)+len(s.Plan.ExtensionUpdates) > 0 { groups++ }
                    if noWarnings { continue }
                    for _, w := range capUnsafe(s.Plan.Warnings) {
                        if s.Name == "" { fmt.Fprintln(os.Stderr, "warning:", w.Message) } else { fmt.Fprintf(os.Stderr, "warning: [%s] %s\n", s.Name, w.Message) }
                    }
                }
                for _, s := range steps {
                    for _, w := range s.Plan.Warnings {
                        if cfg.failsOn(w.Kind) { strict.add(w.Kind, w.Message) }
                    }
                    cfg.indexPolicy(s.Plan.Warnings, strict, noWarnings)
                }
            } else {
                sql = renderPlan(plan)
                s := map[string]any{}
                for k, v := range plan.Summary() { s[k] = v }
                if len(plan.Warnings) > 0 { s["warnings"] = plan.Warnings }
                summary = s
                if !noWarnings {
                    for _, w := range capUnsafe(plan.Warnings) { fmt.Fprintln(os.Stderr, "warning:", w.Message) }
                }
                for _, w := range plan.Warnings {
                    if cfg.failsOn(w.Kind) { strict.add(w.Kind, w.Message) }
                }
                cfg.indexPolicy(plan.Warnings, strict, noWarnings)
            }

            if jsonOut || cfg.JSON {
                enc := json.NewEncoder(os.Stdout)
                enc.SetIndent("", "  ")
                _ = enc.Encode(summary)
            }

            if toStdout {
                if len(sql) == 0 {
                    if !cfg.Quiet { fmt.Fprintln(os.Stderr, "no changes detected") }
                    return strict.err(nil)
                }
                if _, err := os.Stdout.WriteString(sql); err != nil { return err }
                return strict.err(&exitCodeError{code: 2})
            }
            if len(sql) == 0 {
                if err := os.Remove(cfg.BufferPath); err != nil && !os.IsNotExist(err) {
                    return err
                }
                if !cfg.Quiet {
                    fmt.Println("no changes detected")
                }
                return strict.err(nil)
            }
            if err := os.WriteFile(cfg.BufferPath, []byte(sql), 0o644); err != nil {
                return err
            }
            if !cfg.Quiet {
                if split != "" {
                    fmt.Printf("wrote diff to %s (%d bytes, %d groups)\n", cfg.BufferPath, len(sql), groups)
                } else {
                    fmt.Printf("wrote diff to %s (%d bytes)\n", cfg.BufferPath, len(sql))
                }
            }
            // exit code 2 for pending changes
            return strict.err(&exitCodeError{code: 2})
        },
    }
    c.Flags().BoolVar(&unsafe, "unsafe", false, "Allow destructive changes (drops/alters)")
    c.Flags().BoolVar(&prune, "prune", false, "With --unsafe: drop tables, views, functions, types, sequences, indexes, constraints and triggers that the YAML no longer declares, in every schema it declares objects in, and the extensions there that a present extensions block does not list (except those in the config's prune.keep_extensions), leaving alone what the config's external: block lists. Run it with ALL schema files: objects declared only in files left out are dropped")
    c.Flags().BoolVar(&jsonOut, "json", false, "Output machine-readable diff summary")
    c.Flags().BoolVar(&noWarnings, "no-warnings", false, "Do not report schema problems or statements that lock or rewrite existing tables")
    c.Flags().BoolVar(&fromEmpty, "from-empty", false, "Generate diff from an empty database (no DSN required)")
    c.Flags().BoolVar(&strictExpressions, "strict-expressions", false, "Compare every declared expression (defaults, checks, index expressions and predicates, policies, triggers, domain and argument defaults) through the server, also those that match as text; catches what the text comparison hides beyond casts and schemas, such as other parentheses. Costs a temporary copy of every table that declares one: about 2 s per diff for 1000 tables, against 0.5 s without it (default: the config's policy.strict_expressions)")
    c.Flags().StringVar(&split, "split", "", "Split the diff into one migration group per schema file (file) or directory (dir), ordered by dependencies")
    c.Flags().Lookup("split").NoOptDefVal = group.ModeFile
    return c
}

// schemaLoad is the validation and the merge of the schema files, which run
// while the caller introspects the database.
type schemaLoad struct {
    external *schema.External
    issues   chan []validate.Issue
    merged   chan mergedSchema
}

type mergedSchema struct {
    db  *schema.Database
    err error
}

// startSchemaLoad starts validating and merging the schema files at paths.
func startSchemaLoad(paths []string, external *schema.External) *schemaLoad {
    l := &schemaLoad{external: external, issues: make(chan []validate.Issue, 1), merged: make(chan mergedSchema, 1)}
    go func() { l.issues <- validate.FilesWith(paths, external) }()
    go func() {
        d, err := schema.LoadAndMerge(paths)
        l.merged <- mergedSchema{d, err}
    }()
    return l
}

// wait returns the merged schema and its validation findings. When one of
// them is an error it prints the errors on stderr and returns an
// *exitCodeError with code 1. A dependsOn cycle, with which a plan's order
// would not be dependency-correct, is an error too.
func (l *schemaLoad) wait() (*schema.Database, []validate.Issue, error) {
    issues := <-l.issues
    if validate.HasErrors(issues) {
        for _, is := range issues {
            if is.Severity == validate.Error { fmt.Fprintln(os.Stderr, is.String()) }
        }
        return nil, issues, &exitCodeError{code: 1}
    }
    m := <-l.merged
    if m.err != nil { return nil, issues, m.err }
    m.db.External = l.external
    if _, err := schema.TopologicalSort(m.db); err != nil { return nil, issues, err }
    return m.db, issues, nil
}

// introspectDeclared adds to live, as diff.Introspect returned it, what
// planning compiled needs besides: column types, extensions, settings, data
// rows, and the views and expressions compared through the server (every
// expression with everyExpression). What could not be compared that way is
// reported on stderr unless noWarnings is set.
func introspectDeclared(ctx context.Context, pool *pgxpool.Pool, live *diff.Live, compiled *schema.Database, opts diff.Options, everyExpression, noWarnings bool) error {
    if err := diff.IntrospectColumnTypes(ctx, pool, live, compiled); err != nil {
        return err
    }
    if err := diff.IntrospectExtensions(ctx, pool, live, compiled, opts); err != nil {
        return err
    }
    if err := diff.IntrospectSettings(ctx, pool, live, compiled); err != nil {
        return err
    }
    if err := diff.ProbeExtensionObjects(ctx, pool, live, compiled, opts); err != nil && !noWarnings {
        fmt.Fprintf(os.Stderr, "warning: the extensions this plan creates could not be created in a transaction that is rolled back, so what they create is unknown to the plan, which drops and creates again the policies and triggers the YAML declares on their tables, and creates a table the YAML declares with columns: %v\n", err)
    }
    if err := diff.IntrospectDataWith(ctx, pool, live, compiled, opts); err != nil {
        return err
    }
    var denied []*diff.DeniedError
    notDenied := func(err error) error {
        var d *diff.DeniedError
        if errors.As(err, &d) { denied = append(denied, d); return nil }
        return err
    }
    if err := notDenied(diff.ProbeViews(ctx, pool, live, compiled)); err != nil && !noWarnings {
        fmt.Fprintf(os.Stderr, "warning: views and materialized views were not compared with the YAML, so their queries are left as they are: %v\n", err)
    }
    probe := diff.ProbeExpressions
    if everyExpression { probe = diff.ProbeEveryExpression }
    if err := notDenied(probe(ctx, pool, live, compiled)); err != nil && !noWarnings {
        fmt.Fprintf(os.Stderr, "warning: expressions and types were compared as text only, so one PostgreSQL stores the same way as the YAML may be reported as changed, and an expression that differs only in a cast or a schema as unchanged: %v\n", err)
    }
    if d := diff.JoinDenied(denied...); d != nil && !noWarnings {
        fmt.Fprintf(os.Stderr, "warning: the role lacks a privilege to compare these with the YAML through the server (%s), so they were compared as text, where an expression or a type PostgreSQL stores in another spelling may be reported as changed and a view or materialized view is left as it is: %s\n", d.Reason, deniedObjects(d.Objects))
    }
    return nil
}

// renderPlan returns the SQL of plan, marked up for pgy commit when parts
// of it need migrations of their own.
func renderPlan(plan *diff.PlanDiff) string {
    if len(plan.Concurrent)+len(plan.Prelude)+len(plan.ExtensionUpdates) > 0 {
        return group.Render([]group.Step{{Plan: plan}})
    }
    return diff.Render(plan)
}

// schemaFiles returns the schema files cfg names or discovered under its
// schema root (see resolveSchemaPaths), and an error when there are none:
// the schema root does not exist or holds no YAML file, which would
// otherwise compare the database with an empty schema. A project whose
// schema is empty on purpose keeps a file holding {}.
func schemaFiles(cfg *GlobalConfig) ([]string, error) {
    paths, err := resolveSchemaPaths(cfg.SchemaRoot, cfg.Schemas)
    if err != nil || len(paths) > 0 { return paths, err }
    root := cfg.SchemaRoot
    if root == "" { root = "." }
    if _, err := os.Stat(root); err != nil {
        if os.IsNotExist(err) { return nil, fmt.Errorf("schema root %s does not exist; point --schema-root, PGY_SCHEMA_ROOT or schema_root in the config at the directory with the YAML files", root) }
        return nil, err
    }
    return nil, fmt.Errorf("no schema files found under %s; a schema without objects needs a YAML file too, such as one that holds {}", root)
}

func resolveSchemaPaths(root string, schemas []string) ([]string, error) {
    out := make([]string, 0, len(schemas))
    for _, s := range schemas {
        p := s
        if !filepath.IsAbs(p) {
            p = filepath.Join(root, s)
        }
        if _, err := os.Stat(p); err != nil {
            if os.IsNotExist(err) {
                return nil, fmt.Errorf("schema file not found: %s", p)
            }
            return nil, err
        }
        out = append(out, p)
    }
    return out, nil
}

func splitSummary(steps []group.Step) map[string]any {
    total := map[string]int{"creates": 0, "alters": 0, "drops": 0}
    groups := make([]map[string]any, 0, len(steps))
    for _, s := range steps {
        g := map[string]any{"name": s.Name}
        for k, v := range s.Plan.Summary() {
            g[k] = v
            total[k] += v
        }
        if len(s.Plan.Warnings) > 0 { g["warnings"] = s.Plan.Warnings }
        groups = append(groups, g)
    }
    out := map[string]any{"groups": groups}
    for k, v := range total {
        out[k] = v
    }
    return out
}

type exitCodeError struct{ code int }

func (e *exitCodeError) Error() string { return fmt.Sprintf("exit %d", e.code) }



func liveOrNil(live *diff.Live, fromEmpty bool) *diff.Live {
    if fromEmpty { return nil }
    return live
}

// maxDeniedObjects is how many objects the warning about comparisons the
// role lacks a privilege for names before it counts the rest.
const maxDeniedObjects = 10

// deniedObjects lists objects for that warning.
func deniedObjects(objects []string) string {
    if len(objects) <= maxDeniedObjects { return strings.Join(objects, ", ") }
    return fmt.Sprintf("%s and %d more", strings.Join(objects[:maxDeniedObjects], ", "), len(objects)-maxDeniedObjects)
}

// maxUnsafeWarnings is how many "needs --unsafe" warnings pgy diff prints
// before summarising the rest.
const maxUnsafeWarnings = 20

// capUnsafe keeps the first maxUnsafeWarnings warnings of kind unsafe in ws
// and replaces the rest with one that counts them. --json and --strict see
// them all.
func capUnsafe(ws []diff.Warning) []diff.Warning {
    out, n := []diff.Warning{}, 0
    for _, w := range ws {
        if w.Kind == "unsafe" {
            if n++; n > maxUnsafeWarnings { continue }
        }
        out = append(out, w)
    }
    if n > maxUnsafeWarnings {
        out = append(out, diff.Warning{Kind: "unsafe", Message: fmt.Sprintf("and %d more statements that need --unsafe; pgy diff --unsafe shows them", n-maxUnsafeWarnings)})
    }
    return out
}
