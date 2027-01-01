# Agentic Platform Kernel — Shared Understanding

Date: 2026-12-17
Status: Grilling rounds 1–4 accepted and shared understanding confirmed by Ben on 2026-12-17. M1 verified on kind; M2 Temporal + Cedar + Git rollback verified on 5070 WSL on 2026-12-17 (normal, secrets-denied, correction, worker-kill recovery). Controller↔Temporal integration and scene 5 agent/model replacement (mock ↔ local Qwen2.5-7B, same Golden Path) verified 2026-12-17; all five demo scenes now demonstrated. M3 out-of-the-box verified 2026-12-18 on 5070 WSL: from a clean state (old cluster/processes deleted), one command `make demo` bootstrapped a k3d cluster (k3d v5.9.0, k3s v1.35.5; kind fallback), deployed Temporal/controller/worker/fake-model in-cluster with a dedicated least-privilege controller ServiceAccount (verified cannot get secrets) and a tokenless worker, and passed all five scenes in 2m20s with host images cached. Scene 5 defaults to an in-cluster OpenAI-compatible fake-model (no GPU/key); real-model endpoint is an env override.

## Thesis

Agents should live inside an environment supplied by the platform. The platform supplies ownership, context, Golden Paths, permission boundaries, gates, durable execution, and evidence, while external callers initiate runs under a deduplicated PathRun entry contract. The agent body is thin and replaceable; differentiation lies in the environment-supply layer.

## Locked decisions

1. Primary success criterion: interview evidence. Secondary: reusable kernel structure.
2. Project = one application system in one environment, implemented by a Kubernetes Namespace.
3. Agent autonomy is risk-tiered; high-risk production actions require human approval.
4. Golden Path authorship is federated to application/SRE teams; platform owns kernel, gates, policy model, and safety boundary.
5. Truth split: Git for definitions, Kubernetes for runtime resources, Temporal for execution process, Evidence for audit.
6. Durable execution is a kernel capability; Temporal is the first implementation.
7. External resources: Native Owned, Bound/Claimed, Shared Provider, External Unowned.
8. First vertical slice: production config rollback.
9. Kernel scope: Project/ownership, Golden Path/PathRun, identity/authz, Gate, durable execution, Evidence.
10. Agent, Executor, and Controller identities are separate.
11. Golden Paths use a limited declarative DSL interpreted by Temporal.
12. Gate decisions: Allow, Deny, RejectWithFeedback, RequireApproval. Risk is deterministic, not model-declared.
13. Agents receive controlled context bundles, not raw project data or secrets.
14. High-risk work enforces separation of duties.
15. Failure handling prefers compensation and escalation over unbounded agent self-repair.
16. Evidence serves audit and improvement; offline eval is separate from online gates.
17. Kernel resources (8 CRDs, ADR-0005, ADR-0012): AgentDefinition, GoldenPath, PathRun, ToolGrant, ToolAdapter, Approval, EvidenceBundle, ResourceBinding. Event-source hosting lives outside the kernel in external callers.
18. Platform governs Projects; teams work autonomously inside them.
19. Best-effort same-Project PathRun.spec.dedupeKey deduplication across active PathRuns (ADR-0012); single active PathRun per target + Golden Path remains future work.
20. Terminal PathRuns are immutable; corrections supersede.
21. Tools must be registered Tool Adapters; no ad-hoc CLI/MCP tools.
22. Mock agent first, local Qwen second; structured proposals only.
23. Prove semantics in kind first, API-server-only operation second; preferred demo environment is 5070 WSL plus 3060 model endpoint.
24. Private until demonstrable, written to public open-source standards.
25. Authz split: RBAC control plane, admission referential checks, Cedar data plane.
26. Platform baseline policy cannot be relaxed by Projects.
27. Agents never receive secrets; executors use short-lived brokered credentials.
28. Kernel observability only: status, events, evidence, basic metrics, trace references.
29. API v1alpha1; PathRun semantics pinned by digest.
30. Acceptance: normal rollback, over-privilege denied, gate correction loop, worker recovery without duplicate side effects, agent/model replacement.
31. M1: repo skeleton, CRDs, RBAC, admission, controller skeleton, mock PathRun. M2: Temporal, Cedar, config rollback execution.
32. Name: Agentic Platform Kernel. API group: envkernel.io. Repository English, Chinese narrative. Apache-2.0.

## Not building in v1

- Web UI/console
- General agent framework
- General MCP gateway
- Multi-cluster federation
- Container scheduling or sandbox runtime
- Complex ontology/knowledge graph
- Skill/plugin marketplace
- Multi-tenant billing/FinOps/quota system
- Full observability platform
- Meta-agent that generates Golden Paths
- Execution against real production systems
