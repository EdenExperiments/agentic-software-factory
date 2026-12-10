package migrations

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

//go:embed sql/*.sql
var embeddedSQL embed.FS

const gooseVersionTable = "factory.goose_db_version"

const postMigrationGrantsSQL = `
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'factory_role') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA factory TO factory_role;
        GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA factory TO factory_role;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'review_role') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA review TO review_role;
        GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA review TO review_role;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'ops_role') THEN
        GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ops TO ops_role;
        GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ops TO ops_role;
    END IF;
END
$$;
`

// MigrateAll connects with migratorDSN (typically migrator_role) and applies
// all embedded goose DDL migrations, River migrations for the factory and
// review schemas, and post-migration DML-only grants for the runtime roles.
func MigrateAll(ctx context.Context, migratorDSN string) error {
	if strings.TrimSpace(migratorDSN) == "" {
		return errors.New("migrator DSN must not be empty")
	}
	pool, err := pgxpool.New(ctx, migratorDSN)
	if err != nil {
		return fmt.Errorf("create migrator pool: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database as migrator: %w", err)
	}
	return MigratePool(ctx, pool)
}

// MigratePool applies all embedded goose DDL migrations, River migrations for
// the factory and review schemas, and post-migration DML grants using pool.
func MigratePool(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("migrator pool must not be nil")
	}
	if err := runGooseMigrations(ctx, pool); err != nil {
		return err
	}
	if err := runRiverMigrations(ctx, pool, "factory"); err != nil {
		return err
	}
	if err := runRiverMigrations(ctx, pool, "review"); err != nil {
		return err
	}
	if err := applyPostMigrationGrants(ctx, pool); err != nil {
		return err
	}
	return nil
}

func runGooseMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	subFS, err := fs.Sub(embeddedSQL, "sql")
	if err != nil {
		return fmt.Errorf("open embedded sql filesystem: %w", err)
	}

	sqlDB := stdlib.OpenDBFromPool(pool)
	provider, err := goose.NewProvider(
		goose.DialectPostgres,
		sqlDB,
		subFS,
		goose.WithTableName(gooseVersionTable),
		goose.WithDisableGlobalRegistry(true),
	)
	if err != nil {
		_ = sqlDB.Close()
		return fmt.Errorf("create goose provider: %w", err)
	}
	defer func() { _ = provider.Close() }()

	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply goose migrations: %w", err)
	}
	return nil
}

func runRiverMigrations(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	migrator, err := rivermigrate.New(riverpgxv5.New(pool), &rivermigrate.Config{
		Schema: schema,
	})
	if err != nil {
		return fmt.Errorf("create river migrator for schema %q: %w", schema, err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("apply river migrations for schema %q: %w", schema, err)
	}
	return nil
}

func applyPostMigrationGrants(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, postMigrationGrantsSQL); err != nil {
		return fmt.Errorf("apply post-migration DML grants: %w", err)
	}
	return nil
}
