package reviewservice_test

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/internal/durable/migrations"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge"
	"github.com/EdenExperiments/agentic-software-factory/internal/forge/fake"
	"github.com/EdenExperiments/agentic-software-factory/internal/reviewservice"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/reviewengine"
)

func TestPathAReviewJobArgsAndSchemaValidation(t *testing.T) {
	args := reviewservice.PathAReviewJobArgs{}
	if args.Kind() != reviewservice.PathAReviewJobKind {
		t.Fatalf("Kind()=%q, want %q", args.Kind(), reviewservice.PathAReviewJobKind)
	}
	opts := args.InsertOpts()
	if opts.Queue != durable.QueuePRReview || opts.MaxAttempts != 3 {
		t.Fatalf("unexpected InsertOpts: %+v", opts)
	}
	if _, err := reviewservice.NewPathAReviewWorker(nil); err == nil {
		t.Fatalf("expected error on nil Service")
	}
	if err := reviewservice.RegisterPathAWorkers(nil, nil); err == nil {
		t.Fatalf("expected error on nil workers")
	}
	if _, err := reviewservice.NewPostgresStore(nil); err == nil {
		t.Fatalf("expected error on nil pool")
	}
	if _, err := reviewservice.NewReviewRiverHost(nil, durable.RiverHostConfig{}, nil); err == nil {
		t.Fatalf("expected error on nil pool")
	}
	if _, err := reviewservice.NewRiverPathAEnqueuer(nil); err == nil {
		t.Fatalf("expected error on nil host")
	}
}

func TestPostgresStoreAndReviewRiverHost_Integration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	adminCred := "postgres_local_dev"
	pgContainer, err := postgres.Run(
		ctx,
		"postgres:17-alpine",
		postgres.WithDatabase("factory"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword(adminCred),
		postgres.BasicWaitStrategies(),
	)
	if err != nil {
		t.Skipf("postgres testcontainer unavailable: %v", err)
	}
	defer func() {
		_ = testcontainers.TerminateContainer(pgContainer)
	}()

	endpoint, err := pgContainer.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		t.Fatalf("PortEndpoint: %v", err)
	}
	adminDSN := buildPGDSN(endpoint, "postgres", adminCred, "")
	migratorDSN := buildPGDSN(endpoint, "migrator_role", "migrator_local_dev", "")
	reviewDSN := buildPGDSN(endpoint, durable.RoleReview, "review_local_dev", durable.SchemaReview)

	adminPool, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	defer adminPool.Close()
	if _, err := adminPool.Exec(ctx, migrations.BootstrapRolesSQL()); err != nil {
		t.Fatalf("BootstrapRolesSQL: %v", err)
	}
	if err := migrations.MigrateAll(ctx, migratorDSN); err != nil {
		t.Fatalf("MigrateAll: %v", err)
	}

	reviewPool, err := durable.OpenReviewPool(ctx, reviewDSN)
	if err != nil {
		t.Fatalf("OpenReviewPool: %v", err)
	}
	defer reviewPool.Close()

	pgStore, err := reviewservice.NewPostgresStore(reviewPool)
	if err != nil {
		t.Fatalf("NewPostgresStore: %v", err)
	}

	repo := forge.RepoID{Owner: "acme", Name: "app"}
	ff := fake.New()
	ff.SeedRepository(forge.Repository{
		ID: repo, FullName: repo.String(), DefaultBranch: "main", Private: true, Visibility: forge.VisibilityPrivate,
	})
	ff.SetUserPermission(repo, "alice", forge.PermissionWrite)
	ff.SeedPullRequest(repo, forge.PullRequest{
		Number: 101, State: "open", HeadRef: "feat/pg", HeadSHA: "sha101", BaseRef: "main", BaseSHA: "base101", Author: forge.User{Login: "alice"},
	})
	ff.SeedPRDiff(repo, 101, sampleUnifiedDiff)

	now := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
	eng := &stubEngine{verdict: sampleVerdict(reviewengine.ReviewModePROnly, reviewengine.DecisionSendBack, reviewengine.SeverityHigh, 0.42)}
	repoCfg := config.DefaultRepoConfig()
	repoCfg.Review.ExternalPRs.Enabled = true
	repoCfg.Review.ExternalPRs.TrustPolicy = "collaborators_only"

	svc, err := reviewservice.NewService(reviewservice.ServiceConfig{
		Store:             pgStore,
		Engine:            eng,
		Forge:             ff,
		Tracker:           ff,
		Clock:             core.FixedClock{Time: now},
		DefaultRepoConfig: repoCfg,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Ensure wrong schema is rejected.
	if _, err := reviewservice.NewReviewRiverHost(reviewPool, durable.RiverHostConfig{Schema: durable.SchemaFactory}, svc); err == nil {
		t.Fatalf("expected error when schema != review")
	}

	workers := river.NewWorkers()
	host, err := reviewservice.NewReviewRiverHost(reviewPool, durable.RiverHostConfig{
		Schema:            durable.SchemaReview,
		Workers:           workers,
		FetchCooldown:     20 * time.Millisecond,
		FetchPollInterval: 50 * time.Millisecond,
		TestOnly:          true,
		Concurrency:       config.ConcurrencyConfig{Lanes: map[config.Lane]int{config.LanePRReview: 1}},
	}, svc)
	if err != nil {
		t.Fatalf("NewReviewRiverHost: %v", err)
	}
	enq, err := reviewservice.NewRiverPathAEnqueuer(host)
	if err != nil {
		t.Fatalf("NewRiverPathAEnqueuer: %v", err)
	}
	if err := host.Start(ctx); err != nil {
		t.Fatalf("host.Start: %v", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		_ = host.StopAndDrain(stopCtx)
	}()

	jobID, err := enq.EnqueuePathAReview(ctx, reviewservice.PathAReviewRequest{Repo: repo, PRNumber: 101})
	if err != nil || jobID <= 0 {
		t.Fatalf("EnqueuePathAReview: jobID=%d err=%v", jobID, err)
	}

	// Wait for review.river_* worker to execute and persist verdict + findings.
	idemKey := reviewengine.PathAIdempotencyKey(repo.String(), 101, "sha101")
	waitForCondition(t, 10*time.Second, func() bool {
		_, found, qErr := pgStore.GetVerdictByKey(ctx, idemKey)
		return qErr == nil && found
	})

	verdictRec, ok, err := pgStore.GetVerdictByKey(ctx, idemKey)
	if err != nil || !ok {
		t.Fatalf("GetVerdictByKey: ok=%v err=%v", ok, err)
	}
	if verdictRec.CostUSD != 0.42 || verdictRec.Decision != "send_back" {
		t.Fatalf("unexpected verdictRec: %+v", verdictRec)
	}

	findings, err := pgStore.ListFindingsByVerdict(ctx, verdictRec.VerdictID)
	if err != nil || len(findings) != 2 {
		t.Fatalf("ListFindingsByVerdict: len=%d err=%v", len(findings), err)
	}
	if !findings[1].IsOmission || findings[0].IsOmission {
		t.Fatalf("expected Postgres generated is_omission column to match finding_type, got %+v", findings)
	}

	// Feedback rating persistence + idempotency.
	saved, err := svc.IngestFeedbackComment(ctx, repo, 101, "sha101", "alice", "c-101", "review-rating: F-01 useful")
	if err != nil || len(saved) != 1 || saved[0].FindingID == nil {
		t.Fatalf("IngestFeedbackComment: saved=%+v err=%v", saved, err)
	}
	ratings, err := pgStore.ListFeedbackRatingsByReview(ctx, verdictRec.ReviewID)
	if err != nil || len(ratings) != 1 {
		t.Fatalf("ListFeedbackRatingsByReview: len=%d err=%v", len(ratings), err)
	}

	// Metrics & quota queries under review_role.
	metrics, err := pgStore.ReadReviewMetrics(ctx)
	if err != nil || metrics.TotalReviews != 1 || metrics.SendBacks != 1 {
		t.Fatalf("ReadReviewMetrics: %+v err=%v", metrics, err)
	}
	cnt, err := pgStore.CountReviewsSince(ctx, repo.String(), now.Add(-time.Hour))
	if err != nil || cnt != 1 {
		t.Fatalf("CountReviewsSince: %d err=%v", cnt, err)
	}
	spend, err := pgStore.SumSpendSince(ctx, repo.String(), now.Add(-time.Hour))
	if err != nil || spend != 0.42 {
		t.Fatalf("SumSpendSince: %f err=%v", spend, err)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition after %s", timeout)
}

func buildPGDSN(hostPort, user, cred, searchPath string) string {
	q := url.Values{}
	q.Set("sslmode", "disable")
	if searchPath != "" {
		q.Set("search_path", searchPath)
	}
	return (&url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, cred),
		Host:     hostPort,
		Path:     "/factory",
		RawQuery: q.Encode(),
	}).String()
}
