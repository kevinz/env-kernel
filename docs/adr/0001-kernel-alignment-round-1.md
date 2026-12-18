# Kernel alignment round 1

The Agentic Platform Kernel POC primarily serves as interview evidence for Ben's environment-supply thesis, with reusable open-source structure as a secondary goal. A Project is one application system in one environment; Golden Paths are federated to application/SRE teams while the platform owns the kernel, gates, policy model, and safety boundary. Agent autonomy is risk-tiered, durable execution is a kernel capability first implemented with Temporal, external resources follow the Native Owned / Bound / Shared Provider / External Unowned model, and the first vertical slice is production config rollback.

## Considered Options

- Product-first or experiment-first POC scope.
- Project as team, application across all environments, or environment alone.
- Agent as proposer-only in all cases, or broadly autonomous executor.
- Centralised Golden Path authorship by the platform team.
- Requiring every resource to be fully owned before it can participate.
- Starting with a broad incident-response agent instead of one narrow slice.

## Consequences

Git is the definition/version truth, Kubernetes is the runtime resource truth, Temporal is the execution-process truth, and Evidence is the audit truth. PathRuns pin definition digests so running work does not drift when definitions change.
