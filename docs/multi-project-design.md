# 多 Project 企业级结构 — 设计稿（2026-12-26，待 Ben 拍板，未写代码）

来源：Ben 指示开始讨论，AGY Orchestrator Carbon（3060）参与，讨论全文
`multi-project-agy-2026-12-26.md`（517 行）。本文是 Muse review 后的收敛稿。
背景备忘：`project-collaboration-note-2026-12-26.md`。

叙事：**Project 是边界，Binding 是协同，Agent 是居民，Kernel 是秩序。**

## 核心判断

env-kernel 已有 consumer 侧半边：ResourceBinding 的四种归属形态里
`SharedProvider` 已存在（types.go OwnershipForm），status.bound 字段也在。
真正缺的是 provider 侧声明与双边签约：谁在提供服务、允许谁消费、
版本/SLO/配额、撤销如何即时生效。这正是 kcp APIExport/APIBinding
补的那半边，不需要动内核九资源。

## 推荐形态

扩展层 `examples/env-kernel-service-binding/`，独立 go.mod，
API group `collab.envkernel.io/v1alpha1`，单向依赖 kernel：

- **Provider Project**（如 risk-prod）
  - `ServiceExport`：声明 API 操作面、版本、SLO、风险底线、
    允许的 consumer 范围、配额上限、provider 策略基线。
  - `ServiceBindingApproval`：落在 provider namespace，provider owner
    审批/拒绝/随时撤销；专属防自批 CEL。不复用核心 Approval
    （其已决不可变、同 NS CEL 与跨 Project 撤销语义冲突）。
  - Provider Boundary Gate（数据面入口）：OBO 令牌验签 → binding
    实时活性 → 本地 Cedar 求值 → 限流配额 → 独立审计，返回
    ProviderReceipt。
- **Consumer Project**（如 payment-collab-prod）
  - `ServiceBinding`：申请消费某 Export 的版本/操作子集/配额/租期；
    status 回传绑定态、健康、SLO、bindingDigest。
  - 协商结果投影到本地核心 `ResourceBinding(form: SharedProvider)`，
    与既有 PathRun/ToolGrant/policy compiler 无缝衔接。
  - ToolAdapter(credential.required=true) + Credential Broker
    （ADR-0006）签发短时 OBO 委派令牌：act=Executor、obo=Agent、
    TTL≤5m。Agent 仍零密钥。

## 双边 Gate 与 Evidence

- Consumer 侧：内核 policy compiler 纯 forbid，复用固定 5 词词汇表
  不变（操作映射 allowedPaths/forbidPaths 虚拟路径，批量数映射
  maxFilesChanged），管审批与修正回路。
- Provider 侧：主权防线，管实时收紧、即时撤销、权威限流。
  撤销不靠 consumer 自觉，provider Gate 实时查 binding 活性，
  fail-closed。
- Evidence 双边独立封存，correlationID + credentialRef.ref +
  ProviderReceipt 离线互证；互不泄露 Prompt/ToolGrant/策略源码。

## 最小 POC

risk-prod（确定性 risk-check 共享服务）× payment-collab-prod
（新建，不干扰现有 payment-prod 五幕）。四幕验收：
正常绑定调用成功、未绑定被拒、provider 收紧后 consumer 被拦、
binding 撤销后 fail-closed；可选第五幕配额超限。

## 博客三篇

《为什么要有 Project》（ownership 强化）→《Project 之间怎么协同》
（export/binding、控制面/数据面分离、对照 kcp/GCP Project）→
《Agent 住在哪里》（Agent 是居民，企业是多 Project API 协同）。
节奏建议：先发第一篇，POC 四幕跑通后再发后两篇带实测。

## Muse review 意见

- 认同：扩展层形态、双边 Gate、独立审批资源、OBO 令牌、
  Evidence 隔离互证。九资源不变式守住，Phase 1 零改内核。
- 提醒：ServiceBindingApproval 是第三个扩展 CRD，演示复杂度上升；
  若 Ben 觉得重，可退到 allowedNamespaces 声明式（D2 选项 B），
  代价是撤销/审计故事变弱。
- 提醒：5 词映射虚拟路径是刻意的词汇表纪律，但 allowedPaths 表达
  API 操作的可读性一般，博客里要讲清这是取舍不是疏漏。
- Phase 2 候选：resolve.go 加一行 SharedProvider bound 强校验，
  证明通过 admission test 后再进核。

## 待 Ben 决策点（推荐在前）

1. D1 内核校验：Phase 1 纯扩展零改内核，Phase 2 再加 bound 强校验
   （vs 本期同步进核）
2. D2 审批形态：ServiceBindingApproval 落 provider NS
   （vs 纯声明式 allowedNamespaces；不建议改造核心 Approval）
3. D3 ToolGrant 表达：复用 5 词虚拟路径映射，编译器零改动
   （vs 扩词汇表加 operations）
4. D4 ProviderReceipt 载体：POC 先序列化进现有 contract 字段，
   沉淀后再加通用 RemoteEvidenceRef
5. D5 POC 选型：risk-prod × payment-collab-prod
   （vs 复用 payment-prod / 换数据集或模型网关）
6. D6 节奏：先《为什么要有 Project》，POC 跑通后发协同/居民两篇
   （vs 三篇设计稿先行并标注未跑）
