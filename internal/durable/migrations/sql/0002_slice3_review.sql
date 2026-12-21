-- +goose Up
-- Slice 3 (Task 3.3a): structured review verdicts, findings, and feedback ratings.
-- Grants: review_role receives DML via bootstrap default privileges and migrate.go
-- post-migration grants. factory_role and ops_role retain zero access to review.*
-- (strict mechanical 3-schema isolation; cross-service reads flow via Go port
-- interfaces wired in cmd/factoryd, e.g. ReviewMetricsReader).

-- Structured ReviewVerdict records linked to review.pr_reviews (owned by review.*)
CREATE TABLE IF NOT EXISTS review.verdicts (
    verdict_id         TEXT PRIMARY KEY,
    review_id          TEXT NOT NULL REFERENCES review.pr_reviews (review_id) ON DELETE CASCADE,
    idempotency_key    TEXT NOT NULL UNIQUE,
    repo               TEXT NOT NULL,
    issue_number       BIGINT,
    pr_number          BIGINT,
    mode               TEXT NOT NULL CHECK (mode IN ('pr_only', 'task_contract')),
    base_sha           TEXT NOT NULL DEFAULT '',
    head_sha           TEXT NOT NULL,
    risk_tier          TEXT NOT NULL CHECK (risk_tier IN ('low', 'medium', 'high', 'critical')),
    risk_score         INT NOT NULL CHECK (risk_score BETWEEN 0 AND 100),
    overall_severity   TEXT NOT NULL CHECK (overall_severity IN ('none', 'low', 'medium', 'high', 'critical')),
    decision           TEXT NOT NULL CHECK (decision IN ('approve', 'send_back')),
    same_family        BOOLEAN NOT NULL DEFAULT false,
    lenses_run         TEXT[] NOT NULL DEFAULT '{}',
    cost_usd           NUMERIC(10,4) NOT NULL DEFAULT 0 CHECK (cost_usd >= 0),
    input_tokens       INT NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    cached_tokens      INT NOT NULL DEFAULT 0 CHECK (cached_tokens >= 0),
    cache_write_tokens INT NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    output_tokens      INT NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    prompt_hash        TEXT NOT NULL DEFAULT '',
    payload_json       JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_review_verdicts_review_id
    ON review.verdicts (review_id);
CREATE INDEX IF NOT EXISTS idx_review_verdicts_repo_pr_created
    ON review.verdicts (repo, pr_number, created_at DESC)
    WHERE pr_number IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_review_verdicts_repo_issue_created
    ON review.verdicts (repo, issue_number, created_at DESC)
    WHERE issue_number IS NOT NULL;

-- Grounded/ungrounded findings belonging to a review.verdicts row (owned by review.*)
-- is_omission is generated from finding_type so the two fields cannot drift.
CREATE TABLE IF NOT EXISTS review.findings (
    finding_id       TEXT PRIMARY KEY,
    verdict_id       TEXT NOT NULL REFERENCES review.verdicts (verdict_id) ON DELETE CASCADE,
    external_id      TEXT NOT NULL DEFAULT '',
    fingerprint      TEXT NOT NULL,
    lens             TEXT NOT NULL CHECK (btrim(lens) <> ''),
    severity         TEXT NOT NULL CHECK (severity IN ('low', 'medium', 'high', 'critical')),
    finding_type     TEXT NOT NULL DEFAULT 'defect' CHECK (finding_type IN ('defect', 'omission')),
    is_omission      BOOLEAN GENERATED ALWAYS AS (finding_type = 'omission') STORED,
    breaks_ac        BOOLEAN NOT NULL DEFAULT false,
    ac_id            TEXT NOT NULL DEFAULT '',
    file             TEXT NOT NULL,
    line             INT NOT NULL DEFAULT 0 CHECK (line >= 0),
    title            TEXT NOT NULL DEFAULT '',
    message          TEXT NOT NULL,
    evidence         TEXT NOT NULL DEFAULT '',
    suggested_fix    TEXT NOT NULL DEFAULT '',
    grounded         BOOLEAN NOT NULL DEFAULT false,
    grounding_status TEXT NOT NULL DEFAULT 'pending' CHECK (grounding_status IN ('pending', 'grounded', 'ungrounded')),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_review_findings_verdict_id
    ON review.findings (verdict_id);
CREATE INDEX IF NOT EXISTS idx_review_findings_fingerprint
    ON review.findings (fingerprint);

-- Human feedback ratings parsed from review-rating: tags (owned by review.*)
CREATE TABLE IF NOT EXISTS review.feedback_ratings (
    rating_id       TEXT PRIMARY KEY,
    review_id       TEXT NOT NULL REFERENCES review.pr_reviews (review_id) ON DELETE CASCADE,
    verdict_id      TEXT REFERENCES review.verdicts (verdict_id) ON DELETE SET NULL,
    finding_id      TEXT REFERENCES review.findings (finding_id) ON DELETE SET NULL,
    idempotency_key TEXT NOT NULL UNIQUE,
    fingerprint     TEXT NOT NULL DEFAULT '',
    rating          TEXT NOT NULL CHECK (btrim(rating) <> ''),
    rater           TEXT NOT NULL CHECK (btrim(rater) <> ''),
    comment_ref     TEXT NOT NULL DEFAULT '',
    comment_body    TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_review_feedback_ratings_review_id
    ON review.feedback_ratings (review_id);
CREATE INDEX IF NOT EXISTS idx_review_feedback_ratings_verdict_id
    ON review.feedback_ratings (verdict_id)
    WHERE verdict_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_review_feedback_ratings_finding_id
    ON review.feedback_ratings (finding_id)
    WHERE finding_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_review_feedback_ratings_fingerprint
    ON review.feedback_ratings (fingerprint)
    WHERE fingerprint <> '';

-- +goose Down
DROP INDEX IF EXISTS review.idx_review_feedback_ratings_fingerprint;
DROP INDEX IF EXISTS review.idx_review_feedback_ratings_finding_id;
DROP INDEX IF EXISTS review.idx_review_feedback_ratings_verdict_id;
DROP INDEX IF EXISTS review.idx_review_feedback_ratings_review_id;
DROP TABLE IF EXISTS review.feedback_ratings;
DROP INDEX IF EXISTS review.idx_review_findings_fingerprint;
DROP INDEX IF EXISTS review.idx_review_findings_verdict_id;
DROP TABLE IF EXISTS review.findings;
DROP INDEX IF EXISTS review.idx_review_verdicts_repo_issue_created;
DROP INDEX IF EXISTS review.idx_review_verdicts_repo_pr_created;
DROP INDEX IF EXISTS review.idx_review_verdicts_review_id;
DROP TABLE IF EXISTS review.verdicts;
