package config

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// RepoConfigSnapshotVersion is the schema version for immutable /factory.yml claim snapshots.
const RepoConfigSnapshotVersion = 1

// DefaultConcurrencyLanes returns conservative 8-lane defaults inherited by omitted concurrency.lanes.
func DefaultConcurrencyLanes() map[Lane]int {
	return map[Lane]int{
		LaneWriter: 1, LaneReviewer: 2, LanePRReview: 1, LaneCritic: 2,
		LaneIntake: 1, LaneRevise: 1, LaneCIFix: 1, LaneRebase: 1,
	}
}

func applyDefaultConcurrencyLanes(c *ConcurrencyConfig) {
	defaults := DefaultConcurrencyLanes()
	if c.Lanes == nil {
		c.Lanes = make(map[Lane]int, len(defaults))
	}
	for _, lane := range AllLanes() {
		if _, ok := c.Lanes[lane]; !ok {
			c.Lanes[lane] = defaults[lane]
		}
	}
}

// RepoConfigSnapshot wraps an immutable, digest-verified effective RepoConfig captured on claim.
type RepoConfigSnapshot struct {
	Version int        `json:"version"`
	Digest  string     `json:"digest"`
	Config  RepoConfig `json:"config"`
}

// MarshalRepoConfigSnapshot validates cfg and encodes it into a SHA-256 digest-verified JSON snapshot.
func MarshalRepoConfigSnapshot(cfg RepoConfig) ([]byte, error) {
	if err := validateRepoConfig(cfg); err != nil {
		return nil, fmt.Errorf("snapshot repo config: %w", err)
	}
	canonicalCfg, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal repo config for snapshot: %w", err)
	}
	sum := sha256.Sum256(canonicalCfg)
	return json.Marshal(RepoConfigSnapshot{Version: RepoConfigSnapshotVersion, Digest: hex.EncodeToString(sum[:]), Config: cfg})
}

// UnmarshalRepoConfigSnapshot strictly decodes and verifies an immutable RepoConfigSnapshot.
func UnmarshalRepoConfigSnapshot(raw []byte) (RepoConfig, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return RepoConfig{}, errors.New("repo config snapshot must not be empty")
	}
	var env RepoConfigSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil {
		return RepoConfig{}, fmt.Errorf("decode repo config snapshot: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return RepoConfig{}, errors.New("repo config snapshot contains trailing JSON content")
	}
	if env.Version != RepoConfigSnapshotVersion {
		return RepoConfig{}, fmt.Errorf("unsupported repo config snapshot version %d", env.Version)
	}
	gotHash, err := hex.DecodeString(strings.TrimSpace(env.Digest))
	if err != nil || len(gotHash) != sha256.Size {
		return RepoConfig{}, errors.New("repo config snapshot digest must be valid hex sha256")
	}
	canonicalCfg, err := json.Marshal(env.Config)
	if err != nil {
		return RepoConfig{}, fmt.Errorf("re-marshal repo config snapshot: %w", err)
	}
	sum := sha256.Sum256(canonicalCfg)
	if !hmac.Equal(gotHash, sum[:]) {
		return RepoConfig{}, errors.New("repo config snapshot digest mismatch")
	}
	if err := validateRepoConfig(env.Config); err != nil {
		return RepoConfig{}, fmt.Errorf("invalid snapshotted repo config: %w", err)
	}
	return env.Config, nil
}
