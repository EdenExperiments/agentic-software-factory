package ops_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/migrations"
)

var sharedPG struct {
	hostPort    string
	adminDSN    string
	migratorDSN string
	factoryDSN  string
	reviewDSN   string
	opsDSN      string
}

var testIDSeq atomic.Uint64

func TestMain(m *testing.M) {
	os.Exit(runWithSharedPostgres(m))
}

func runWithSharedPostgres(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	adminCred := localDevCred("postgres")
	pgContainer, err := postgres.Run(
		ctx,
		"postgres:17-alpine",
		postgres.WithDatabase("factory"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword(adminCred),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "start postgres:17-alpine container: %v\n", err)
		return 1
	}
	defer func() {
		if termErr := testcontainers.TerminateContainer(pgContainer); termErr != nil {
			_, _ = fmt.Fprintf(os.Stderr, "terminate postgres container: %v\n", termErr)
		}
	}()

	endpoint, err := pgContainer.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "resolve postgres endpoint: %v\n", err)
		return 1
	}

	sharedPG.hostPort = endpoint
	sharedPG.adminDSN = buildRoleDSN(endpoint, "postgres", adminCred, "")
	sharedPG.migratorDSN = buildRoleDSN(endpoint, "migrator_role", localDevCred("migrator"), "")
	sharedPG.factoryDSN = buildRoleDSN(endpoint, durable.RoleFactory, localDevCred("factory"), durable.SchemaFactory)
	sharedPG.reviewDSN = buildRoleDSN(endpoint, durable.RoleReview, localDevCred("review"), durable.SchemaReview)
	sharedPG.opsDSN = buildRoleDSN(endpoint, durable.RoleOps, localDevCred("ops"), durable.SchemaOps)

	if err := bootstrapAndMigrate(ctx); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "bootstrap and migrate test database: %v\n", err)
		return 1
	}
	return m.Run()
}

func bootstrapAndMigrate(ctx context.Context) error {
	adminPool, err := pgxpool.New(ctx, sharedPG.adminDSN)
	if err != nil {
		return fmt.Errorf("open admin pool: %w", err)
	}
	defer adminPool.Close()

	if err := adminPool.Ping(ctx); err != nil {
		return fmt.Errorf("ping admin pool: %w", err)
	}
	if _, err := adminPool.Exec(ctx, migrations.BootstrapRolesSQL()); err != nil {
		return fmt.Errorf("execute BootstrapRolesSQL: %w", err)
	}
	if err := migrations.MigrateAll(ctx, sharedPG.migratorDSN); err != nil {
		return fmt.Errorf("run MigrateAll: %w", err)
	}
	return nil
}

func localDevCred(prefix string) string {
	return prefix + "_local_dev"
}

func buildRoleDSN(hostPort, user, cred, searchPath string) string {
	q := url.Values{}
	q.Set("sslmode", "disable")
	if searchPath != "" {
		q.Set("search_path", searchPath)
	}
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, cred),
		Host:     hostPort,
		Path:     "/factory",
		RawQuery: q.Encode(),
	}
	return u.String()
}

func uniqueID(prefix string) string {
	n := testIDSeq.Add(1)
	return fmt.Sprintf("%s-%d", prefix, n)
}

func openTestOpsPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := durable.OpenOpsPool(ctx, sharedPG.opsDSN)
	if err != nil {
		t.Fatalf("OpenOpsPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func openTestFactoryPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := durable.OpenFactoryPool(ctx, sharedPG.factoryDSN)
	if err != nil {
		t.Fatalf("OpenFactoryPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func openTestReviewPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := durable.OpenReviewPool(ctx, sharedPG.reviewDSN)
	if err != nil {
		t.Fatalf("OpenReviewPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func openTestAdminPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, sharedPG.adminDSN)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping admin pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC()
}

type seqIDGen struct {
	prefix string
	seq    atomic.Uint64
}

func (g *seqIDGen) NextID() string {
	n := g.seq.Add(1)
	return fmt.Sprintf("%s-%d", g.prefix, n)
}
