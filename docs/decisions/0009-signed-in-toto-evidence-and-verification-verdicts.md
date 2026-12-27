# ADR-0009: Signed DSSE/in-toto Evidence Receipts and 4-Tier Verification Epistemology

- **Status:** Accepted (Challengeable during planning)
- **Date:** 2026-12-26

## Context

Markdown PR summaries alone cannot be verified offline by downstream release gates or auditors, nor do they cryptographically bind the reviewed `head_sha`, ingested `git bundle` digest, loaded `skills/` digests, and Tier-0/Review outputs against tampering or drift. At the same time, binary pass/fail gate reporting masks critical epistemological failures: a pre-existing broken base suite, an unexecuted required gate due to misconfiguration, a non-Go test runner startup error (`exit 126`/`127`), a repository with zero required CI status checks, or a Path A review published after a force-push can all produce misleading "passing" signals that erode human reviewer trust.

## Decision Drivers

- Offline cryptographic verification using open standards (`Ed25519`, RFC 7638 JWK `kid`, `DSSE`, `in-toto` Statement v1) implemented cleanly in Tier-0 Go (`pkg/core/evidence`) with zero external PKI or SaaS dependency by default.
- Zero leakage of local host filesystem paths inside exported evidence bundles.
- Honest, fail-closed verification verdicts separating proven fixes from untested, misconfigured, or exogenously blocked runs.
- Elimination of stale-SHA Path A review comments and silent missing-CI blind spots.

## Decision

1. **Signed DSSE + `in-toto` Statement v1 Evidence Receipts (`pkg/core/evidence` & `reviewctl verify`):**
   - Represent every completed Factory or `reviewctl` verification run as an `in-toto` Statement v1 wrapped in a `DSSE` (Dead Simple Signing Envelope) signed with a host-held `crypto/ed25519` key identified by its RFC 7638 JWK thumbprint `kid`.
   - Cryptographically bind `run_id`, `repo`, `base_sha`, `head_sha`, `bundle_digest` (SHA-256 of the ingested `git bundle`), reproducible SHA-256 digests of loaded `skills/` directories, Tier-0/0.5 gate verdicts, `ReviewVerdict` digest, and an `events_sha256` chain covering episode steps.
   - Enforce strict canonical JSON decoding (rejecting unknown keys), an outbound **local-path leak gate** (failing closed if absolute host paths such as `/home/...`, `/Users/...`, or `<data_dir>` appear in receipt fields), and an explicit `--local` unsigned developer mode clearly stamped `unsigned_local: true` (rejected by production verification unless explicitly allowed).
   - Provide zero-DB, offline verification via `reviewctl verify --receipt <path> --pub-key <jwk>`.
2. **4-Tier Verification Epistemology (`VERIFIED | TESTED | NOT PROVEN | FAILED`):**
   - **`VERIFIED`:** Independent proof passed (all configured required gates + Red-to-Green reproduction on `change:fix` where applicable) AND zero open blocking review findings.
   - **`TESTED`:** Automated tests and static gates passed, but independent reproduction or full LLM review convergence was partial or waived (e.g., `skip_llm_on_low_risk: true` on low-risk changes or compile-advisory Red-to-Green).
   - **`NOT PROVEN`:** Correctness could not be established — e.g., pre-existing red base suite, incomparable base, non-Go runner start/load failure (`exit 126`/`127` or collection error), or unresolved non-convergent finding. `NOT PROVEN` runs never open a Ready PR; they open a Draft PR stating *why* verification is `NOT PROVEN` first (or halt in `needs_attention`).
   - **`FAILED`:** Deterministic gate failure, policy violation, or newly introduced regression on `HEAD`.
3. **Exogenous Base-Suite Attribution, Closing Sweep, Missing-CI Fail-Closed & Stale-SHA Discard:**
   - **Exogenous Base-Suite Attribution:** When `verify` fails on `HEAD`, compare against a cached `--network=none` `base_sha` test baseline to separate newly introduced regressions (`FAILED`) from pre-existing exogenous base failures (`NOT PROVEN`, surfacing exact failing base tests rather than burning retry loops or masking breakage).
   - **Required-Gate Closing Sweep:** Before finalizing any receipt, sweep all required gates configured in `/factory.yml` and the active language pack; any required gate that was never executed fails closed as `MISCONFIGURED` (`FAILED`), preventing silent gate bypasses.
   - **Missing-CI Fail-Closed Guard:** With `quality.require_ci_checks: true` (default), if an enrolled repository has zero required CI checks configured on its protected default branch, escalate to `needs_human_input` rather than claiming full merge readiness (opt-out requires explicit `quality.require_ci_checks: false`).
   - **Stale-SHA Path A Discard:** Immediately before publishing Path A external PR reviews (Check Run, Commit Status, or review comment), re-verify the PR's live `head_sha` matches the reviewed `head_sha`; if the PR advanced mid-review, discard publication cleanly rather than posting stale line comments.

## Alternatives Considered

- **Unsigned Markdown/JSON PR receipts only:** Cannot be verified offline in release pipelines and provides no tamper-evident binding across `head_sha`, `bundle_digest`, skill digests, and gate results.
- **Custom ad-hoc signature format:** Duplicates canonicalization logic and forfeits ecosystem interoperability with standard `in-toto` / `DSSE` verifiers.
- **Mandatory Sigstore/Fulcio or external attestation control plane in v1:** Introduces external OIDC/KMS/SaaS infrastructure to a local-first single-binary daemon.
- **Binary pass/fail verification status:** Conflates pre-existing broken base branches and runner startup errors with agent regressions, producing noisy retry loops or misleading Ready PRs.

## Consequences

- **Positive:** Offline-verifiable cryptographic receipts using open standards, zero host-path leakage, honest PR verification semantics that protect human reviewer trust, guaranteed execution of every required gate, and elimination of stale Path A comments.
- **Negative:** Requires managing a host `Ed25519` signing key (`0600` permissions) per daemon and maintaining a lightweight `base_sha` failure baseline when diagnosing exogenous test breakage.

## Revisit Triggers

Revisit when enterprise deployments opt into Slice `7.2` Tier-1 `pkg/core/evidence.EvidenceExporter` sinks forwarding standard `in-toto` DSSE statements to keyless Sigstore/Fulcio/KMS/Rekor or an external Chainloop Control Plane (without adding Vault, artifact CAS, or Kubernetes dependencies to `factoryd`).
