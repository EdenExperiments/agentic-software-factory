package durable_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

func TestIsValidRuntimeSchema(t *testing.T) {
	cases := []struct {
		schema string
		want   bool
	}{
		{durable.SchemaFactory, true},
		{durable.SchemaReview, true},
		{durable.SchemaOps, true},
		{"public", false},
		{"", false},
		{"factory ", false},
	}
	for _, tc := range cases {
		if got := durable.IsValidRuntimeSchema(tc.schema); got != tc.want {
			t.Fatalf("IsValidRuntimeSchema(%q) = %v, want %v", tc.schema, got, tc.want)
		}
	}
}

func TestOpenRolePoolValidationAndIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := durable.OpenRolePool(ctx, "   ", durable.SchemaFactory); err == nil {
		t.Fatal("expected error for empty DSN")
	}
	if _, err := durable.OpenRolePool(ctx, sharedPG.factoryDSN, "public"); err == nil {
		t.Fatal("expected error for non-runtime schema")
	}
	if _, err := durable.OpenRolePool(ctx, "://bad-dsn", durable.SchemaFactory); err == nil {
		t.Fatal("expected error for malformed DSN")
	}

	deadCtx, deadCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer deadCancel()
	deadDSN := buildRoleDSN("127.0.0.1:1", durable.RoleFactory, localDevCred("factory"), durable.SchemaFactory)
	if _, err := durable.OpenRolePool(deadCtx, deadDSN, durable.SchemaFactory); err == nil {
		t.Fatal("expected ping error for unreachable endpoint")
	}

	checks := []struct {
		name       string
		dsn        string
		openFn     func(context.Context, string) (*pgxpool.Pool, error)
		wantRole   string
		wantSchema string
	}{
		{
			name:       "factory_role",
			dsn:        sharedPG.factoryDSN,
			openFn:     durable.OpenFactoryPool,
			wantRole:   durable.RoleFactory,
			wantSchema: durable.SchemaFactory,
		},
		{
			name:       "review_role",
			dsn:        sharedPG.reviewDSN,
			openFn:     durable.OpenReviewPool,
			wantRole:   durable.RoleReview,
			wantSchema: durable.SchemaReview,
		},
		{
			name:       "ops_role",
			dsn:        sharedPG.opsDSN,
			openFn:     durable.OpenOpsPool,
			wantRole:   durable.RoleOps,
			wantSchema: durable.SchemaOps,
		},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			// Pass a different search_path in DSN to prove OpenRolePool pins it to tc.wantSchema.
			unpinnedDSN := buildRoleDSN(sharedPG.hostPort, tc.wantRole, localDevCred(tc.wantSchema), "public")
			pool, err := tc.openFn(ctx, unpinnedDSN)
			if err != nil {
				t.Fatalf("open %s pool: %v", tc.name, err)
			}
			defer pool.Close()

			var role, sp string
			if err := pool.QueryRow(ctx, `SELECT current_user, current_setting('search_path')`).Scan(&role, &sp); err != nil {
				t.Fatalf("query role and search_path: %v", err)
			}
			if role != tc.wantRole {
				t.Fatalf("current_user = %q, want %q", role, tc.wantRole)
			}
			if sp != tc.wantSchema {
				t.Fatalf("search_path = %q, want %q", sp, tc.wantSchema)
			}
		})
	}
}

func TestQueueForLaneAndOriginLane(t *testing.T) {
	laneCases := []struct {
		lane config.Lane
		want string
	}{
		{config.LaneWriter, durable.QueueWriter},
		{config.LaneReviewer, durable.QueueReviewer},
		{config.LanePRReview, durable.QueuePRReview},
		{config.LaneCritic, durable.QueueCritic},
		{config.LaneIntake, durable.QueueIntake},
		{config.LaneRevise, durable.QueueRevise},
		{config.LaneCIFix, durable.QueueCIFix},
		{config.LaneRebase, durable.QueueRebase},
	}

	all := config.AllLanes()
	if len(all) != len(laneCases) {
		t.Fatalf("expected %d canonical lanes, got %d", len(laneCases), len(all))
	}

	for _, tc := range laneCases {
		got, err := durable.QueueForLane(tc.lane)
		if err != nil {
			t.Fatalf("QueueForLane(%q): %v", tc.lane, err)
		}
		if got != tc.want {
			t.Fatalf("QueueForLane(%q) = %q, want %q", tc.lane, got, tc.want)
		}
	}

	if _, err := durable.QueueForLane(config.Lane("unknown")); err == nil {
		t.Fatal("expected error for unknown lane")
	}

	originCases := []struct {
		lane workflow.OriginLane
		want string
	}{
		{workflow.OriginLaneWriter, durable.QueueWriter},
		{workflow.OriginLaneRevise, durable.QueueRevise},
		{workflow.OriginLaneCIFix, durable.QueueCIFix},
		{workflow.OriginLaneRebase, durable.QueueRebase},
		{workflow.OriginLaneAutoRebase, durable.QueueRebase},
	}
	for _, tc := range originCases {
		got, err := durable.QueueForOriginLane(tc.lane)
		if err != nil {
			t.Fatalf("QueueForOriginLane(%q): %v", tc.lane, err)
		}
		if got != tc.want {
			t.Fatalf("QueueForOriginLane(%q) = %q, want %q", tc.lane, got, tc.want)
		}
	}
	if _, err := durable.QueueForOriginLane(workflow.OriginLane("invalid")); err == nil {
		t.Fatal("expected error for unknown origin lane")
	}
}

func TestAllQueueConfigs(t *testing.T) {
	cfg := config.ConcurrencyConfig{
		Lanes: map[config.Lane]int{
			config.LaneWriter:   3,
			config.LaneCIFix:    0,
			config.LaneRevise:   -5,
			config.LaneRebase:   river.QueueNumWorkersMax + 50,
			config.LanePRReview: 4,
		},
	}

	queues := durable.AllQueueConfigs(cfg)
	if len(queues) != 8 {
		t.Fatalf("len(AllQueueConfigs) = %d, want 8", len(queues))
	}

	expected := map[string]int{
		durable.QueueWriter:   3,
		durable.QueueReviewer: 1,
		durable.QueuePRReview: 4,
		durable.QueueCritic:   1,
		durable.QueueIntake:   1,
		durable.QueueRevise:   1,
		durable.QueueCIFix:    1,
		durable.QueueRebase:   river.QueueNumWorkersMax,
	}
	for qName, wantWorkers := range expected {
		qc, ok := queues[qName]
		if !ok {
			t.Fatalf("missing queue %q", qName)
		}
		if qc.MaxWorkers != wantWorkers {
			t.Fatalf("queue %q MaxWorkers = %d, want %d", qName, qc.MaxWorkers, wantWorkers)
		}
	}
}
