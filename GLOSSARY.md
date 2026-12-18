# Agentic Platform Kernel Glossary

The environment-centred kernel in which agents live, act through Golden Paths, and are constrained by ownership, gates, and evidence.

## Language

**Project**:
An ownership container for one application system in one environment. It owns the DevOps, infrastructure, agent, and context resources that belong to that system-environment pair.
_Avoid_: Workspace, tenant, namespace as a domain term

**Provider Project**:
A **Project** that owns shared capabilities consumed by other Projects.
_Avoid_: Platform namespace

**Agent**:
A probabilistic resident of a **Project** that reads authorised context and proposes or performs actions only through a **Golden Path**.
_Avoid_: Bot, assistant, worker

**Golden Path**:
A versioned, inspectable route for accomplishing a class of work inside a **Project**, combining probabilistic agent steps with deterministic gates, approvals, execution, and verification.
_Avoid_: Workflow, pipeline, playbook as synonyms

**PathRun**:
One execution instance of a **Golden Path**, with pinned definition versions, inputs, state, decisions, and evidence.
_Avoid_: Job, task, workflow instance as the domain term

**Gate**:
A deterministic decision point that allows, denies, returns feedback for correction, or requires approval before a **PathRun** may continue.
_Avoid_: Guardrail as a synonym

**ToolGrant**:
The declared scope within which an **Agent** or executor may use tools against target resources.
_Avoid_: Permission list, allowlist

**EvidenceBundle**:
The sealed audit record for a **PathRun**, linking inputs, context references, proposals, gate decisions, approvals, execution, and verification.
_Avoid_: Log bundle, trace dump

**Native Owned Resource**:
A resource whose lifecycle and state are owned inside a **Project**.
_Avoid_: Internal resource

**Bound Resource**:
An external resource brought into a **Project** ownership graph through an explicit binding, while its underlying system remains external.
_Avoid_: Imported resource

**External Unowned Resource**:
A resource that can only be referenced from a **Project**, not owned or fully controlled by it.
_Avoid_: Legacy resource as a category name

**Executor**:
The non-proposing actor that performs approved tool actions for a **PathRun** under a separate identity from the **Agent**.
_Avoid_: Worker as the domain term

**Context Bundle**:
The controlled set of references, summaries, and evidence supplied to an **Agent** for one **PathRun**.
_Avoid_: Prompt context, raw context

**Approval**:
A recorded human decision that allows or rejects a specific high-risk step in a **PathRun**.
_Avoid_: Confirmation, sign-off as resource names

**ResourceBinding**:
The **Project**-local declaration that connects a target resource to the ownership graph as bound, shared, or external.
_Avoid_: ExternalRef as the only category

**Trigger**:
An authenticated event source declaration that may start a **PathRun** when its conditions match.
_Avoid_: Webhook as the domain term

**Tool Adapter**:
A registered execution boundary that exposes one tool capability with schema, risk, idempotency, verification, and compensation contracts.
_Avoid_: Plugin, connector as synonyms
