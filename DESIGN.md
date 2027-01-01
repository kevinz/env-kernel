# Agentic Platform Kernel POC 设计稿

- 状态：历史草稿（v0.2，M1 实施规格；以当前代码为准）
- 日期：2026-12-17
- 定位：环境为中心、Agent 居住其中的平台内核 POC
- 第一个住户：SRE Agent
- 核心组件：Kubernetes API Server / CRD / Controller + Temporal + Git + Policy + Evidence

> **文档状态说明**：本文是 M1 阶段的 v0.2 历史设计草稿，仅供理解演进脉络。随着实现推进，部分概念与字段已与本文发生漂移（包括但不限于 `PathRun` phase 枚举、`Approval` 字段结构、`Project` Namespace 标签 `envkernel.io/project|environment|risk`、Gate 决策 `RequireApproval`、`EvidenceBundle.status.uri`）。**所有 phase、标签、字段定义均以 [`api/v1alpha1/types.go`](api/v1alpha1/types.go) 及当前代码为准**；当前已实证范围与诚实边界请看 [`README.md`](README.md) 与 [`DEMO.md`](DEMO.md)。

## 1. 一句话定义

这不是一个新的 Agent Framework，也不是一个聊天机器人外壳。

它是一个 **Agentic Platform Kernel**：平台供给上下文、触发、身份、权限边界、Golden Path、Gate、执行通道和证据闭环；Agent 本体保持薄、可替换，只在环境允许的边界内做概率性判断和提议。

核心命题：

> Agent 本体层会趋同，差异化在环境供给层。企业真正需要建设的不是“更聪明的 Agent”，而是让 Agent 能安全居住、被约束、被验证、被审计的环境。

SRE Agent 是这个环境里的第一个典型应用，不是平台定位本身。

## 2. 为什么现在做

1. 论点已经形成：环境为中心、Golden Path、Hybrid Path、动态身份、确定性 Gate、资源模型。
2. 已经在真实面试沟通中讲过，需要从“我认为”升级为“我搭了一个可演示的内核”。
3. 现有算力足够：5070 WSL 跑控制面与 Worker，3060 常驻 Qwen2.5-7B 提供 OpenAI-compatible 模型端点。
4. POC 本身可以成为面试证据、专业输出素材和后续平台设计讨论的共同对象。

## 3. 目标与非目标

### 3.1 目标

Kernel 第一版只证明五条不变量：

1. **资源模型成立**
   - Environment、Agent、Golden Path、PathRun、ToolGrant、Approval、Evidence 都有 ownership、spec/status、统一 API。
   - 状态可查询、可 watch、可审计。

2. **Agent 被环境约束**
   - Agent 只能读取被授权的上下文并提交提议。
   - Agent 不能直接执行高危动作。
   - 身份短期、动态签发，绑定具体 PathRun、ToolGrant 和目标资源。

3. **Hybrid Golden Path 成立**
   - 概率步骤由 Agent 生成候选方案。
   - 确定性 Gate 负责允许、拒绝、打回修正或要求人工审批。

4. **长流程可恢复**
   - 等待审批、工具超时、Worker 重启后，PathRun 能恢复。
   - 不依赖进程内存保存流程状态。

5. **证据闭环成立**
   - 输入、上下文引用、Agent 提议、Gate 决策、审批、执行、验证、反馈都进入 EvidenceBundle。
   - 事后能回答：谁触发、Agent 看到了什么、提议了什么、为什么被允许、执行了什么、结果如何。

### 3.2 非目标

第一版明确不做：

- Web UI / Console
- 通用 Agent Framework
- 通用 MCP Gateway
- 多集群联邦
- 真实容器调度与 Sandbox 运行时
- 复杂 Ontology / 知识图谱
- Skill 市场、插件市场
- 多租户计费、FinOps、配额体系
- 完整可观测平台
- 自动生成 Golden Path 的元 Agent
- 接入真实生产系统执行变更

这些可以是后续扩展，但不能进入 Kernel 第一版。

## 4. 总体架构

```text
                         ┌────────────────────────────┐
                         │        Git Repository       │
                         │ GoldenPath / Policy / Skill │
                         │ Prompt / Runbook / Config   │
                         └──────────────┬─────────────┘
                                        │ pinned revision + digest
                                        ▼
┌──────────────┐   create/watch   ┌────────────────────────────┐
│ Human / Alert│ ───────────────► │ Kubernetes API Server       │
│ Schedule     │                  │ CRD + RBAC + Admission      │
└──────────────┘                  │ Namespace = Environment     │
                                  └──────────────┬─────────────┘
                                                 │ watch
                                                 ▼
                                  ┌────────────────────────────┐
                                  │ Kernel Controller           │
                                  │ reconcile / status project  │
                                  │ ensure workflow / finalizer │
                                  └──────────────┬─────────────┘
                                                 │ start/signal/query
                                                 ▼
                                  ┌────────────────────────────┐
                                  │ Temporal Workflow           │
                                  │ Golden Path execution       │
                                  │ wait / retry / compensate   │
                                  └───────┬──────────┬─────────┘
                                          │          │
                              Agent Step  │          │ Tool / Gate Activities
                                          ▼          ▼
                              ┌────────────────┐  ┌────────────────────┐
                              │ Thin Agent     │  │ Policy / Tool      │
                              │ model + skill  │  │ Cedar + Adapter    │
                              └────────────────┘  └─────────┬──────────┘
                                                            │
                                                            ▼
                                                  ┌────────────────────┐
                                                  │ Target System      │
                                                  │ mock app / Git PR  │
                                                  │ metrics / config   │
                                                  └────────────────────┘

所有步骤写入 EvidenceBundle；PathRun.status 只保存粗粒度投影和证据引用。
```

### 4.1 分层职责

| 层 | 职责 | 不负责 |
|---|---|---|
| Kubernetes API Server | 资源模型、ownership、RBAC、watch、status、准入校验 | 流程执行、复杂查询、大对象存储 |
| Controller | 资源收敛、确保 Workflow 存在、状态投影、清理 | 长时间等待、业务分支、外部副作用编排 |
| Temporal | 长流程、Timer、Signal、Retry、补偿、步骤历史 | 资源 ownership、统一资源 API |
| Agent | 理解上下文、生成候选方案、根据 Gate evidence 修正 | 直接执行高危动作、绕过 Policy |
| Policy / Gate | 确定性授权、风险判断、验证 | 概率性推理 |
| Tool Adapter | 受控执行外部动作、幂等、结果回传 | 决定是否应该执行 |
| Git | 版本化定义、变更提案、审计来源 | 运行时状态 |
| Evidence Store | 完整证据、日志、trace、artifact | 期望态管理 |

## 5. 核心设计原则

### 5.1 资源为中心，而不是 API 过程调用为中心

平台对外暴露资源，不暴露一堆过程式 RPC。

资源必须具备：

- `metadata.namespace`：ownership 边界
- `metadata.uid`：不可变身份
- `metadata.generation`：spec 版本
- `spec`：期望态
- `status`：实际态投影
- `status.conditions`：标准化状态条件
- ownerReference / finalizer：生命周期关系

### 5.2 Project 是环境容器，Namespace 是其实现

SRE Agent 不是漂浮在企业系统之外调用一堆 CLI，而是居住在一个 **Project 环境容器**里。

Project 内归属该项目的全部资源：

- DevOps 资源：Application、Pipeline、Release、Config、FeatureFlag、GoldenPath、PathRun
- Infra 资源：Environment、Cluster、Database、Queue、DNS、Certificate、SecretRef
- Agent 资源：AgentDefinition、Trigger、ToolGrant、Approval、EvidenceBundle
- 上下文资源：Dataset、Dashboard、SLO、Runbook、Skill

第一版不新造 `Project` / `Environment` CRD，直接使用 Kubernetes Namespace 实现 Project 容器与 ownership 边界。资源只要被建模进 Project 并通过 API Server 访问，就优先复用 Namespace + RBAC 做 Authz；只有动作离开 API Server、或授权取决于 spec 引用与运行时参数时，才需要额外机制。

Namespace 通过 labels 声明属性：

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: team-payments-prod
  labels:
    envkernel.io/environment: "true"
    envkernel.io/team: payments
    envkernel.io/env-type: prod
    envkernel.io/risk-tier: high
```

Provider 与 Consumer 分 namespace：

- Provider namespace：平台团队维护 GoldenPath 模板、Policy、Tool Adapter 注册信息。
- Consumer namespace：业务/SRE 团队拥有 AgentDefinition、PathRun、ToolGrant、Approval、Evidence 索引。

共享运行时，分离 ownership。

#### 理想态与非理想态：Ownership-first，残余外部化处理

理想态是把尽可能多的资源 ownership 收进 Project：资源有明确归属、spec/status、统一 API，授权自然统一到 Namespace + RBAC。这是 Kernel 的主方向，不应因为外部系统复杂就放弃统一 ownership 模型。

但内核必须同时处理非理想情况。现实中总有资源无法完全收进 Project，或只能以引用方式存在：

| 资源形态 | 例子 | Ownership | Authz |
|---|---|---|---|
| Native Owned | GoldenPath、PathRun、Application、Config、SLO | Project 内原生资源 | K8s RBAC |
| Bound / Claimed | 已有 Git 仓库、云数据库、DNS Zone、Feature Flag 项目被绑定进 Project | Project 内有 Binding/Claim 资源，外部实体仍在原系统 | RBAC 管 Binding 与调用权，Cedar 管外部操作参数与上下文 |
| Shared Provider | 平台共享模型端点、共享 Dataset、跨 Project 基础服务 | Provider Project 拥有，Consumer Project 引用 | RBAC 自定义 `use`/`invoke` verb + Admission 引用检查，Cedar 管配额/数据分类等上下文 |
| External Unowned | 遗留系统、SaaS、第三方 API、人工流程 | 无法真正 ownership，只能登记为 ExternalRef | 默认更严格：Cedar + Approval + Credential Broker + Evidence |

关键区分：**统一的是 ownership 模型，不等于所有执法点都只有 RBAC。**

- 资源能收进 Project，就收进来，用 RBAC。
- 资源收不进来，就在 Project 内建立 Binding/ExternalRef，把它纳入 ownership 图谱，但不假装已经完全控制外部系统。
- 外部操作的残余风险，用 Cedar、Approval、Credential Broker 和 Evidence 兜底。
- 随着平台演进，External Unowned 应逐步升级为 Bound/Claimed，再升级为 Native Owned。

这样 Kernel 既有理想态方向，也不会在真实企业环境里一碰到遗留系统就失效。

### 5.3 Proposer 与 Executor 分离

Agent 是 proposer，不是 executor。

- Agent 可以读上下文、生成 proposal、根据 Gate 反馈修正。
- Executor 才能调用 Tool Adapter 执行变更。
- Agent 身份与 Executor 身份分离。
- 高危动作必须经过 Policy Gate，必要时经过 Human Approval。

这是 Kernel 的安全核心。没有这条分离，Golden Path 很容易退化成“给 Agent 一个更漂亮的 CLI”。

### 5.4 定义版本必须 pin 住

PathRun 创建时必须固定：

- GoldenPath version / digest
- Policy bundle digest
- AgentDefinition generation
- Skill / Prompt source digest
- ToolGrant version

流程运行中 Git 定义变化，不应改变正在运行的 PathRun 语义。

模型可以记录实际使用的 model id 和 endpoint，但模型替换不应改变 Gate、Policy 和 ToolGrant。

### 5.5 CRD 只存句柄和投影，不存大对象

CRD / etcd 只保存：

- 期望态
- 粗粒度状态
- 引用
- digest
- 小型决策摘要

不保存：

- 完整日志
- 完整 trace
- 大型 artifact
- 高频指标
- Workflow 全历史
- 大段模型输出

这些进入 Evidence Store、Temporal History、指标系统或 Git。

## 6. 资源模型

API Group 暂定：

```text
envkernel.io/v1alpha1
```

第一版资源：

| 资源 | Scope | 作用 |
|---|---|---|
| `AgentDefinition` | Namespaced | 定义一个可居住在环境中的 Agent |
| `GoldenPath` | Namespaced | 定义一条可执行路径及其版本来源 |
| `PathRun` | Namespaced | 一次 Golden Path 执行的资源句柄 |
| `Trigger` | Namespaced | 触发器定义：告警、定时、Webhook、人工 |
| `ToolGrant` | Namespaced | Agent/Executor 可使用的工具与资源范围 |
| `Approval` | Namespaced | 人工审批请求与决策 |
| `EvidenceBundle` | Namespaced | 证据包索引、digest、存储位置 |

暂不引入 `Application` CRD。第一版目标系统通过 `targetRef` 和 Context Provider 接口引用，避免过早建模业务实体。

### 6.1 AgentDefinition

AgentDefinition 描述 Agent 的身份、模型、Skill、Prompt 和可用授权，不把大段 Prompt 内联进 CRD。

```yaml
apiVersion: envkernel.io/v1alpha1
kind: AgentDefinition
metadata:
  name: sre-agent
  namespace: team-payments-prod
spec:
  role: sre-remediation-proposer
  modelRef:
    provider: openai-compatible
    endpointRef:
      name: qwen-local
    model: qwen2.5-7b-instruct
  skillRefs:
    - name: sre-diagnosis
      source:
        repo: https://github.com/example/agent-skills
        revision: main
        path: sre/diagnosis/SKILL.md
        digest: sha256:...
  promptRef:
    source:
      repo: https://github.com/example/agent-skills
      revision: main
      path: sre/remediation/prompt.md
      digest: sha256:...
  toolGrantRefs:
    - name: sre-readonly-context
    - name: sre-config-proposal
  limits:
    maxSteps: 8
    maxGateRetries: 3
status:
  observedGeneration: 1
  conditions:
    - type: Ready
      status: "True"
      reason: DefinitionResolved
```

设计要点：

- AgentDefinition 是声明，不是运行实例。
- Prompt / Skill 只存引用和 digest。
- ToolGrant 单独建模，避免把权限埋进 Agent 定义。
- 模型是可替换依赖，不是平台核心。

### 6.2 GoldenPath

GoldenPath 定义步骤图。第一版只支持有限步骤类型，避免做成图灵完备 DSL。

支持的 step type：

- `agent`：概率步骤，生成结构化 proposal
- `gate`：确定性检查
- `approval`：人工审批
- `tool`：受控工具执行
- `verify`：指标或状态验证
- `compensate`：补偿动作

```yaml
apiVersion: envkernel.io/v1alpha1
kind: GoldenPath
metadata:
  name: sre-config-rollback
  namespace: team-payments-prod
spec:
  version: v1
  source:
    repo: https://github.com/example/golden-paths
    revision: main
    path: sre/config-rollback/path.yaml
    digest: sha256:...
  inputSchemaRef:
    name: sre-incident-input
  steps:
    - name: diagnose
      type: agent
      agentRef: sre-agent
      outputSchema: DiagnosisProposal
    - name: propose-change
      type: agent
      agentRef: sre-agent
      outputSchema: ChangeProposal
    - name: policy-gate
      type: gate
      gateRef: config-change-policy
      onReject: propose-change
      maxRetries: 3
    - name: approval
      type: approval
      when: gate.risk == "high"
    - name: execute
      type: tool
      toolRef: git-change-applier
    - name: verify
      type: gate
      gateRef: slo-recovery
      onFailure: compensate
    - name: compensate
      type: compensate
      toolRef: git-change-reverter
status:
  observedGeneration: 1
  resolvedDigest: sha256:...
  conditions:
    - type: Ready
      status: "True"
      reason: PathResolved
```

设计要点：

- GoldenPath 是版本化契约。
- Step 只能引用已注册的 Agent、Gate、Tool。
- `onReject` 形成 Hybrid Loop：Agent 根据 Gate evidence 修正后重试。
- 不支持任意代码嵌入 Path 定义。

### 6.3 PathRun

PathRun 是一次执行的资源句柄，也是用户、Agent、审计系统共同面对的对象。

```yaml
apiVersion: envkernel.io/v1alpha1
kind: PathRun
metadata:
  name: incident-20261217-001
  namespace: team-payments-prod
  labels:
    envkernel.io/golden-path: sre-config-rollback
    envkernel.io/trigger: slo-burn-alert
spec:
  goldenPathRef:
    name: sre-config-rollback
    version: v1
    digest: sha256:...
  agentRef:
    name: sre-agent
  triggerRef:
    name: slo-burn-alert
  targetRef:
    kind: ExternalApplication
    name: payment-api
    environment: prod
  inputs:
    incidentId: INC-001
    severity: high
    symptom: p99-latency-burn
  dedupeKey: slo-burn:payment-api:20261217-001
status:
  phase: WaitingApproval
  workflowId: pathrun-<uid>
  currentStep: approval
  observedGeneration: 1
  gateResults:
    - name: policy-gate
      decision: AllowWithApproval
      risk: high
      reason: production config change
      evidenceRef: evidence://incident-20261217-001/gates/policy-gate.json
  approvalRef:
    name: incident-20261217-001-approval
  evidenceRef:
    name: incident-20261217-001
  conditions:
    - type: WorkflowStarted
      status: "True"
    - type: GatePassed
      status: "True"
    - type: Approved
      status: "False"
      reason: WaitingForHuman
    - type: Ready
      status: "False"
      reason: WaitingApproval
```

PathRun phase：

```text
Pending
Running
WaitingApproval
Executing
Verifying
Compensating
Succeeded
Rejected
Failed
Cancelled
```

设计要点：

- `spec` 创建后原则上不可变；修正输入应创建新的 PathRun 或显式 supersede。
- `status.phase` 是粗粒度投影，不复制 Temporal 全部历史。
- `workflowId` 由 PathRun UID 派生，保证幂等。
- `dedupeKey` 防止同一告警重复创建 PathRun。

### 6.4 Trigger

> **Superseded by [ADR-0012](docs/adr/0012-remove-trigger-crd-and-pathrun-dedupe.md) (2027-01-01)：** `Trigger` CRD 与 `PathRun.spec.triggerRef` 已从内核删除（核心资源由 9 个收敛为 8 个 CRD）；告警、定时与 CI 事件源归外部接入方（Alertmanager / CI / CronJob），内核仅在 `PathRun` 层执行同命名空间活跃 `spec.dedupeKey` best-effort 去重。本节及文中涉及 `Trigger` 的段落仅作 v0.2 历史设计草稿保留，不改写原文。

Trigger 是资源，不是散落在各系统里的 Webhook 配置。

```yaml
apiVersion: envkernel.io/v1alpha1
kind: Trigger
metadata:
  name: slo-burn-alert
  namespace: team-payments-prod
spec:
  type: alert
  goldenPathRef:
    name: sre-config-rollback
    version: v1
  agentRef:
    name: sre-agent
  dedupe:
    keyTemplate: "slo-burn:{{target}}:{{window}}"
    ttl: 30m
  inputMapping:
    incidentId: "{{alert.incidentId}}"
    severity: "{{alert.severity}}"
    symptom: "{{alert.symptom}}"
status:
  lastTriggeredAt: "2026-12-17T20:00:00+08:00"
  conditions:
    - type: Ready
      status: "True"
```

第一版 Trigger 类型：

- `manual`：人工创建 PathRun
- `alert`：模拟告警注入
- `schedule`：定时触发
- `webhook`：HTTP 触发

Kernel 只实现 manual + alert 模拟；schedule/webhook 保留模型。

### 6.5 ToolGrant

ToolGrant 是权限边界的核心资源。它回答：

- 谁可以使用工具
- 可以对哪些资源做什么操作
- 在什么条件下允许
- 是否需要审批
- 授权有效期多久

```yaml
apiVersion: envkernel.io/v1alpha1
kind: ToolGrant
metadata:
  name: sre-config-proposal
  namespace: team-payments-prod
spec:
  subjectRef:
    kind: AgentDefinition
    name: sre-agent
  tools:
    - name: context-reader
      operations: [read]
      resources:
        - kind: ExternalApplication
          name: payment-api
    - name: git-change-proposer
      operations: [propose]
      resources:
        - kind: GitRepository
          name: payment-api-config
      constraints:
        allowedPaths:
          - config/prod/**
        forbiddenPaths:
          - secrets/**
        maxFilesChanged: 3
    - name: git-change-applier
      operations: [apply]
      resources:
        - kind: GitRepository
          name: payment-api-config
      constraints:
        requiresApprovalWhen:
          environment: prod
          risk: high
  expiresAt: "2027-01-17T00:00:00+08:00"
status:
  conditions:
    - type: Ready
      status: "True"
      reason: GrantActive
```

设计要点：

- ToolGrant 不是简单的 tool allowlist。
- 授权粒度是 `subject + operation + resource + constraints`。
- Agent 的 propose 权限与 Executor 的 apply 权限必须分离。
- Tool Adapter 执行前必须再次校验，不能只依赖准入阶段。

### 6.6 Approval

Approval 把人工审批也资源化，避免审批只存在于聊天窗口或工单系统里。

```yaml
apiVersion: envkernel.io/v1alpha1
kind: Approval
metadata:
  name: incident-20261217-001-approval
  namespace: team-payments-prod
  ownerReferences:
    - apiVersion: envkernel.io/v1alpha1
      kind: PathRun
      name: incident-20261217-001
      uid: <pathrun-uid>
spec:
  pathRunRef:
    name: incident-20261217-001
  step: approval
  request:
    summary: Apply production config rollback for payment-api
    risk: high
    proposalRef: evidence://incident-20261217-001/proposals/change.json
    gateEvidenceRef: evidence://incident-20261217-001/gates/policy-gate.json
  decision:
    state: Pending
status:
  conditions:
    - type: Pending
      status: "True"
```

审批人通过更新 `spec.decision` 表达期望决策：

```yaml
spec:
  decision:
    state: Approved
    decidedBy: ben
    decidedAt: "2026-12-17T20:10:00+08:00"
    comment: Approved for POC demo
```

Controller 观察到 decision 后，向 Temporal Workflow 发送 signal，并更新 Approval status。

设计要点：

- Approval 是资源，有 ownership 和审计轨迹。
- Temporal 只接收 signal，不直接拥有审批记录。
- 审批超时、拒绝、撤回都必须有明确状态。

### 6.7 EvidenceBundle

EvidenceBundle 是证据索引，不是证据本体仓库。

```yaml
apiVersion: envkernel.io/v1alpha1
kind: EvidenceBundle
metadata:
  name: incident-20261217-001
  namespace: team-payments-prod
  ownerReferences:
    - apiVersion: envkernel.io/v1alpha1
      kind: PathRun
      name: incident-20261217-001
      uid: <pathrun-uid>
spec:
  pathRunRef:
    name: incident-20261217-001
status:
  location: file:///workspace/agentic-platform-poc/evidence/incident-20261217-001/
  digest: sha256:...
  artifacts:
    - name: trigger.json
      digest: sha256:...
    - name: context.json
      digest: sha256:...
    - name: proposal.json
      digest: sha256:...
    - name: gate-result.json
      digest: sha256:...
    - name: approval.json
      digest: sha256:...
    - name: execution.json
      digest: sha256:...
    - name: verification.json
      digest: sha256:...
  conditions:
    - type: Sealed
      status: "True"
      reason: PathRunCompleted
```

第一版 Evidence Store 用本地文件目录；接口预留对象存储。

## 7. Controller 设计

Controller 只做资源收敛，不做长流程编排。

### 7.1 Reconcile 职责

对 PathRun：

1. 校验 GoldenPath、AgentDefinition、ToolGrant 是否存在且 Ready。
2. 固定 GoldenPath digest、Policy digest、Agent generation。
3. 创建 EvidenceBundle 索引资源。
4. 确保 Temporal Workflow 已启动。
   - Workflow ID：`pathrun-<uid>`
   - 已存在则不重复启动。
5. 查询 Workflow 粗粒度状态，投影到 PathRun.status。
6. 观察 Approval decision，向 Workflow 发送 signal。
7. PathRun 进入终态后，seal EvidenceBundle。
8. 处理 finalizer 与清理。

对 GoldenPath：

1. 拉取 Git 中指定 revision 的 Path 定义。
2. 校验 digest。
3. 校验 step 引用的 Agent/Gate/Tool 是否存在。
4. 更新 Ready condition。

对 Trigger：

1. 校验目标 GoldenPath 与 Agent。
2. 维护 dedupe 状态。
3. 接收模拟告警时创建 PathRun。

### 7.2 Controller 不做什么

- 不直接调用模型。
- 不直接执行工具。
- 不等待人工审批。
- 不实现重试退避和补偿流程。
- 不保存流程历史。

这些属于 Temporal。

## 8. Temporal Workflow 设计

### 8.1 Workflow 输入

```json
{
  "pathRun": {
    "namespace": "team-payments-prod",
    "name": "incident-20261217-001",
    "uid": "<uid>"
  },
  "goldenPath": {
    "name": "sre-config-rollback",
    "version": "v1",
    "digest": "sha256:..."
  },
  "agent": {
    "name": "sre-agent",
    "generation": 1
  },
  "target": {
    "kind": "ExternalApplication",
    "name": "payment-api",
    "environment": "prod"
  },
  "inputs": {
    "incidentId": "INC-001",
    "severity": "high",
    "symptom": "p99-latency-burn"
  },
  "evidenceLocation": "file:///workspace/agentic-platform-poc/evidence/incident-20261217-001/"
}
```

### 8.2 Activity 类型

| Activity | 作用 | 幂等要求 |
|---|---|---|
| `LoadContext` | 读取指标、日志摘要、Git 变更、Runbook | 只读，可重试 |
| `RunAgentStep` | 调用模型生成结构化 proposal | 记录输入/输出 digest |
| `EvaluateGate` | 执行 Policy / Metric Gate | 纯判断，可重试 |
| `CreateApproval` | 创建 Approval 资源 | 以 PathRun UID + step 幂等 |
| `WaitApproval` | 等待 Temporal signal | 支持超时 |
| `ExecuteTool` | 调用 Tool Adapter 执行变更 | 必须使用 operation id 幂等 |
| `VerifyOutcome` | 检查指标或目标状态 | 只读，可重试 |
| `Compensate` | 执行补偿/回滚 | 必须幂等 |
| `WriteEvidence` | 写证据 artifact 并更新 digest | 内容寻址或覆盖写 |

### 8.3 Hybrid Loop

```text
Agent Proposal
   │
   ▼
Policy Gate ── Allow ─────────────► Approval / Execute
   │
   ├── AllowWithApproval ─────────► Human Approval
   │
   ├── RejectWithFeedback ────────► Agent 修正 Proposal
   │                                  │
   │                                  └──── 回到 Policy Gate
   │
   └── Deny ──────────────────────► PathRun Rejected
```

Gate 返回结构：

```json
{
  "decision": "RejectWithFeedback",
  "risk": "medium",
  "reasons": [
    {
      "code": "PATH_NOT_ALLOWED",
      "message": "Proposal modifies secrets/prod/token.yaml, which is outside ToolGrant scope.",
      "evidence": {
        "path": "secrets/prod/token.yaml",
        "allowedPaths": ["config/prod/**"]
      }
    }
  ],
  "retryable": true
}
```

Agent 修正时只能看到 Gate evidence 和原始上下文，不能绕过 Gate 直接执行。

### 8.4 幂等与副作用

Temporal Activity 是 at-least-once 执行语义。所有外部副作用必须幂等。

Operation ID 规则：

```text
operationId = hash(pathRunUID + stepName + proposalDigest)
```

注意：不要把 attempt 次数放入 operation ID。重试同一 proposal 时，Tool Adapter 应识别为同一操作。

如果 proposal 内容变化，digest 变化，生成新的 operation ID。

### 8.5 Workflow 版本

GoldenPath 定义是数据，Workflow 是解释器。

第一版采用通用解释器：

```text
GoldenPath YAML -> Temporal Workflow Interpreter -> Activities
```

约束：

- Step type 有限。
- 条件表达式有限。
- 不允许任意代码。
- PathRun pin 住 GoldenPath digest。

这样可以避免每条 Golden Path 都写一份 Workflow 代码，也避免 DSL 失控。

## 9. 身份与 Authz 设计

先划清边界：**不引入云 IAM 式的复杂授权体系。**

- **控制面资源 Authz：只用 Kubernetes RBAC。**
  - 谁能创建、读取、更新、删除 `AgentDefinition`、`GoldenPath`、`PathRun`、`ToolGrant`、`Approval` 等 CRD，由 Namespace + Role/ClusterRole + RoleBinding 决定。
  - `status` 子资源单独授权，只有 Controller 能写。
  - Approval 的决策更新只授予审批人角色。
  - 不再叠加一套云 IAM 的 principal / role / policy / resource hierarchy / inheritance 模型。

- **数据面 Authz：单独做轻量、本地、确定性的运行时授权。**
  - 判断对象不是 CRD CRUD，而是 Agent/Executor 对外部目标资源的实际操作。
  - 例如：能否修改某个 Git 路径、文件数是否超限、是否触碰 secrets、生产变更是否已审批。
  - 这类上下文条件 RBAC 表达不了，也不应该硬塞进 RBAC。
  - Cedar 是数据面 Authz 的建模与求值技术，不是引入整套云 IAM。

- **Admission 只做对象合法性校验。**
  - ValidatingAdmissionPolicy / CEL 检查 CRD 字段不变量，例如 PathRun spec 创建后不可变、ToolGrant 必须声明资源范围。
  - 它不替代 RBAC，也不承担运行时 Authz。

一句话：

> 控制面靠 K8s RBAC 管资源，数据面靠轻量 Policy Engine 管实际操作；两者不混成一套云 IAM。

#### Golden Path 调用也走 RBAC，但需要引用授权检查

Agent 能否调用某条 Golden Path，本质上是控制面 Authz，应由 RBAC 表达。推荐定义自定义 verb：

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: sre-agent-runner
  namespace: team-payments-prod
rules:
  - apiGroups: ["envkernel.io"]
    resources: ["goldenpaths"]
    resourceNames: ["sre-config-rollback"]
    verbs: ["get", "run"]
  - apiGroups: ["envkernel.io"]
    resources: ["pathruns"]
    verbs: ["create", "get", "list", "watch"]
```

注意一个实现细节：单纯授予 `create pathruns`，RBAC 并不知道新 PathRun 的 `spec.goldenPathRef` 指向哪条路径。因此 PathRun 创建时，Admission 必须根据请求者身份做一次引用授权检查（SubjectAccessReview 或 ValidatingAdmissionPolicy 的 authorizer CEL）：

```text
requester can run GoldenPath/<spec.goldenPathRef.name>
requester can invoke AgentDefinition/<spec.agentRef.name>
requester can use Target/<spec.targetRef.name>
```

授权结论仍来自 RBAC；Admission 只负责把 spec 里的引用翻译成 RBAC 检查，防止 Controller 成为 confused deputy。同理，Approval 决策要检查审批 verb，并保证 `decidedBy` 等于真实请求者、且不能自批自审。

#### RBAC 之外仍会遇到的 AuthN / Authz

只要资源和动作都在 Project 内、且通过 API Server 以资源操作表达，RBAC 就是主机制。剩余情况集中在边界上：

1. **身份与委托链**
   - 人类 OIDC、Agent ServiceAccount 短期 token、Executor 身份、Controller 身份。
   - 人触发时是 on-behalf-of 还是 Agent 自主身份；委托链如何记录、禁止 impersonation。
   - Trigger / Webhook / 告警来源的签名或 mTLS 认证，防止伪造触发。

2. **离开 API Server 的外部操作**
   - 云 API、主机 SSH、数据库 SQL、DNS、Feature Flag、Git push、工单系统等不在 K8s 资源操作内。
   - 授权取决于参数和上下文：目标环境、变更窗口、冻结期、爆炸半径、文件路径、SQL 范围、命令参数。
   - 这部分由数据面轻量 Authz + Credential Broker 处理，Agent 不直接持有长期外部凭据。

3. **数据读取授权**
   - 能 `get Dataset` 不等于能查询其中全部日志、指标、trace。
   - 数据可能含 Secret、PII、跨 Project 信息，需要数据集范围、字段脱敏和查询审计。

4. **Secret 与凭据使用**
   - RBAC `get secrets` 太粗，Agent 原则上不应直接读 Secret。
   - Executor 在执行时由 Broker 注入短期、限定 audience 和目标的凭据。

5. **Workflow 运行时操作**
   - 谁能 signal、cancel、retry、terminate 一个 PathRun；谁能查询 Temporal Workflow。
   - 这些操作应映射回 PathRun 资源权限，而不是让 Agent 直接持有 Temporal 管理权限。

6. **工具、模型与供应链**
   - 谁能注册 Tool/MCP Server、Skill、Prompt、GoldenPath；版本和 digest 是否可信。
   - 模型端点访问、数据分类、配额和成本上限。

7. **时间与状态条件**
   - 临时提权和 break-glass 需要过期回收，RBAC 本身没有 TTL。
   - 长 PathRun 运行中权限被撤销时，Gate/Execute 前要复查，不能只在启动时查一次。
   - 职责分离：提议者、审批者、执行者不能在高风险场景下合一。

设计原则是尽量把资源和动作收进 Project 资源模型，复用 RBAC；只对离开 API Server 的残余动作做数据面 Authz。

### 9.1 身份模型

第一版身份分三类：

| 身份 | 权限 |
|---|---|
| Agent Identity | 读授权上下文、提交 proposal、读 PathRun 状态 |
| Executor Identity | 调用 Tool Adapter 执行已批准动作 |
| Controller Identity | watch CRD、更新 status、启动 Workflow、发送 signal |

Agent Identity 动态签发，绑定：

- namespace
- agent name
- pathRun UID
- toolGrant name/version
- audience
- expiry

实现上使用 Kubernetes ServiceAccount + TokenRequest 签发短期身份。身份只携带最小上下文，不引入云 IAM 的组织层级、角色继承和策略组合模型。

控制面判断：

```text
subject + verb + resource + namespace -> allow / deny   # Kubernetes RBAC
```

数据面判断：

```text
subject + operation + target resource + runtime context
  -> allow / deny / require approval                    # lightweight policy engine
```

### 9.2 Authz / Policy 分层

| 层 | 技术 | 判断对象 |
|---|---|---|
| Control-plane Authz | Kubernetes RBAC | 谁能 CRUD 哪些 CRD、谁能写 status、谁能审批 |
| Admission Validation | ValidatingAdmissionPolicy / CEL | CRD 元对象字段是否合法 |
| Data-plane Authz | Cedar | Agent/Executor 能否对目标资源执行实际操作 |
| Golden Path Gate | 数据面 Authz + 确定性规则 | Proposal 是否可进入下一步 |
| Verification Gate | 指标/状态查询 | 执行后是否达到目标 |
| Eval | 离线回放 Evidence | Agent 质量、接受率、失败模式 |

Eval 与 Gate 正交：

- Gate 是在线确定性门禁，决定能不能继续。
- Eval 是离线质量评估，决定 Path、Prompt、Skill、模型是否需要改进。

### 9.3 Cedar 数据面 Authz 建模

Cedar 只覆盖 RBAC 之外的残余数据面 authz：动作离开 API Server，或授权取决于运行时参数与上下文时，用 Cedar 建模。

建模四元组：

| 元素 | Kernel 中的映射 |
|---|---|
| Principal | Agent、Executor、HumanApprover、TriggerSource |
| Action | propose、apply、readData、useSecret、executeCommand、pushGit、queryDataset、invokeModel |
| Resource | GitRepository、Application、Dataset、SecretRef、Host、Database、FeatureFlag、ModelEndpoint |
| Context | project、environment、pathRunUid、goldenPath、risk、approvalState、changeWindow、blastRadius、proposalDigest、filesChanged、touchesSecrets |

示例：

```cedar
permit(
  principal == Agent::"team-payments-prod/sre-agent",
  action == Action::"propose",
  resource == GitRepository::"payment-api-config"
) when {
  context.project == "team-payments-prod" &&
  context.environment == "prod" &&
  context.allPathsAllowed == true &&
  context.filesChanged <= 3 &&
  context.touchesSecrets == false
};

permit(
  principal == Executor::"team-payments-prod/path-executor",
  action == Action::"apply",
  resource == GitRepository::"payment-api-config"
) when {
  context.project == "team-payments-prod" &&
  context.approvalState == "Approved" &&
  context.proposalDigest == context.approvedProposalDigest &&
  context.changeWindowOpen == true &&
  context.touchesSecrets == false
};

forbid(
  principal,
  action,
  resource
) when {
  context.touchesSecrets == true
};
```

注意：路径集合、SQL 范围、命令参数这类复杂结构，先由 Tool Adapter 做确定性归一化，提炼成 `allPathsAllowed`、`touchesSecrets`、`blastRadius` 等上下文事实，再交给 Cedar 判断。不要把任意代码或复杂解析塞进策略语言。

Cedar 的职责边界：

- 负责：数据面操作是否允许、是否需要审批、是否因上下文条件拒绝。
- 不负责：身份签发、Project 资源 CRUD、Golden Path 调用权限、审批流程、凭据发放、策略分发系统。
- 执行位置：Golden Path Gate 与 Tool Adapter 本地求值；执行前复查，避免只在 PathRun 启动时判断一次。
- 证据：每次 Cedar 决策的 principal、action、resource、context 摘要、policy digest 和结果写入 EvidenceBundle。

第一版采用 Cedar 建模并求值数据面运行时授权。边界不变：它只做本地、确定性的操作授权，不演化成云 IAM，不接管控制面 CRD 的 Authz。集成形态（嵌入式 SDK 或 sidecar）在 M1 技术验证时确认，但不改变授权模型。

## 10. Git 的角色

Git 不是附件，而是 Golden Path 体系的一部分。

Git 保存：

- GoldenPath 定义
- Policy bundle
- Skill / Prompt
- Runbook
- 目标系统配置
- Agent 提议的变更 patch / PR

CRD 保存：

- repo
- revision
- path
- digest
- version

Controller 或 Worker 在使用前校验 digest。Digest 不匹配时，GoldenPath 不 Ready，PathRun 不启动。

变更提案第一版可以是本地 Git patch；后续再接 GitHub PR。

## 11. SRE 垂直切片

### 11.1 场景

模拟一个支付服务生产配置错误导致 p99 延迟升高：

- 目标应用：`payment-api`
- 环境：`prod`
- 症状：SLO burn alert
- 近期变更：配置仓库中某个超时参数被改小
- Agent 任务：诊断并提议回滚配置
- Gate：检查变更路径、文件数、环境、风险等级
- Approval：生产变更需要人工批准
- Execute：应用 Git patch 到模拟配置仓库
- Verify：模拟指标恢复
- Evidence：完整归档

### 11.2 演示脚本

演示必须包含五个场景：

1. **正常路径**
   - 告警触发 PathRun。
   - Agent 提议回滚配置。
   - Gate 允许但要求审批。
   - 人工批准。
   - Executor 执行。
   - Metric Gate 验证成功。

2. **越权拒绝**
   - Agent 提议修改 `secrets/**` 或超出 ToolGrant 的资源。
   - Gate Deny。
   - PathRun 进入 Rejected。
   - Evidence 记录拒绝原因。

3. **打回修正**
   - Agent 第一次 proposal 不合规。
   - Gate 返回 RejectWithFeedback。
   - Agent 根据 evidence 修正。
   - 第二次通过 Gate。

4. **Worker 恢复**
   - PathRun 等待审批或执行中杀掉 Worker。
   - 重启 Worker。
   - Workflow 恢复，不重复执行已完成副作用。

5. **模型替换**
   - 将 AgentDefinition 的模型从本地 Qwen 切换到另一个 OpenAI-compatible endpoint，或切换为 mock agent。
   - GoldenPath、Policy、ToolGrant 不变。
   - 证明 Agent 本体可替换，环境才是稳定层。

## 12. 部署方案

### 12.1 Phase 0：语义验证

目标：先验证资源模型和执行语义，不纠结部署纯度。

- 5070 WSL：kind 或 k3s
- Controller / Worker：本地进程或容器
- Temporal：dev server 或 Docker Compose
- Evidence：本地文件目录
- 模型：3060 Qwen2.5-7B endpoint
- 目标系统：本地 Git 仓库 + mock metrics

此阶段即使集群具备容器功能，也明确不用 Pod 调度承载业务逻辑；Controller/Worker 可以先以本地进程运行。

### 12.2 Phase 1：Kernel 切片

目标：跑通 SRE 垂直切片。

- CRD 安装
- RBAC
- ValidatingAdmissionPolicy
- Controller
- Temporal Workflow
- Agent Step
- Cedar Gate
- Approval signal
- Tool Adapter
- EvidenceBundle

### 12.3 Phase 2：API Server-only 剥离

目标：证明 Kernel 不依赖容器调度。

最小控制面：

```text
etcd
kube-apiserver
kube-controller-manager（选定 controller）
Kernel Controller
Temporal
Workers
```

不运行：

```text
kube-scheduler
kubelet
kube-proxy
CNI
container runtime
```

保留 kube-controller-manager 的原因：

- Namespace 生命周期
- ServiceAccount token
- Garbage collection
- Finalizer 清理相关控制逻辑

如果完全去掉 controller-manager，就等于自己重写一部分 Kubernetes 控制面，不符合 POC 目标。

### 12.4 Phase 3：可展示化

- 一键启动脚本
- 演示数据重置脚本
- Evidence 查看命令
- 架构图
- README
- 面试讲述稿
- 专业文章素材

UI 仍然不是优先级。CLI + kubectl + Evidence 文件足以证明 Kernel。

## 13. 技术选型建议

| 领域 | 建议 | 理由 |
|---|---|---|
| Controller | Go + controller-runtime | 与 K8s 生态一致，面试可信度高 |
| Temporal Worker | Go | 与 Controller 同语言，减少边界 |
| Agent Step | Go HTTP client 调 OpenAI-compatible API | Agent 本体薄，不引入重框架 |
| Mock Target | Python 或 Go 小服务 | 快速模拟指标与配置 |
| Control-plane Authz | Kubernetes RBAC | CRD 资源权限不另建 IAM |
| Data-plane Authz | Cedar | 本地、确定性、资源级操作授权 |
| Admission | ValidatingAdmissionPolicy / CEL | K8s 原生，减少 webhook 运维 |
| Evidence | 本地文件 + JSON + digest | 简单、可审计、可迁移到对象存储 |
| Git | 本地 Git 仓库起步 | 避免先接 GitHub API |
| Observability | OpenTelemetry trace id 贯穿 | 先做关联，不做完整平台 |

语言决策待确认：推荐 Go 做 Kernel。若为了开发速度选择 Python + Kopf + Temporal Python SDK，也能跑通，但 K8s Controller 生态和长期可信度弱一些。

## 14. 验收标准

Kernel POC 完成时，必须能现场演示并回答以下问题：

1. Agent 的权限边界在哪里定义？
   - 控制面由 K8s RBAC 管 CRD 权限；数据面由 ToolGrant 约束实际操作范围，并由 Cedar 在 Gate/Tool Adapter 本地执法。

2. Agent 提议越权动作会怎样？
   - Gate Deny，PathRun Rejected，Evidence 有记录。

3. Agent 提议不合规但可修正会怎样？
   - Gate RejectWithFeedback，Agent 修正后重试。

4. 人工审批在哪里？
   - Approval 资源 + Temporal signal。

5. Worker 挂了会怎样？
   - Temporal 恢复流程，副作用靠 operation id 幂等。

6. Golden Path 改了会影响正在运行的 PathRun 吗？
   - 不会，PathRun pin 住 digest。

7. 换模型需要改平台吗？
   - 不需要，只改 AgentDefinition modelRef。

8. 为什么不用普通 Workflow 引擎就够了？
   - Workflow 只管过程；Kernel 还提供资源模型、ownership、身份、Policy、Evidence 和统一 API。

9. 为什么用 K8s API Server？
   - 复用成熟的资源模型、Namespace ownership、RBAC、watch、status、admission，而不是自己发明控制面 API。

10. 为什么不用 K8s 容器功能？
    - Kernel 关注的是控制面资源模型，不是工作负载调度。Sandbox/执行环境可以是后续数据面。

## 15. 风险与取舍

### 15.1 范围膨胀

最大风险不是技术做不出来，而是做成完整平台。

控制方法：

- 只做一个 SRE 垂直切片。
- 只支持有限 step type。
- 不做 UI。
- 不接真实生产系统。
- 不做通用插件系统。

### 15.2 CRD 滥用

如果把日志、trace、workflow 历史都塞进 CRD，etcd 会变成瓶颈，模型也会变脏。

控制方法：

- CRD 只存引用、digest、粗粒度状态。
- Evidence 外置。
- Temporal 保存流程历史。

### 15.3 双写真相

Controller、Temporal、Evidence 都可能声称自己是真相。

控制方法：

- `spec` 是意图真相。
- Temporal 是执行过程真相。
- `status` 是投影。
- Evidence 是审计真相。

### 15.4 Agent 不稳定

本地 7B 模型可能输出不稳定。

控制方法：

- Agent 输出必须符合 JSON Schema。
- Gate 反馈结构化。
- 允许有限次修正。
- 演示中保留 mock agent 模式，保证 Kernel 演示不被模型质量绑架。

### 15.5 Policy 过度设计

如果一开始就做完整 IAM，会拖慢 POC。

控制方法：

- 第一版只做 subject/operation/resource/context 四元组。
- Cedar policy 只覆盖 SRE 切片。
- 不做策略管理 UI。

## 16. 里程碑

### M0：设计稿确认

- 确认 Kernel 范围。
- 确认资源模型。
- 确认 Temporal / Controller 分工。
- 确认 SRE 垂直切片。

### M1：CRD 语义 Spike

- 安装 CRD。
- 创建 Namespace、AgentDefinition、GoldenPath、ToolGrant、PathRun。
- 验证 RBAC、status subresource、watch、ValidatingAdmissionPolicy。
- Controller 能观察 PathRun 并更新 status。

### M2：Temporal 执行骨架

- Controller 启动 Workflow。
- Workflow 执行 mock agent step、gate、approval wait、tool step、verify。
- Worker kill 后可恢复。
- Approval decision 通过 signal 进入 Workflow。

### M3：SRE 垂直切片

- 接入本地 Qwen 或 mock agent。
- 接入 Git 配置仓库。
- 接入 Cedar Gate。
- 跑通正常、拒绝、打回修正、审批、验证、Evidence。

### M4：API Server-only 剥离

- 用 etcd + kube-apiserver + kube-controller-manager 替代 kind/k3s。
- 验证不依赖 scheduler/kubelet/container runtime。
- 记录部署代价和限制。

### M5：展示与输出

- README
- 架构图
- 演示脚本
- 面试讲述稿
- 文章提纲

## 17. 已定决策与待确认事项

已定：

1. 项目暂名 Agentic Platform Kernel。
2. Kernel 语言选 Go：Controller、Temporal Worker、Tool Adapter、Cedar 求值同语言。
3. Phase 0 用 kind：优先验证上游 K8s API、CRD、RBAC、Admission 语义；k3s 留作常驻部署候选。
4. Cedar 用嵌入式 Go 实现 `github.com/cedar-policy/cedar-go`，不先做 sidecar。
5. SRE 切片采用生产配置回滚。
6. Approval 第一版用 kubectl 更新 Approval 资源；演示稳定后再补极简 CLI。
7. Evidence 第一版用本地文件目录 + JSON + digest。

仍待确认：

1. 最终项目名是否保留 Agentic Platform Kernel。
2. 是否在 M3 后把演示环境迁到 3060 常驻。
3. API Server-only 剥离是否作为公开演示的一部分，还是只做内部验证。

## 18. 结论

这个 POC 的价值不在于再造一个 Agent，而在于把 Ben 的平台论点做成一个可运行的内核：

- 环境供给上下文、触发、身份、权限、路径、Gate 和证据。
- Agent 在环境中居住，但不能越界。
- Golden Path 把概率判断和确定性控制编排在一起。
- Kubernetes 提供资源模型和控制面 API。
- Temporal 提供长流程执行语义。
- Git 提供版本化定义和变更载体。
- Policy 提供确定性边界。
- Evidence 提供审计和反馈闭环。

如果这条链跑通，SRE Agent 只是第一个住户。后续 Developer Agent、Data Agent、Security Agent 都可以住进同一个环境模型，只是 Golden Path、ToolGrant、Context Provider 和 Gate 不同。

这才是 Agentic Platform 的 Kernel。


---

# Part II：M1/M2 实施规格（v0.2）

## 19. 工程决策

第一版工程栈固定为：

| 领域 | 选择 | 理由 |
|---|---|---|
| 语言 | Go | K8s Controller、Temporal Worker、Tool Adapter、Cedar 同语言 |
| 本地集群 | kind | 验证上游 K8s API、CRD、RBAC、Admission 语义 |
| Controller | controller-runtime | 标准 Operator 模式，status subresource、finalizer、watch 成熟 |
| Workflow | Temporal Go SDK | Signal、Timer、Retry、补偿、Worker 恢复 |
| 数据面 Authz | cedar-go 嵌入式求值 | 本地确定性判断，不引入 sidecar 运维 |
| 模型 | OpenAI-compatible HTTP | 本地 Qwen 与 mock agent 可替换 |
| Evidence | 本地文件 + JSON + SHA-256 | 简单、可审计、后续可迁移对象存储 |
| 目标系统 | 本地 Git 仓库 + mock metrics | 不接真实生产系统 |

不在 M1 引入：Ingress、Service Mesh、Argo CD、OPA、Kyverno、Backstage、向量数据库、UI。

## 20. 仓库布局

```text
agentic-platform-kernel/
  api/
    v1alpha1/
      agentdefinition_types.go
      goldenpath_types.go
      pathrun_types.go
      trigger_types.go
      toolgrant_types.go
      approval_types.go
      evidencebundle_types.go
      groupversion_info.go
  cmd/
    controller/
      main.go
    worker/
      main.go
    kernelctl/
      main.go
  internal/
    controller/
      pathrun_controller.go
      goldenpath_controller.go
      approval_controller.go
    workflow/
      pathrun_workflow.go
      activities.go
      interpreter.go
    agent/
      client.go
      mock.go
      schema.go
    authz/
      cedar.go
      context.go
      policies/
        sre-config-rollback.cedar
    evidence/
      store.go
      digest.go
    gitops/
      repo.go
      proposal.go
    mocktarget/
      metrics.go
      config.go
  config/
    crd/
    rbac/
    admission/
    samples/
      project.yaml
      agentdefinition.yaml
      goldenpath.yaml
      toolgrant.yaml
      pathrun.yaml
  examples/
    sre-config-rollback/
      path.yaml
      policy.cedar
      target-repo/
      demo.sh
  test/
    e2e/
    fixtures/
  docs/
    architecture.md
    demo-script.md
```

原则：

- `api/` 只定义资源契约，不放业务逻辑。
- `internal/workflow/` 只做确定性编排，所有外部副作用进 Activity。
- `internal/authz/` 只做 Cedar 建模与求值，不做身份签发。
- `examples/` 是演示切片，不污染 Kernel 核心。

## 21. API 细化

### 21.1 通用约定

- API Group：`envkernel.io`
- Version：`v1alpha1`
- 所有核心资源均为 Namespaced。
- 所有资源启用 `status` subresource。
- `spec` 表达期望态，`status` 只由 Controller/Worker 投影写入。
- 跨资源引用只允许同 Namespace；跨 Project 引用必须通过 Binding/ExternalRef 显式建模。
- Secret 不内联，只允许 `secretRef`。
- 大对象不进 CRD，只存引用、digest、摘要。

### 21.2 PathRun 不可变性

PathRun 创建后，以下字段不可变：

- `spec.goldenPathRef`
- `spec.agentRef`
- `spec.targetRef`
- `spec.inputs`
- `spec.dedupeKey`

允许变化的只有：

- labels / annotations 中的非语义字段
- `spec.suspend`：暂停/恢复请求
- `spec.cancel`：取消请求

实现方式：ValidatingAdmissionPolicy CEL 比较 `object.spec` 与 `oldObject.spec`。

### 21.3 GoldenPath Step Schema

第一版 Step 只允许：

```yaml
steps:
  - name: string
    type: agent | gate | approval | tool | verify | compensate
    agentRef: string        # type=agent 时必填
    gateRef: string         # type=gate/verify 时必填
    toolRef: string         # type=tool/compensate 时必填
    outputSchema: string    # agent step 输出结构
    when: string            # 有限条件表达式
    onReject: string        # gate 打回目标 step
    onFailure: string       # 失败跳转 step
    maxRetries: int
    timeout: duration
```

约束：

- Step name 在 Path 内唯一。
- `onReject` 只能指向前面的 agent step。
- `compensate` step 不能被正常路径直接执行，只能由失败路径进入。
- 不支持并行 step，第一版只做顺序执行加有限回跳。
- 不支持任意代码、任意 shell、任意 HTTP 调用。

### 21.4 Agent Proposal Schema

Agent 输出必须是结构化 JSON，不接受自由文本直接进入执行链。

```json
{
  "diagnosis": {
    "summary": "p99 latency increased after config change",
    "evidenceRefs": ["metrics://payment-api/p99", "git://payment-api-config/commit/abc"]
  },
  "change": {
    "type": "git-revert",
    "repository": "payment-api-config",
    "paths": ["config/prod/payment-api.yaml"],
    "patchDigest": "sha256:...",
    "rationale": "restore timeout from 200ms to 2000ms"
  },
  "risk": {
    "level": "high",
    "blastRadius": "single-service",
    "rollback": "reapply commit abc"
  }
}
```

Gate 只判断结构化 proposal，不判断模型自然语言质量。自然语言只进 Evidence，不进执行决策。

## 22. RBAC 矩阵

第一版角色：

| 角色 | 主体 | 权限 |
|---|---|---|
| `project-admin` | 人类平台/SRE 管理员 | Project 内资源管理、ToolGrant 管理、GoldenPath 发布 |
| `path-author` | 人类或受控自动化 | 创建/更新 GoldenPath 草稿，不能批准自己的生产 PathRun |
| `sre-agent` | Agent ServiceAccount | 读取上下文资源、读取 GoldenPath、创建 PathRun、读取 PathRun 状态 |
| `path-executor` | Executor ServiceAccount | 读取 PathRun/Approval、更新执行相关状态、调用 Tool Adapter |
| `approver` | 人类审批人 | 读取 Approval、更新 Approval decision |
| `controller` | Controller ServiceAccount | watch 资源、写 status、创建 Approval/EvidenceBundle、发送 Temporal signal |
| `auditor` | 人类或审计系统 | 只读 PathRun、Approval、EvidenceBundle |

关键 RBAC 规则：

- Agent 没有 `update pathruns/status`。
- Agent 没有 `update approvals`。
- Agent 没有 `get secrets`。
- Agent 只有指定 GoldenPath 的 `run` verb。
- Executor 没有创建 GoldenPath/ToolGrant 的权限。
- Approver 不能修改 PathRun spec。
- Controller 是唯一能写核心资源 status 的主体。

## 23. Admission 检查清单

第一版 Admission 只做四类检查：

1. **引用授权**
   - PathRun 创建者必须有 `run goldenpaths/<name>`。
   - PathRun 创建者必须有 `invoke agentdefinitions/<name>`。
   - PathRun 创建者必须有 `use targets/<name>` 或等价 Binding 权限。

2. **不可变性**
   - PathRun 核心 spec 创建后不可变。
   - Approval decision 一旦进入 Approved/Rejected，不可改回 Pending。
   - EvidenceBundle sealed 后不可修改。

3. **职责分离**
   - Approval `decidedBy` 必须等于真实请求者。
   - PathRun 创建者不能批准自己的高风险 Approval。
   - Agent ServiceAccount 不能更新 Approval。

4. **安全不变量**
   - ToolGrant 必须声明资源范围，不允许空范围等于全放行。
   - GoldenPath step 不能引用未注册 Tool。
   - AgentDefinition 不能内联 Secret。
   - ExternalRef 默认 `riskTier: high`，除非管理员显式降级并记录理由。

实现优先 ValidatingAdmissionPolicy + CEL authorizer；CEL 表达不了的引用检查再用 validating webhook。不要一开始就写大 webhook。

## 24. Controller Reconcile 细化

PathRun Controller 伪代码：

```text
reconcile(PathRun):
  if PathRun deleting:
    cancel workflow if running
    remove finalizer when workflow closed or timeout
    return

  ensure finalizer
  resolve GoldenPath / AgentDefinition / ToolGrant
  if unresolved:
    status.phase = Pending
    condition Ready=False reason=ReferenceNotReady
    return requeue

  pin digests into status.resolvedRefs
  ensure EvidenceBundle exists
  ensure Temporal workflow exists:
    workflowId = "pathrun-" + uid
    if not exists: start workflow with pinned inputs
  query workflow coarse state
  project workflow state -> PathRun.status
  if Approval decision changed:
    signal workflow approval decision
  if workflow terminal:
    seal EvidenceBundle
    status.phase = Succeeded / Failed / Rejected / Cancelled
```

Controller 禁止事项：

- 不调用模型。
- 不执行 Git 变更。
- 不等待审批。
- 不根据 Agent 自然语言做决策。
- 不绕过 Admission 的引用授权结论。

## 25. Temporal Workflow 细化

Workflow 输入必须包含 pinned digest，避免运行中定义漂移。

Workflow 状态：

```text
currentStep
proposalDigest
gateDecision
approvalState
operationIds[]
evidenceRefs[]
retryCounts{}
terminalReason
```

Signal：

- `ApprovalDecision`
- `CancelRequested`
- `SuspendRequested`
- `ResumeRequested`

Query：

- `State`：返回 currentStep、phase、waitingReason、evidenceRef

Activity 超时与重试：

| Activity | Timeout | Retry |
|---|---|---|
| LoadContext | 30s | 3 |
| RunAgentStep | 120s | 2 |
| EvaluateGate | 10s | 3 |
| CreateApproval | 10s | 5 |
| ExecuteTool | 60s | 3，必须幂等 |
| VerifyOutcome | 60s | 5 |
| Compensate | 60s | 3，必须幂等 |
| WriteEvidence | 10s | 5 |

Workflow 代码必须确定性：不直接读文件、不直接调用 HTTP、不使用随机数、不依赖 map 遍历顺序。所有外部世界交互进 Activity。

## 26. Cedar Schema 与 Policy 包

第一版 Cedar 只覆盖 SRE 配置回滚切片。

Entity 类型：

```text
Agent
Executor
HumanApprover
GitRepository
Application
Dataset
SecretRef
ModelEndpoint
```

Action：

```text
propose
apply
readData
useSecret
invokeModel
```

Context 字段：

```text
project: String
environment: String
pathRunUid: String
goldenPath: String
risk: String
approvalState: String
proposalDigest: String
approvedProposalDigest: String
changeWindowOpen: Bool
filesChanged: Long
allPathsAllowed: Bool
touchesSecrets: Bool
blastRadius: String
```

Policy 包结构：

```text
policies/
  sre-config-rollback.cedar
  entities.json
  schema.cedarschema
  tests/
    allow-propose.json
    deny-secrets.json
    deny-unapproved-apply.json
    allow-approved-apply.json
```

每次 Cedar 求值必须记录：

- policy digest
- principal
- action
- resource
- context 摘要
- decision
- diagnostic reasons

没有 Evidence 的 Gate 决策视为无效。

## 27. Evidence 格式

每个 PathRun 一个目录：

```text
evidence/<namespace>/<pathrun-name>/
  manifest.json
  trigger.json
  context.json
  proposal-001.json
  gate-001.json
  approval.json
  execution.json
  verification.json
  cedar-decisions.jsonl
  workflow-state.json
```

`manifest.json`：

```json
{
  "pathRun": "team-payments-prod/incident-20261217-001",
  "uid": "<uid>",
  "goldenPath": "sre-config-rollback",
  "goldenPathDigest": "sha256:...",
  "policyDigest": "sha256:...",
  "agent": "sre-agent",
  "model": "qwen2.5-7b-instruct",
  "startedAt": "2026-12-17T20:00:00+08:00",
  "finishedAt": "2026-12-17T20:05:00+08:00",
  "result": "Succeeded",
  "artifacts": [
    {"name": "proposal-001.json", "digest": "sha256:..."},
    {"name": "gate-001.json", "digest": "sha256:..."}
  ]
}
```

Evidence 写入规则：

- Artifact 内容寻址或版本化命名，不覆盖历史 proposal。
- Manifest 最后 seal。
- PathRun.status 只保存 EvidenceBundle 引用和 manifest digest。

## 28. M1 验收测试

M1 不接真实模型，先用 mock agent。

必须通过：

1. 创建 Project Namespace 和核心 CRD。
2. Agent 只能读取本 Project 资源，不能读取其他 Namespace。
3. Agent 能调用被授权 GoldenPath，不能调用未授权 GoldenPath。
4. PathRun spec 创建后不可变。
5. Controller 能创建 EvidenceBundle 并更新 PathRun status。
6. Approval 只能由 approver 更新，Agent 更新被拒绝。
7. PathRun 创建者不能自批高风险 Approval。
8. Cedar 能区分 propose 与 apply，Executor 未审批 apply 被拒绝。
9. Evidence 目录生成 manifest 和 gate decision。
10. 删除 PathRun 时 finalizer 正确清理。

M1 完成标志：

```text
kubectl apply samples
kubectl get pathruns -n team-payments-prod
kubectl describe pathrun incident-001 -n team-payments-prod
cat evidence/team-payments-prod/incident-001/manifest.json
```

能完整讲清一次 PathRun 的 ownership、RBAC、Cedar Gate 和 Evidence，即可进入 M2。

## 29. M2 验收测试

M2 接 Temporal，仍可用 mock agent。

必须通过：

1. Controller 启动 Workflow，重复 reconcile 不重复启动。
2. Workflow 等待 Approval signal。
3. Approval 更新后 Controller 发送 signal，Workflow 继续。
4. Worker 在等待审批时被杀，重启后恢复。
5. ExecuteTool Activity 重试不重复应用 Git patch。
6. Gate RejectWithFeedback 后 Agent 修正 proposal 并重试。
7. Verify 失败进入 Compensate。
8. Cancel signal 能终止等待中的 PathRun。
9. Workflow Query 能返回 currentStep 和 waitingReason。
10. Evidence 记录完整步骤历史摘要。

## 30. 下一步执行顺序

1. 初始化 Go 仓库骨架和 API types。
2. 生成 CRD YAML 和 sample resources。
3. 写 RBAC 与 Admission policy。
4. 写 PathRun Controller 最小 reconcile。
5. 写 Cedar policy 包和单元测试。
6. 写 mock agent 与 Evidence store。
7. 跑 M1 验收。
8. 接 Temporal Workflow 与 Approval signal。
9. 跑 M2 验收。
10. 接本地 Qwen 和 Git 配置回滚切片，进入 M3。
