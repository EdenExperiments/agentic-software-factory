// Package migrations manages Slice 2+ PostgreSQL schema, River queue, and
// mechanical 3-role isolation setup via goose and rivermigrate.
package migrations

// BootstrapRolesSQL returns the idempotent PostgreSQL initialization SQL
// matching deploy/postgres/init/01-roles-and-schemas.sql for test harnesses
// and local CLI database setup.
func BootstrapRolesSQL() string {
	return bootstrapRolesSQL
}

const bootstrapRolesSQL = `-- Mechanical 3-schema PostgreSQL isolation:
--   - migrator_role: owns schemas (factory, review, ops) and runs DDL + River migrations via factoryd migrate
--   - factory_role:  DML-only runtime access to factory.*
--   - review_role:   DML-only runtime access to review.*
--   - ops_role:      DML-only runtime access to ops.*
--
-- Zero cross-schema access and zero DDL rights for runtime roles.

-- 1. Create roles (idempotent for local re-runs if needed)
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'migrator_role') THEN
        CREATE ROLE migrator_role WITH NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT LOGIN PASSWORD 'migrator_local_dev';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'factory_role') THEN
        CREATE ROLE factory_role WITH NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT LOGIN PASSWORD 'factory_local_dev';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'review_role') THEN
        CREATE ROLE review_role WITH NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT LOGIN PASSWORD 'review_local_dev';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'ops_role') THEN
        CREATE ROLE ops_role WITH NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT LOGIN PASSWORD 'ops_local_dev';
    END IF;
END
$$;

-- 2. Harden public schema: prevent unprivileged object creation
REVOKE CREATE ON SCHEMA public FROM PUBLIC;

-- 3. Create isolated schemas owned by migrator_role
CREATE SCHEMA IF NOT EXISTS factory AUTHORIZATION migrator_role;
CREATE SCHEMA IF NOT EXISTS review AUTHORIZATION migrator_role;
CREATE SCHEMA IF NOT EXISTS ops AUTHORIZATION migrator_role;

-- 4. Lock down default PUBLIC access on isolated schemas
REVOKE ALL ON SCHEMA factory FROM PUBLIC;
REVOKE ALL ON SCHEMA review FROM PUBLIC;
REVOKE ALL ON SCHEMA ops FROM PUBLIC;

-- 5. Grant strictly schema-scoped USAGE (no CREATE / DDL) to each runtime role
GRANT USAGE ON SCHEMA factory TO factory_role;
GRANT USAGE ON SCHEMA review TO review_role;
GRANT USAGE ON SCHEMA ops TO ops_role;

-- 6. Default DML-only privileges for objects created by migrator_role
ALTER DEFAULT PRIVILEGES FOR ROLE migrator_role IN SCHEMA factory
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO factory_role;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator_role IN SCHEMA factory
    GRANT USAGE, SELECT ON SEQUENCES TO factory_role;

ALTER DEFAULT PRIVILEGES FOR ROLE migrator_role IN SCHEMA review
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO review_role;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator_role IN SCHEMA review
    GRANT USAGE, SELECT ON SEQUENCES TO review_role;

ALTER DEFAULT PRIVILEGES FOR ROLE migrator_role IN SCHEMA ops
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO ops_role;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator_role IN SCHEMA ops
    GRANT USAGE, SELECT ON SEQUENCES TO ops_role;
`
