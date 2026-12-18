# Resource model and delivery boundary

The first kernel resource set is AgentDefinition, GoldenPath, PathRun, Trigger, ToolGrant, Approval, EvidenceBundle, and ResourceBinding. Application, database, dataset, and similar enterprise resources are referenced targets or bindings rather than kernel-owned CRDs. Platform administrators create and govern Projects; application and SRE teams work autonomously inside them. Triggers deduplicate by key, one active PathRun per target and Golden Path is the default, terminal PathRuns are immutable, and tools must be registered with schema, risk, idempotency, dry-run, verification, and compensation contracts.

## Considered Options

- Modelling the full enterprise resource catalogue in the kernel.
- Self-service Project creation by application teams or agents.
- Concurrent repair PathRuns against the same target.
- Mutating terminal PathRuns to correct inputs.
- Allowing ad-hoc CLI or MCP tools inside Golden Paths.
- Starting directly with a real model before a deterministic mock agent.

## Consequences

The agent contract is structured proposals only. A mock agent comes first, then the local Qwen endpoint, so replaceability can be demonstrated under the same Golden Path. Delivery proves semantics in kind first and API-server-only operation second, with the 5070 WSL machine and 3060 model endpoint as the preferred demo environment. The project remains private until demonstrable, but is written from the start to public open-source standards.
