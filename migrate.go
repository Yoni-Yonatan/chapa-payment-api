package main

import (
	"context"
	"embed"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationFS carries the SQL files into the binary. Ship the binary and the
// migrations travel with it: no file system access needed at runtime, and no way
// for a deployed binary to run a migration you did not review in git.
//
//go:embed migrations/*.sql
var migrationFS embed.FS

// migrationLockKey is an arbitrary constant used with pg_advisory_lock. Two
// servers starting at the same moment would otherwise both try to create the
// same tables; the advisory lock makes them queue instead of collide. The
// number itself is meaningless, it only has to be the same in every process.
const migrationLockKey int64 = 0x6368617061706179 // "chapapay"

// RunMigrations applies every migration file that has not been applied yet and
// reports how many it ran. It is safe to call on every startup:
//
//   - one session holds pg_advisory_lock(migrationLockKey) for the whole run,
//     so two servers starting together cannot apply the same file twice;
//   - each file runs inside a transaction together with the row that records
//     it, so a file either lands completely or not at all;
//   - applied versions live in schema_migrations, so a restart skips them.
func RunMigrations(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return 0, fmt.Errorf("could not get a connection for migrations: %w", err)
	}
	defer conn.Release()

	// The lock lives on THIS session, so we must keep using this one connection
	// for the whole run (that is why we hold a *pgxpool.Conn, not the pool).
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockKey); err != nil {
		return 0, fmt.Errorf("could not take the migration lock: %w", err)
	}
	defer func() {
		// Best effort: the lock is also released when the session ends.
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrationLockKey)
	}()

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    bigint      NOT NULL,
			name       text        NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT schema_migrations_pkey PRIMARY KEY (version)
		)`); err != nil {
		return 0, fmt.Errorf("could not create schema_migrations: %w", err)
	}

	applied, err := appliedVersions(ctx, conn)
	if err != nil {
		return 0, err
	}

	files, err := migrationFiles()
	if err != nil {
		return 0, err
	}

	count := 0
	for _, f := range files {
		if applied[f.version] {
			continue
		}
		if err := applyMigration(ctx, conn, f); err != nil {
			return count, err
		}
		log.Printf("migrations: applied %s", f.name)
		count++
	}

	return count, nil
}

// applyMigration runs one file and records it, both inside one transaction, so
// a failure leaves neither the schema nor schema_migrations half-changed.
func applyMigration(ctx context.Context, conn *pgxpool.Conn, f migrationFile) error {
	sql, err := migrationFS.ReadFile("migrations/" + f.name)
	if err != nil {
		return fmt.Errorf("could not read %s: %w", f.name, err)
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("could not start a transaction for %s: %w", f.name, err)
	}
	// Roll back unless the commit below happened; a rollback after a successful
	// commit is a harmless no-op, so this needs no extra bookkeeping.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if _, err := tx.Exec(ctx, string(sql)); err != nil {
		return fmt.Errorf("migration %s failed: %w", f.name, err)
	}
	if _, err := tx.Exec(ctx,
		"INSERT INTO schema_migrations (version, name) VALUES ($1, $2)",
		f.version, f.name); err != nil {
		return fmt.Errorf("could not record migration %s: %w", f.name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("could not commit migration %s: %w", f.name, err)
	}
	return nil
}

// appliedVersions reads the set of versions already recorded.
func appliedVersions(ctx context.Context, conn *pgxpool.Conn) (map[int64]bool, error) {
	rows, err := conn.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("could not read schema_migrations: %w", err)
	}
	defer rows.Close()

	applied := map[int64]bool{}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, fmt.Errorf("could not read schema_migrations: %w", err)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("could not read schema_migrations: %w", err)
	}
	return applied, nil
}

// migrationFile is one embedded file, identified by the number at the start of
// its name: "0001_init.sql" -> version 1.
type migrationFile struct {
	version int64
	name    string
}

// migrationFiles lists the embedded migrations in version order. The version
// comes from the file name, so ordering does not depend on the directory
// listing order.
func migrationFiles() ([]migrationFile, error) {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, fmt.Errorf("could not list migrations: %w", err)
	}

	files := make([]migrationFile, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		prefix, _, found := strings.Cut(name, "_")
		if !found {
			return nil, fmt.Errorf("migration %s: expected a name like 0001_init.sql", name)
		}
		version, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("migration %s: %q is not a version number: %w", name, prefix, err)
		}
		files = append(files, migrationFile{version: version, name: name})
	}

	sort.Slice(files, func(i, j int) bool {
		if files[i].version != files[j].version {
			return files[i].version < files[j].version
		}
		return files[i].name < files[j].name
	})

	// Two files with the same number would be applied in an arbitrary order,
	// which is worse than refusing to start.
	for i := 1; i < len(files); i++ {
		if files[i].version == files[i-1].version {
			return nil, fmt.Errorf("migrations %s and %s have the same version number", files[i-1].name, files[i].name)
		}
	}

	return files, nil
}
