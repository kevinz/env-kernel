# env-kernel-gate-prometheus (extension example)

An out-of-kernel extension demonstrating the **second deterministic Gate form**
(post-apply metric verification via Prometheus) together with **generic
`Compensate` dispatch** (`git revert` when verification fails).

Dependency direction stays strictly unidirectional: this module imports only
`envkernel.io/kernel/pkg/contract`. The kernel itself contains no Prometheus,
PromQL, or error-rate concepts.

## Trusted threshold source

Metric verification configuration lives in the platform-managed
`ToolAdapter/git-config-rollback-metrics` resource under `spec.config`:

- `metrics.url`: `http://prometheus.payment-metrics-prod.svc.cluster.local:9090`
- `verify.query`: `avg_over_time(payment_error_rate{job="payment-demo"}[10s])`
- `verify.threshold`: `0.05`
- `verify.comparator`: `<=`
- `verify.timeoutSeconds`: `45`
- `verify.pollSeconds`: `2`

The controller copies `ToolAdapter.spec.config` into `contract.Input.ToolConfig`
and `ToolAdapter.spec.compensate.supported` into `Input.CompensateDeclared`.
The `sre-agent` ServiceAccount has read-only access to `tooladapters` (cannot
create or update them). The adapter reads metric parameters exclusively from
`Input.ToolConfig` — submitter `PathRun.spec.inputs` (even keys like
`verifyThreshold`, `verify.threshold`, or `verify.comparator`) are ignored.

## Demo metric source (honest disclosure)

`cmd/fake-exporter` is a **demo-only synthetic Prometheus exporter**. It does
not measure real payment traffic:

- If the optional override file (`/data/override-error-rate`) exists and holds
  a valid float, `/metrics` emits that value (used in Act B to simulate
  "config rolled back, metric stayed unhealthy").
- Otherwise it reads `/data/payment-config/config/payment.yaml`: containing
  `feature_flag: stable` emits `0.01`; anything else emits `0.20`.

## Two-act walkthrough

Run `./examples/env-kernel-gate-prometheus/run.sh` (requires the kernel cluster
up; `prom/prometheus:v2.54.1` is pulled into local Docker if missing):

1. **Act A (metric recovers -> `Succeeded/EvidenceSealed`)**: clears any
   override, resets the repo to the bad config, waits for Prometheus to scrape
   the unhealthy baseline, and runs a `PathRun` (intentionally injecting
   `verifyThreshold: "999"` and `verify.threshold: "999"` in `inputs`). After
   approval, `Apply` commits the rollback, `Verify` polls Prometheus until the
   10s average drops to `<= 0.05`, and sealed evidence records the full PromQL,
   observed value, threshold, and `passed=true`.
2. **Act B (metric stuck -> `Failed/Compensate` + compensated)**: writes `0.20` to
   the override file, resets the repo to bad config, and runs a `PathRun`
   (again with `inputs` override attempts). After approval, `Apply` commits the
   rollback, `Verify` polls until timeout and returns `(VerifyResult{OK:false},
   nil)` (preventing Temporal retries from multiplying the polling window). The
   kernel workflow then dispatches `Compensate`, which commits a `git revert`
   marked with `envkernel-compensate: <PathRunID>:<proposal digest>`. Sealed
   evidence records `passed=false`, `verify failed:`, and `compensate ok:` with
   the revert revision.

## Boundaries

- Single metric query and single static threshold per `ToolAdapter`.
- No alert routing, paging, or multi-window burn-rate SLO policy.
- `Compensate` is a demo-grade `git revert` on a simulated repo; conflicts or
  uncertain outcomes are recorded in evidence and not escalated automatically.
- Prometheus runs as a single replica with `emptyDir` storage (no persistence).
- `fake-exporter` produces synthetic values only; no real production metrics
  or traffic are involved.
