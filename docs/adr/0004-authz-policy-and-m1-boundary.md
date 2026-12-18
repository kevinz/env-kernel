# Authorization, policy, and M1 boundary

Authorization is split three ways: Kubernetes RBAC for control-plane resources, Golden Path invocation, and approval decisions; admission for object validity and referential authorization; Cedar evaluated locally at gates and tool adapters for data-plane operations leaving the API server. Platform baseline policy cannot be relaxed by a Project, only tightened. Agents never receive secrets directly; executors obtain short-lived credentials through a broker scoped by PathRun, ToolGrant, target, and expiry.

## Considered Options

- A cloud-IAM-style authorization system.
- Cedar as the control-plane authorization system.
- Project policy overriding platform baseline policy.
- Agents reading secrets or holding cloud credentials directly.
- Building a full observability platform into the kernel.
- Putting Temporal, Cedar, real models, and Git execution into M1.

## Consequences

The kernel provides only PathRun status, events, evidence, basic metrics, and trace references. APIs start at v1alpha1, definitions are pinned by digest, and running PathRuns keep their original semantics. Acceptance is five demo scenes: normal rollback, over-privileged proposal denied, gate feedback and correction, worker recovery without duplicate side effects, and agent/model replacement under the same Golden Path. M1 proves the resource model and authorization semantics; M2 connects Temporal, Cedar, and config rollback execution. The project name is Agentic Platform Kernel, API group envkernel.io, repository language English, Chinese for articles and interview narrative, license Apache-2.0.
