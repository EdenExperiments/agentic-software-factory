package durable

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Canonical runtime PostgreSQL schemas and DML-only role names.
const (
	SchemaFactory = "factory"
	SchemaReview  = "review"
	SchemaOps     = "ops"

	RoleFactory = "factory_role"
	RoleReview  = "review_role"
	RoleOps     = "ops_role"
)

// IsValidRuntimeSchema reports whether searchPath is one of the 3 isolated runtime schemas.
func IsValidRuntimeSchema(searchPath string) bool {
	switch searchPath {
	case SchemaFactory, SchemaReview, SchemaOps:
		return true
	default:
		return false
	}
}

// OpenRolePool opens a pgxpool.Pool pinned to searchPath ("factory", "review", or "ops")
// and verifies connectivity with Ping before returning.
func OpenRolePool(ctx context.Context, dsn, searchPath string) (*pgxpool.Pool, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("database DSN must not be empty")
	}
	if !IsValidRuntimeSchema(searchPath) {
		return nil, fmt.Errorf("invalid runtime schema %q: must be factory, review, or ops", searchPath)
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse %s pool config: %w", searchPath, err)
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = searchPath

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open %s pool: %w", searchPath, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping %s pool: %w", searchPath, err)
	}
	return pool, nil
}

// OpenFactoryPool opens a runtime pool scoped to the factory schema (factory_role).
func OpenFactoryPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return OpenRolePool(ctx, dsn, SchemaFactory)
}

// OpenReviewPool opens a runtime pool scoped to the review schema (review_role).
func OpenReviewPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return OpenRolePool(ctx, dsn, SchemaReview)
}

// OpenOpsPool opens a runtime pool scoped to the ops schema (ops_role).
func OpenOpsPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return OpenRolePool(ctx, dsn, SchemaOps)
}
