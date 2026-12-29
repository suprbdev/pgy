package db

import (
    "context"
    "crypto/rand"
    "encoding/hex"
    "fmt"
    "time"

    "github.com/jackc/pgx/v5/pgxpool"
)

// dropTimeout bounds how long dropping a scratch database may take.
const dropTimeout = 30 * time.Second

// ScratchDatabase is a database CreateScratchDatabase created.
type ScratchDatabase struct {
    Name  string
    Pool  *pgxpool.Pool // connections to the database
    admin *pgxpool.Pool
}

// CreateScratchDatabase creates a database with a random name starting with
// prefix, from template0, on the server dsn connects to, and connects to it
// with the other settings of dsn. The role needs CREATEDB. The caller must
// call Drop.
func CreateScratchDatabase(ctx context.Context, dsn, prefix string) (*ScratchDatabase, error) {
    suffix := make([]byte, 8)
    if _, err := rand.Read(suffix); err != nil { return nil, err }
    admin, err := Connect(ctx, dsn)
    if err != nil { return nil, err }
    s := &ScratchDatabase{Name: prefix + hex.EncodeToString(suffix), admin: admin}
    if _, err := admin.Exec(ctx, "create database "+pqIdent(s.Name)+" template template0"); err != nil {
        if dropErr := s.Drop(ctx); dropErr != nil { return nil, fmt.Errorf("create a scratch database: %w (%v)", err, dropErr) }
        return nil, fmt.Errorf("create a scratch database: %w", err)
    }
    cfg := admin.Config()
    cfg.ConnConfig.Database = s.Name
    pool, err := pgxpool.NewWithConfig(ctx, cfg)
    if err == nil {
        s.Pool = pool
        err = pool.Ping(ctx)
    }
    if err != nil {
        if dropErr := s.Drop(ctx); dropErr != nil { return nil, fmt.Errorf("%w (%v)", err, dropErr) }
        return nil, err
    }
    return s, nil
}

// Drop closes the connections to the database and drops it, also when ctx
// is cancelled. Its error names the database left behind.
func (s *ScratchDatabase) Drop(ctx context.Context) error {
    ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dropTimeout)
    defer cancel()
    defer s.admin.Close()
    if s.Pool != nil { s.Pool.Close() }
    if _, err := s.admin.Exec(ctx, "drop database if exists "+pqIdent(s.Name)+" with (force)"); err != nil {
        return fmt.Errorf("scratch database %s was not dropped: %w", s.Name, err)
    }
    return nil
}

// FirstObject describes one object the database holds, such as "table
// app.users", or returns "" when it is empty: it has no schema besides
// public and no relation, routine or type. What extensions own, and the
// extensions themselves, don't count.
func FirstObject(ctx context.Context, pool *pgxpool.Pool) (string, error) {
    var found string
    err := pool.QueryRow(ctx, `
        with ns as (
            select oid, nspname from pg_catalog.pg_namespace
            where nspname !~ '^pg_' and nspname <> 'information_schema'
        ), objects as (
            select 1 as rank, 'pg_catalog.pg_class'::regclass as classid, c.oid, 'relation' as kind, n.nspname || '.' || c.relname as name
            from pg_catalog.pg_class c join ns n on n.oid = c.relnamespace
            where c.relkind in ('r', 'p', 'v', 'm', 'S', 'f', 'c')
            union all
            select 2, 'pg_catalog.pg_proc'::regclass, p.oid, 'routine', n.nspname || '.' || p.proname
            from pg_catalog.pg_proc p join ns n on n.oid = p.pronamespace
            union all
            select 3, 'pg_catalog.pg_type'::regclass, t.oid, 'type', n.nspname || '.' || t.typname
            from pg_catalog.pg_type t join ns n on n.oid = t.typnamespace
            where t.typtype in ('b', 'd', 'e', 'r') and not exists (select from pg_catalog.pg_type e where e.typarray = t.oid)
            union all
            select 4, 'pg_catalog.pg_namespace'::regclass, n.oid, 'schema', n.nspname
            from ns n where n.nspname <> 'public'
        )
        select coalesce((
            select o.kind || ' ' || o.name from objects o
            where not exists (select from pg_catalog.pg_depend d
                              where d.classid = o.classid and d.objid = o.oid and d.deptype = 'e')
            order by o.rank, o.name limit 1), '')`).Scan(&found)
    return found, err
}
