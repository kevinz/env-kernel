# Kernel boundary and runtime semantics

The kernel contains only the Project/ownership resource model, Golden Path and PathRun contracts, identity and authorization boundaries, gates, durable execution, and evidence. Agent bodies, concrete tools, UI, model gateways, knowledge bases, and full observability platforms sit outside the kernel. Agents, executors, and controllers use separate identities; Golden Paths use a limited declarative DSL interpreted by Temporal; gates return only Allow, Deny, RejectWithFeedback, or RequireApproval, with risk determined deterministically rather than by the model.

## Considered Options

- Treating the agent framework, tools, or UI as part of the kernel.
- Sharing one powerful identity across agent, executor, and controller.
- Writing each Golden Path as bespoke workflow code.
- Letting the model classify its own risk or output free-form gate decisions.
- Giving the agent unrestricted project context.
- Unlimited agent self-repair after failed verification.

## Consequences

Agents receive controlled context bundles rather than raw project data. High-risk work enforces separation of duties. Failure handling prefers not expanding damage: bounded idempotent retries, compensation after failed verification, and human escalation when outcomes are uncertain. Evidence serves both audit and improvement, while offline evaluation remains separate from online gates.
