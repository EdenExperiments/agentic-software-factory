// Package durable implements the PostgreSQL (pgx/v5) and River durable runtime,
// role-scoped connection pools, optimistic claim_epoch CAS task/claim storage,
// re-entrant run_steps checkpoints, and TTL slot lease management.
package durable

import (
	"fmt"

	"github.com/riverqueue/river"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// Canonical River queue names for the 8 execution lanes.
const (
	QueueWriter   = "lane_writer"
	QueueReviewer = "lane_reviewer"
	QueuePRReview = "lane_pr_review"
	QueueCritic   = "lane_critic"
	QueueIntake   = "lane_intake"
	QueueRevise   = "lane_revise"
	QueueCIFix    = "lane_ci_fix"
	QueueRebase   = "lane_rebase"
)

// QueueForLane maps a canonical config.Lane to its River queue name.
func QueueForLane(lane config.Lane) (string, error) {
	switch lane {
	case config.LaneWriter:
		return QueueWriter, nil
	case config.LaneReviewer:
		return QueueReviewer, nil
	case config.LanePRReview:
		return QueuePRReview, nil
	case config.LaneCritic:
		return QueueCritic, nil
	case config.LaneIntake:
		return QueueIntake, nil
	case config.LaneRevise:
		return QueueRevise, nil
	case config.LaneCIFix:
		return QueueCIFix, nil
	case config.LaneRebase:
		return QueueRebase, nil
	default:
		return "", fmt.Errorf("unknown lane %q", lane)
	}
}

// QueueForOriginLane maps a workflow.OriginLane to its corresponding River queue name.
func QueueForOriginLane(lane workflow.OriginLane) (string, error) {
	switch lane {
	case workflow.OriginLaneWriter:
		return QueueWriter, nil
	case workflow.OriginLaneRevise:
		return QueueRevise, nil
	case workflow.OriginLaneCIFix:
		return QueueCIFix, nil
	case workflow.OriginLaneRebase, workflow.OriginLaneAutoRebase:
		return QueueRebase, nil
	default:
		return "", fmt.Errorf("unknown origin lane %q", lane)
	}
}

// AllQueueConfigs builds the River queue configuration map for all 8 canonical lanes
// from ConcurrencyConfig, clamping missing or out-of-range worker counts to [1, Max].
func AllQueueConfigs(concurrency config.ConcurrencyConfig) map[string]river.QueueConfig {
	lanes := config.AllLanes()
	queues := make(map[string]river.QueueConfig, len(lanes))
	for _, lane := range lanes {
		queueName, err := QueueForLane(lane)
		if err != nil {
			continue
		}
		maxWorkers := concurrency.Lanes[lane]
		if maxWorkers < 1 {
			maxWorkers = 1
		}
		if maxWorkers > river.QueueNumWorkersMax {
			maxWorkers = river.QueueNumWorkersMax
		}
		queues[queueName] = river.QueueConfig{MaxWorkers: maxWorkers}
	}
	return queues
}
