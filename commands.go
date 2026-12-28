package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The two maintenance modes. They are flags on this program (not separate
// commands) on purpose: the migration files are embedded in THIS binary and the
// import uses the same Payment struct and INSERT as the server, so there is
// exactly one copy of the SQL and no second program to keep in step.
//
//	go run . -migrate                     apply pending migrations, then exit
//	go run . -import-json payments.json   import the old JSON file, then exit
//
// Neither starts the HTTP server, and neither needs the Chapa keys: they only
// need DATABASE_URL.
func runDatabaseCommand(cfg Config, migrateOnly bool, importPath string) error {
	// Generous timeout: a first migration on a cold database, or a large import,
	// is slower than a request.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool, err := NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("database is unreachable: %w", err)
	}
	defer pool.Close()
	log.Printf("database: connected to %s", DatabaseTarget(cfg.DatabaseURL))

	// Both modes ensure the schema first, so -import-json cannot run before the
	// tables exist.
	applied, err := RunMigrations(ctx, pool)
	if err != nil {
		return fmt.Errorf("migrations failed: %w", err)
	}
	if applied > 0 {
		log.Printf("migrations: applied %d, schema is now up to date", applied)
	} else {
		log.Printf("migrations: none pending, schema is up to date")
	}

	if migrateOnly {
		return nil
	}
	return importJSON(ctx, pool, importPath)
}

// importJSON reads the old payments JSON file and stores the rows the database
// does not have yet.
//
// The rules it must keep:
//   - it only READS the file. os.ReadFile cannot modify, rename or delete it, and
//     nothing else here touches the path;
//   - it is safe to run twice: an already stored reference is counted as skipped,
//     not as an error (INSERT ... ON CONFLICT (reference) DO NOTHING);
//   - it reports how many rows it imported and how many it skipped;
//   - it runs in ONE transaction, so a bad row leaves the database untouched
//     instead of half imported.
func importJSON(ctx context.Context, pool *pgxpool.Pool, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("could not read %s: %w", path, err)
	}

	var payments []Payment
	if err := json.Unmarshal(data, &payments); err != nil {
		return fmt.Errorf("%s is not a payments JSON array: %w", path, err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	// Same columns and same value order as a normal Create, plus "do nothing if
	// this reference is already there" - that is what makes a second run safe.
	insert := insertPaymentSQL() + " ON CONFLICT (reference) DO NOTHING"

	imported, skipped := 0, 0
	for _, p := range payments {
		tag, err := tx.Exec(ctx, insert, paymentValues(&p)...)
		if err != nil {
			return fmt.Errorf("could not import %s: %w", p.Reference, err)
		}
		if tag.RowsAffected() == 1 {
			imported++
			continue
		}
		// 0 rows affected: the reference was already in the table.
		skipped++
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	log.Printf("import: %s -> %d imported, %d skipped (already present), %d rows in the file",
		path, imported, skipped, len(payments))
	log.Printf("import: the file was only read; it is unchanged and can be kept as a backup")
	return nil
}
