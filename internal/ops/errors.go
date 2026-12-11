// Package ops implements the Ops control plane, unified BudgetPort ledger,
// OpsStatePort daemon state synchronization, ops_role ingress/audit stores,
// Prometheus metrics, and trace-aware redacting slog logging.
package ops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/EdenExperiments/agentic-software-factory/internal/durable"
)

var (
	// ErrClaimEpochMismatch indicates an optimistic claim_epoch CAS check failed.
	ErrClaimEpochMismatch = durable.ErrClaimEpochMismatch
	// ErrReservationNotFound indicates no budget reservation matched the ID or run_id.
	ErrReservationNotFound = errors.New("budget reservation not found")
	// ErrReservationNotActive indicates a reservation is already settled or released.
	ErrReservationNotActive = errors.New("budget reservation is not active")
	// ErrReservationExpired indicates a budget reservation TTL has elapsed.
	ErrReservationExpired = errors.New("budget reservation expired")
	// ErrReservationRunMismatch indicates a reservation_id and run_id refer to different rows.
	ErrReservationRunMismatch = errors.New("budget reservation run_id mismatch")
	// ErrRunAlreadyReserved indicates a conflicting reservation already exists for run_id.
	ErrRunAlreadyReserved = errors.New("run_id already has a conflicting budget reservation")
	// ErrInvalidBudgetRequest indicates invalid or negative budget inputs.
	ErrInvalidBudgetRequest = errors.New("invalid budget request")
	// ErrInvalidOpsState indicates an unrecognized core.DaemonState value.
	ErrInvalidOpsState = errors.New("invalid daemon state")
	// ErrInvalidAuditEntry indicates missing required audit log fields.
	ErrInvalidAuditEntry = errors.New("invalid audit log entry")
)

// ClaimEpochMismatchError describes the expected and observed claim_epoch values
// on a failed optimistic CAS operation against ops.budget_ledger.
type ClaimEpochMismatchError struct {
	ReservationID string
	ExpectedEpoch int64
	ActualEpoch   int64
}

// Error implements the error interface.
func (e *ClaimEpochMismatchError) Error() string {
	return fmt.Sprintf("%s for reservation %q: expected epoch %d, actual epoch %d",
		ErrClaimEpochMismatch, e.ReservationID, e.ExpectedEpoch, e.ActualEpoch)
}

// Is supports errors.Is(err, ErrClaimEpochMismatch) and errors.Is(err, durable.ErrClaimEpochMismatch).
func (e *ClaimEpochMismatchError) Is(target error) bool {
	return target == ErrClaimEpochMismatch
}

type wallClock struct{}

func (wallClock) Now() time.Time {
	return time.Now().UTC()
}

type cryptoIDGen struct {
	prefix string
}

func (g cryptoIDGen) NextID() string {
	return newRandomID(g.prefix)
}

func newRandomID(prefix string) string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UTC().UnixNano())
	}
	encoded := hex.EncodeToString(raw[:])
	if prefix == "" {
		return encoded
	}
	return prefix + "-" + encoded
}

func isBlank(s string) bool {
	return len(strings.TrimSpace(s)) == 0
}

func isValidNonNegFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func rollbackTx(ctx context.Context, tx pgx.Tx) {
	if tx == nil {
		return
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(rbCtx)
}
