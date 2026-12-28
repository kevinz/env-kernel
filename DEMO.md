# env-kernel 五幕演示（M3 开箱即用）

> **核心命题：让 Agent 参与生产变更，靠的不是赌模型不越界，而是用确定性的环境管住它。**
> 我们不把裸机和宽权限直接交给 Agent，而是把它收进平台管辖的项目空间（**Project**）里。在这里，Agent 没有直连生产的权限，只能顺着预定义路径（**Golden Path**）提方案：先过确定性门禁（**Gate**）把关，高危变更停下来等人批（**Approval**），通过后再由独立执行器（**Executor**）幂等落地，全过程封存证据（**Evidence**）。哪怕换掉底层模型，这套治理边界依然不变。

## 一条命令

本地只需跑着 Docker、备好 `bash`；若 `PATH` 里还没有 `kubectl`、`k3d` 或 `kind`，再有 `curl` 或 `wget` 供自动拉取即可。脚本会直接复用 `PATH` 中已有的工具，缺失的按固定版本下载到 `.tools/` 目录，全程只用仓库内的 `.tools/kubeconfig`，绝不碰你本机自己的 kubeconfig。

```bash
make demo     # 本地集群 + 集群内核 + 五幕旁白演示
make down     # 删除本地集群
```

敲下 `make demo` 后，后台会自动完成环境拉起与权限自检：

- **集群与核心组件**：先创建 `k3d` 单节点集群（采用轻量 `k3s` 镜像；设 `ENVKERNEL_CLUSTER=kind` 可强制改用 `kind`，默认 `auto` 模式下若下载失败也会自动回退 `kind`），并部署 9 个 CRD、RBAC、Admission 策略与 `payment-prod` 示例 Project。接着构建并导入本地镜像，在集群内部署工作流引擎 Temporal（`auto-setup` + Postgres）、controller、Executor（Temporal worker 进程）和 `fake-model`。
- **权限隔离与启动断言（`scripts/up.sh`）**：controller 使用专属 ServiceAccount（权限仅限 `envkernel.io` 资源）。每次启动时，`up.sh` 都会逐项做“越权必败”的权限边界断言：确认 controller SA `get secrets = no`；确认 `sre-agent` SA `update approvals = no`、`get secrets = no` 且不能 `create tooladapters`；确认 Executor（Temporal worker）Pod 未挂载 Kubernetes token（`automountServiceAccountToken: false`）；同时确认 Admission 当场拒绝非法 `PathRun`（单次路径运行实例）以及任何携带 `inputs.toolTaskQueue` 企图指定路由的 `PathRun`（执行路由只能来自平台托管的 `ToolAdapter` 工具适配器注册）。
- **常用局部命令**：只拉起环境不跑演示用 `./scripts/up.sh`；只挑某几幕单跑用 `./scripts/demo-five-scenes.sh 1 3`；查看集群内留存资源用 `KUBECONFIG=.tools/kubeconfig kubectl -n payment-prod get pathruns,approvals,evidencebundles`。

第五幕默认连接集群内置的 `fake-model`（无需 GPU 或 API Key），用来验证提案来源可通过 provider 接口切换。若要改接真实模型，请把端点指向一个从 Executor（Temporal worker）Pod 网络可达的 OpenAI-compatible 服务（API Key 注入 Pod 时，`internal/workflow/llm.go` 会带 `Authorization: Bearer` header；prompt 与提案校验来自 GoldenPath context bundle；真实鉴权端点不在自动验收范围内，见诚实边界）：
`MODEL_ENDPOINT=http://<worker pod 可达的地址>:8080/v1 MODEL=qwen2.5-7b-instruct make demo`。

## 冷启动耗时

把本地集群、全部 env-kernel 与第三方镜像、Docker build cache 以及 `.tools/` 目录彻底清空后，从零跑完实测冷启动耗时 **602 秒（约 10 分钟）**，五幕全 PASS；缓存就绪后的热启动约 **2–3 分钟**。冷启动耗时大头在网络下载（k3d、k3s/Temporal/Postgres 镜像、Go modules），其中工具下载支持断点续传，拉不到 `k3d` 时会自动回退到 `kind`。

跑通演示只需一条命令；要看懂每一幕背后的门道，先看这套内核怎么把“系统的真相”拆给不同载体保管。

## 真相分工

| 真相 | 载体 | 演示里看什么 |
|---|---|---|
| 定义 | Git | GoldenPath 上声明的路径与策略（policy）引用；摘要（digest）由 controller 计算并锁定到 `PathRun.status.pinned`（提交者手填的 `spec.pinned` 已废弃、直接忽略） |
| 运行时资源 | Kubernetes CRD | PathRun / Approval / EvidenceBundle 的流转阶段（phase）与关联引用（ref） |
| 执行过程 | Temporal | 持久化工作流（workflow）`pathrun-<PathRun UID>`，负责审批等待、失败重试与断点恢复 |
| 审计 | Evidence | Executor（Temporal worker）挂载卷上的审计 JSON，加上 EvidenceBundle status 里的封存标记（sealed）与摘要（digest） |

围绕上述真相分工，权限与策略按层次各司其职：控制面访问归 Kubernetes RBAC 管；准入层的 Admission CEL 负责校验必填引用字段非空、拒绝 `PathRun.spec.inputs` 里的 34 个平台托管键（路由、agent 本身、prompt、校验器、evidence 目录、授权、凭据、策略、`contextContent`、`targetDir`、`proposal*`、`mockIncompleteAttempts`）、要求 `PathRun` 在创建时携带与 `request.userInfo.username` 一致且创建后不可变的 `envkernel.io/submitted-by` 注解、强制 `PathRun` spec 不可变且 `spec.suspended` 仅在 `status.phase` 为空或 `Pending` 时允许修改，并覆盖 `Approval` 的 `CREATE`（强制 `Pending` 且 `decidedBy` 为空）与 `UPDATE`（自审批拦截与不可篡改：`decidedBy` 必须等于请求用户，`decidedBy` 与请求用户均不得等于 `requestedBy`，决策仅从 `Pending` 出发，身份字段与已决策 spec 不可变）。至于被引用对象是否存在、是否同属当前 Project，以及含 `Tool` step 的路径是否具备有效同 Project `ToolGrant`（工具授权），均由 controller 在锁定摘要与启动工作流前以 fail-closed 方式完成核验（ADR-0005，不引入 Webhook；`SubjectAccessReview` 尚未实现）。一旦进入离开 API server 的数据面操作，则交由内嵌策略引擎 Cedar（唯一 Gate 求值器，`internal/gate/` 死代码已删除）评估（命中 `secrets/**` 直接 forbid、高风险生产变更返回 `RequireApproval`、不完整提案返回 `RejectWithFeedback`）。

理清了职责分工，下面五幕演示就把常规变更、越权试探、残缺提案、进程崩溃和模型替换逐一放进集群真跑一遍。

## 五幕

整场五幕由 `scripts/demo-five-scenes.sh` 全自动串起（每个 `PathRun` 携带 `envkernel.io/submitted-by: "$SUBMITTER"` 注解；脚本以 `--as=demo-human` 模拟审批人登录执行 `kubectl patch approval` 放行，并在首次批准前断言 `Approval.spec.requestedBy == $SUBMITTER` 以及伪造 `decidedBy`、人类提交者 `--as="$SUBMITTER"` 自审批、空 `decidedBy` 三条负例均被 Admission CEL 拒绝）。跑完后终端汇总 5 项 PASS/FAIL，所有现场资源都留在集群内，随时可用 `kubectl` 复查。

1. **正常回滚**：面对坏配置（30s 超时/10 次重试/experimental），mock Agent 只交出一份结构化提案；Gate 判定高危并返回 `RequireApproval`，审批通过后由 Executor 幂等回滚到 3000/2/stable，最后封存 Evidence。证明：哪怕是最顺利的常规路径（happy path），走的也是受控契约，绝非临时起意（ad-hoc）的野路子直改。
2. **越权拒绝**：提案试图触碰 `secrets/api-key.yaml`，刚到门禁就被 Cedar 的 forbid 规则直接 Deny——不进审批、不触发执行，Git HEAD 纹丝不动。证明：越权企图在执行前就被确定性规则当场截停，风险漏不到下游。
3. **Gate 退回修正**：第一版提案不完整，Gate 返回 `RejectWithFeedback` 把缺失原因原路喂回；Agent 据此补齐第二版提案后再进审批落地，Evidence history 完整记下 gate feedback 与 `attempt=2`。证明：Gate 不只是“一票否决”的失败开关，更是教 Agent 把方案改对的确定性教学回路。
4. **Executor（Temporal worker）被 kill 后恢复**：PathRun 停在 `WaitingApproval` 等待人批时，脚本强行杀掉 Executor（scale 0 + 删 pod），审批补丁照常打入（审批 signal 由 Temporal 持久化保存）；等 Executor 恢复拉起后，workflow 接着继续执行，最终落下的 operation commit 恰好 1 个。证明：靠持久化执行（durable execution）加幂等落地，执行器中途崩溃既不会丢单，也不会打出重复副作用。
5. **本身替换**：保持同一条 GoldenPath、同一个 Gate、同一套审批与同一个 Executor 不动，5a 用 mock 产提案，5b 由平台更新 `AgentDefinition.spec.provider`（而非 `PathRun.spec.inputs`）切到 OpenAI-compatible 端点产提案（完成后无论成败均切回 mock），Evidence 里的 `agentProvider` 清晰记下提案来源已切换。证明：差异化在治理环境，不在 Agent 本身——模型可换，治理边界不变。

## 延伸验证：业务层扩展示例

看完基础设施层的配置回滚，再看这套内核契约能否跨层管住业务数据变更。同一套内核契约（提案 → Cedar Gate → 审批 → 执行 → 验证 → Evidence），可直接把业务域逻辑放在内核外运行：

```bash
./examples/env-kernel-dataset/run.sh
```

场景与实现细节见 [`examples/env-kernel-dataset/README.md`](examples/env-kernel-dataset/README.md)。

### 延伸验证：指标 Gate 两幕（Prometheus verify + 通用 Compensate）

除了执行前由内嵌 Cedar 判定的**策略 Gate**，扩展还可以实现执行后的确定性**指标 Gate**（阈值与查询配置存于平台托管的 `ToolAdapter.spec.config`，提交者 `inputs` 无法覆盖）：

```bash
./examples/env-kernel-gate-prometheus/run.sh
```

- **幕 A（指标恢复 → `Succeeded`）**：先以 `kubectl create --dry-run=server` 负面断言确认 `inputs` 阈值覆盖企图（`verifyThreshold`/`verify.*`）被 Admission 拒绝，再清理 override、重置坏配置并提交不带 `inputs` 的正常 `PathRun`；审批通过并回滚后，轮询 Prometheus（底层为 demo 级合成 `fake-exporter`）至 10s 均值 `<= 0.05`，Evidence 记录完整 PromQL、观测值、阈值与 `passed=true`。
- **幕 B（指标不恢复 → `Failed` + 补偿）**：写入 override=0.20 模拟指标卡死，验证超时后返回 `OK=false`（不抛 error，避免重试放大轮询窗口），内核按 `CompensateDeclared` 派发通用 `Compensate` activity 执行 `git revert`，Evidence 记录 `passed=false`、`verify failed:` 与 `compensate ok:` 及 revert revision。

细节与诚实边界见 [`examples/env-kernel-gate-prometheus/README.md`](examples/env-kernel-gate-prometheus/README.md)。上面展示的是已端到端跑通的闭环，下面同样把当前尚未实现的能力与限制原样摊开。

## 诚实边界

以下边界与 [`README.md`](README.md) 保持同集，完整审计与修复优先级见 [`AGY-AUDIT-2026-12-19.md`](AGY-AUDIT-2026-12-19.md) 与 [`FIX-QUEUE.md`](FIX-QUEUE.md)：

- **`GoldenPath.spec.steps` 确定性解释器边界（ADR-0008）**：`GoldenPath.spec.steps` 由确定性、非图灵完备的管线解释器执行（`ReadTool{0,4} -> Agent -> Gate -> [Approval] -> Tool -> [Verify -> [Compensate]]`，唯一循环为 `Gate -> Agent` 有界反馈 `<= 3`，无分支/表达式/DAG/多写工具编排）。空 `steps` fail-closed；Cedar 返回 `RequireApproval` 时运行时强制要求 `Approval` 步（缺失则 fail-closed）；仅当 `steps` 含 `Compensate` 且 `ToolAdapter` 声明 `compensate.supported=true` 时才触发补偿。`ReadTool` 结果硬限（单步 `<= 16 KiB`、合计 `<= 32 KiB`），经 `<untrusted_read_tool>` 围栏转义注入且不读 `in.Params`，Evidence 仅存元数据/引用（`digest`/`summary`/`sourceURI`）不存 `Data` 全文；围栏不替代 Gate 与人工审批。因 Cedar 仍只建模单一 `Action::"apply"` permit（`permitCount == 1`），`prod+High` 或 `ExternalUnowned` 上的只读路径仍需审批。单轨替换不兼容 Batch C 前在途 Temporal 历史重放。解释器永久禁止演进为通用工作流 DSL（`workflow.go <= 300 LOC`、`steps.go <= 150 LOC`）。
- **digest 锁定层级（ADR-0005）**：`status.pinned` 是 controller 对集群内 GoldenPath spec+注解、policyRef+内嵌 Cedar 基线算的 SHA-256；引用背后的外部 Git 对象尚未抓取哈希，引用不变而外部文件变化不会改变 digest。
- **Approval Hardening（ADR-0005/0009，脱敏预览 + TTL + HMAC 信号鉴权与自批闭环）**：`pkg/contract.ProposalDigest(in, p)` 绑全量原始提案，`BuildProposalPreview` + `PreviewDigest` 生成并绑定脱敏且截断的拟写入内容预览（`<= 2 KiB`、`<= 20` 文件、附 `contentBytes`/`filesTotal`，先脱敏再截断），mock 与 Temporal 同源。`PathRunWorkflow` 在进 `StepTypeApproval` 时原子暴露 `ProposalDigest`/`ProposalPreview`/`PreviewDigest`/`ApprovalExpiresAt`，通过 `workflow.NewTimer` 与 `VerifyApprovalSignature` activity（`subtle.ConstantTimeCompare`）执行单权威 TTL 与平台通道 HMAC-SHA256 验签，并在 `Apply` 前复算 `ProposalDigest`。**诚实边界（Approval Hardening 收口后）**：(1) **提案预览 ≠ unified diff**：`Approval.spec.proposalPreview` 仅提供脱敏且截断的拟写入内容预览（`<= 2 KiB`、`<= 20` 文件，附 `contentBytes`/`filesTotal`），由 `previewDigest` 绑定；内核不知道现状 before 内容，超限截断与尽力正则脱敏（非 DLP）仍留残留盲区，且脱敏片段会首次写入 etcd/备份/审计日志；(2) **Approval TTL**：由 workflow `workflow.Now(ctx).Add(ttl)` 单一权威起算（默认 `24h`，范围 `10s..72h`，仅平台 `GoldenPath` 注解 `envkernel.io/approval-ttl` 可改）并原样抄录进 `Approval.spec.expiresAt`，双通道交集 fail-closed；因 `decidedAt` 无可信服务端来源，过期前决策但过期后转发一律拒绝（需新建 `PathRun` 并 `supersedes`）；(3) **Temporal 信号 HMAC 鉴权**：使用平台通道 MAC key（`ENVKERNEL_APPROVAL_HMAC_KEY`，支持 `PREV_KEY` 轮换）仅注入 `envkernel-controller` 与 `envkernel-worker`（零新增 `secrets` RBAC，worker 仍无 K8s Token，Agent 与扩展 worker 永不可见），验签失败循环忽略（上限 `8` 次防单条垃圾信号 DoS，审计只记固定 reason 与计数），且三层均硬拒 `envkernel-controller` 的 `Approved=true`（即使签名有效）。签名仅证明「controller 转发了 K8s 上的决策」，**不是**批准者本人密码学签名；key 泄漏、controller/worker 被攻破或缺失 Temporal mTLS/ACL 仍是部署层残留风险；本批不兼容升级前已挂起在 `WaitingApproval` 的旧版在途 workflow 重放。
- **`spec.suspended` 改为启动前挂起（选项 A，推翻上一轮 `CancelWorkflow` 方案）**：仅在 `WorkflowID == ""`（`Pending` 未启动）时暂停于 `Pending/Suspended`，改回 `false` 后正常启动；Admission CEL 仅允许 `oldObject.status.phase` 为空或 `Pending` 时修改 `spec.suspended`，运行中或 `WaitingApproval` 期间 patch `suspended` 被拒；controller 不再主动调用 `CancelWorkflow`（若已启动仍收到 `suspended=true`，仅记录日志与 `SuspendRejected/AlreadyStarted` condition 并继续正常推进与转发审批）。**诚实边界**：上一轮把 `suspended` 做成不可逆 `CancelWorkflow` 存在语义撒谎与 `Apply` 后取消丢证据/丢补偿风险，本轮已推翻；运行中急停（显式取消 + `workflow.NewDisconnectedContext` 证据封存/补偿）属后续项。`projectWorkflowState` 保留对外部 Temporal `CANCELED`/`TERMINATED` 的诚实投影，但外部取消仍可能跳过 `seal()`。
- **`PathRun.spec.inputs` 双层白名单与三层纵深防护（ADR-0008）**：`PathRun.spec.inputs` 采用双层白名单模型——Admission CEL 强制键名正则（`^[a-z][a-zA-Z0-9_-]{0,63}$`）、键数（`<= 16`）、单值长度（`1..1024` 字节、无控制字符）及大小写不敏感保留键/前缀拒绝（全部 34 个保留键 + `verifythreshold` + `verify.*`/`metrics.*`），CEL 无法按 `goldenPathRef.name` 动态跨对象查 `GoldenPath`；controller `resolveRefs` 权威执行 `GoldenPath.spec.allowedInputs` 默认拒绝白名单（默认空即拒一切非空 `inputs`，总值字节 `<= 8192`，失败置 `InputValidation`、留 `EvidenceBundle` 且 `workflowID` 为空），并同步校验 `allowedInputs` 自身不含保留/重复/非法键；`buildWorkflowInput` 仅拷贝同时满足 `allowedSet[k] && !isScrubbedParamKey(k)`（大小写不敏感）的键。`targetDir` 仅存于平台 `ToolAdapter.spec.config`，mock 提案仅存于 `GoldenPath` 注解 `envkernel.io/mock-proposal-*`。`internal/gate/` 死代码已删除，Cedar（`internal/cedarpolicy`）是唯一 Gate 求值器。
- **`ToolGrant` 控制面强制校验与 Policy 编译层（ADR-0007，已实证：controller 强制 + 单测 + 千次单调性性质测试 + Benchmark + `scripts/demo-policy-compiler.sh`）**：凡含 `Tool` step 的 `GoldenPath`，controller 在 `resolveRefs` 解析完 `ToolAdapter` 后、锁定 digest 与启动 workflow 前，以 fail-closed 方式校验同 Project 下**恰好存在一条**有效 `ToolGrant`（多匹配报 `ToolGrantAmbiguous`；核对 `AgentDefinition` 主体、`tool` 引用、可选 `toolAdapterRef`、目标 `ResourceBinding`、`actions` 含 `apply`、`maxRisk >= effectiveRisk` 其中 `effectiveRisk = max(Namespace.risk, ResourceBinding.risk, ResourceBinding.form 下限, GoldenPath.risk, ToolAdapter.risk)`，以及可选 RFC3339 `expiresAt` 必须处于未来且无法解析的时间戳一律拒绝）。`ResourceBinding.spec.form` 四态同时约束风险下限/审批规则与结构不变量（`NativeOwned` 无下限、`Bound` 下限 `Medium`、`SharedProvider` 必配非空 `spec.providerRef.name` 且下限 `High`、`ExternalUnowned` 必配非空 `spec.externalID` 且下限 `High`，缺失或非法 fail-closed 为 `PolicyCompileFailed`；`SharedProvider` 与 `ExternalUnowned` 即使在 `test`/`dev` 环境且全 `Low` 风险下也编译纯 `forbid` 的 `requireApproval` 规则）。锁 digest 时 `internal/policycompiler` 把 `ToolGrant.spec.conditions` 拍扁编译为**纯 `forbid`** 的扁平收紧规则，追加到原样嵌入的 `policy.cedar` 基线后，经 `cedar-go` 回解析断言 `permitCount == 1`；`status.pinned` 记录双 digest 与 `toolGrantName`/`toolGrantGeneration`，`compiledPolicy` 全文与 `policySources` 经 `contract.Input` 进 Temporal 历史，无 Token 的 Executor 校验 SHA-256 后入有界 LRU 缓存（256 条）并逐路径 `context.path` 求值（路径遍历 fail-closed 为 `Deny`；移除 Step 1 `forbid` 短路让反事实探测完整推导 `RequireApproval`/`RejectWithFeedback`）。试图放松基线（`maxFilesChanged > 10`、`requireApproval: false`、`allowedPaths` 指向 `secrets`）在编译期硬拒绝（`PolicyRelaxationRejected`）并留 `EvidenceBundle`、不启动 workflow。审批信号 `Approved` 转发前 controller 复核 `ToolGrant` 存活（已撤销/过期则返回 `ToolGrantRevoked` 并向工作流发送 `Approved: false` 终止信号）。封存 Evidence 含 `compiledPolicy` 全文、双 digest、`policySources` 与 `policyDecisions[]`（含 `evalDurationMicros`），可离线复现。实测（2026-12-25，Linux amd64，Go 1.27.5，Intel Core Ultra 7 265K）：`TestMonotonicityProperty1000` PASS（`seed=20261225`，1000 次随机试验，0 次放松）；缓存命中热路径求值 `1.5–2.7 µs/op`（`rules=1, paths=1`）、`34.6–70 µs/op`（`rules=50, paths=10`）、`106–211 µs/op`（`rules=200, paths=10`）；控制面编译+AST 校验 `52–410 µs/op`（`forbidPaths=0..64`）。**边界**：四态结构不变量只做 CRD 字段非空校验，**不替代外部所有权核验**，且 `ResourceBinding.status.bound` 尚未校验；不新增第 10 个 CRD；不拉取外部 Git `policyRef`；不做 N 层组织树；不做运行时 Cedar `EntityMap`；不做独立 `ToolGrant` 预编译调谐器/`status.active`；不对在跑 `PathRun` 热更新策略（严格 pinning，撤权在审批转发前复核）；审批人身份/RBAC 仍归 K8s RBAC + Admission CEL（不编译进 Cedar）；不在内核外扩展 Executor 做二次 Cedar 求值；`Trigger` 仍未实现。
- **Credential Broker 契约与扩展点（ADR-0006，已实证：契约 + 单测 + demo 级 fake 扩展，含边界）**：`pkg/contract/broker.go` 定义 `CredentialBroker`、`BrokerRegistry`、`BrokeredToolAdapter`、`CredentialRequest`、`CredentialRef` 与脱敏 `CredentialLease`（`Secret` 字段 `json:"-"`、`String()`/`GoString()` 输出 `[REDACTED]`、错误文本脱敏、平台基线 TTL 上限 `15m`、禁止通配符 scope `"*"`）。平台托管的 `ToolAdapter.spec.credential` 由 controller 在 `ToolGrant` 校验通过**之后**以 fail-closed 方式校验（提交者 `inputs` 覆写键一律剥离）。声明 `required: true` 的工具若无注册 broker、broker 拒绝/不可用、凭据已过期或超 TTL 上限，执行器在调用 `Apply` 前即拒绝并封存不含凭据值的 Evidence；未声明的路径保持不变。独立模块 [`examples/env-kernel-broker-fake/`](examples/env-kernel-broker-fake/) 跑通完整链路。**边界**：内核只定契约与扩展点，**不做内核内生产签发**；`examples/env-kernel-broker-fake/` 仅签发合成 demo token，生产需由 Vault、SPIRE/SPIFFE 或云 STS 类扩展实现同一接口；集群 `make demo` 五幕仍使用未声明凭据的 `ToolAdapter`（未部署 broker sidecar），`Verify`/`Compensate` 逐步骤签发不在本批范围。
- **`Trigger` 仍为空壳 CRD**：尚无 reconciler 或事件触发接入逻辑。
- **补偿（`Compensate`）与结果不确定升级**：内核工作流已实现通用 `Compensate` 调度（仅当 `ToolAdapter.spec.compensate.supported=true` 且 `Verify` 失败时派发）。目前仅 `examples/env-kernel-gate-prometheus/` 实现了 demo 级 `git revert` 补偿；`env-kernel-sre` 与 `env-kernel-dataset` 仍声明未支持（`supported=false`）；结果不确定升级尚未实现。
- **`dedupeKey` 去重与单活跃 `PathRun` 未实现**。
- **自审批拦截与 `Approval` `CREATE`+`UPDATE` CEL（已实证，含代理提交与演示边界）**：`PathRun` 在创建时须携带 `envkernel.io/submitted-by` 注解且等于 `request.userInfo.username`（UPDATE 不可变，依赖 Admission CEL 在场生效）；controller `requestedBy` 在注解缺失或为空时 fail-closed 报错（SA 回退仅限单测显式开启 `AllowMissingSubmittedByForTests`，生产绝不开启）；`config/admission/approval-policy.yaml` 同时覆盖 `CREATE`（强制 `decision == 'Pending'` 且 `decidedBy` 缺失/为空）与 `UPDATE`（身份字段不可变、决策仅从 `Pending` 出发、已决策 spec 不可变、`decidedBy` 非空且等于请求用户，并精确校验 `decidedBy != requestedBy && request.userInfo.username != requestedBy`）。`demo-five-scenes.sh` 扩展了 `CREATE` `Approved`/`Pending+decidedBy`、伪造/缺失 `submitted-by`、`submitted-by` 不可变、伪造 `decidedBy` 自批及 `WaitingApproval` 下 patch `suspended=true` 等负例。**代理提交/双账号与演示边界**：当 Trigger/CI Bot/Agent SA 代人类提交时，`requestedBy` 记录的是代理身份，K8s `userInfo.username` 无法识别自然人等价性（双账号/代提边界）；本地演示脚本以集群管理员 impersonation（`--as=demo-human` / `--as=demo-data-owner` / `--as=demo-sre-lead`）模拟审批人登录。
- **CRD 强 schema 与漂移检查（已实证，含未知字段口径）**：9 个 CRD 已补全 structural OpenAPI schema（无 `x-kubernetes-preserve-unknown-fields: true`、无 `additionalProperties: false`），DeepCopy 由 `controller-gen` 生成（不再依赖 `encoding/json`），打印列对齐真实状态字段，并配有 `scripts/ci/check-crd-schema.py` 漂移检查。**实测边界**：类型/枚举/必填违规恒被 API server 拒绝；未知字段在 strict 客户端（`kubectl` 默认 strict field validation）下被拒，而在非 strict 客户端（`kubectl apply --validate=false`）下静默修剪（不可宣称未知字段恒被拒绝）。`GitRef.digest` 保持可选，控制面锁定（`status.pinned`，ADR-0005）才是真相。
- **CI 门禁状态**：`scripts/ci/` 四项检查脚本（域词、import 边界、静态 RBAC/token、CRD schema 漂移）已在本地实跑通过；基线 `.github/workflows/ci.yaml` 与 `.github/workflows/demo.yaml` 已于 2026-12-22 在 GitHub Actions 实跑通过（`ci` 全绿，`demo` 五幕 5m51s 通过）。2026-12-24 在 `ci.yaml` 新增的脚本 `test -x` 可执行位检查与 `gitleaks` 步骤已在本地通过 `actionlint` 与 PyYAML 语法校验，因 GitHub App 缺少 `workflows` 权限需由 Ben 手工粘贴，**尚未在 GitHub Actions 实跑**。
- **Admission CEL 边界**：覆盖所有 Project 命名空间，管字段形状、`inputs` 键名正则/数量/值字节长度/控制字符与大小写不敏感保留键拒绝、`envkernel.io/submitted-by` 身份核对与不可变、`spec.suspended` 仅限空/`Pending` 修改，以及其余 spec 不可变；`submitted-by` 可信度依赖集群内 Admission CEL 生效。因 CEL 无法动态跨对象查 `GoldenPath.spec.allowedInputs`，白名单成员权威校验在 controller 侧异步 fail-closed（留下 `Failed/InputValidation` 记录与 `EvidenceBundle`）。引用存在性归 controller（缺失或跨 Project 则 PathRun Failed 并留 EvidenceBundle），无 Webhook，`SubjectAccessReview` 未实现。`ToolAdapter` schema 引用仅为声明，提案尚未按 schema 校验。
- **真实模型路径与 Batch C 去剧透切片边界（ADR-0008）**：`internal/workflow/llm.go` 在 Pod 注入 API Key 时会发送 `Authorization: Bearer` header，并在 Evidence 记录 `systemPromptDigest`/`userPromptDigest`/`userPromptTemplateDigest`（SHA-256，不存 key 与 `ReadTool` 原文）。默认 `go test` 使用 `cmd/fake-model`（`fake-sre-correction-1`）与明确标注为构造样本的录制回放 fixture（`internal/workflow/testdata/batchc_real_model_replay.json`）验证两轮 `RejectWithFeedback` 修正环；集群第五幕默认仍使用 `fake-model`（`fake-sre-1`）。去剧透真模型切片脚本 `scripts/verify-real-model.sh`（调用 `examples/env-kernel-sre/cmd/real-model-slice`）仅作**手动验收**（不进 `make verify`），运行于**进程内 Temporal `testsuite`**（`!=` 集群部署，`staging`/`Low`/`NativeOwned` 无人工 Approval 步），且**尚未对真实鉴权模型端点实跑**（`docs/evidence/batchc-real-model/` 待补真模型 Evidence）。`<untrusted_read_tool>` 围栏**非密码学隔离**，真正安全底线仍是确定性提案校验、Cedar Gate（`maxFilesChanged: 1`）与 Grant 读写隔离。
- **演示级拓扑与模拟目标**：Temporal 为 `auto-setup` 单副本；Postgres **未挂载任何 Volume，直接写入容器层，Pod 重启数据即丢失**。执行对象是集群卷上的模拟 Git/CSV 仓库，不碰真实生产；生产级 Credential Broker 签发留给内核外扩展。
- **运行平台与集群形态**：当前借用完整 `k3s`/`kind` 节点，API-server-only（剥掉 scheduler/kubelet）仍是后续里程碑；目前仅在 Linux/WSL2 `amd64` 上验证，`macOS`/`arm64` 未测。
- **内核/扩展边界**：`examples/env-kernel-dataset/` 与 `examples/env-kernel-gate-prometheus/` 已为独立 Go module 且仅依赖 `pkg/contract`（由 `scripts/ci/check-import-boundary.sh` 机械化检查）；`api/`、`internal/`、`pkg/` 非测试 Go 代码零域词（`cmd/` 含 demo 接线不在范围内）。
- **多 Project `service-binding` 扩展 POC（已实证：单测 + `--local` 4+1 幕 + `--cluster` 控制面）**：[`examples/env-kernel-service-binding/`](examples/env-kernel-service-binding/)（独立 `go.mod`，`collab.envkernel.io/v1alpha1`，零改内核、仅依赖 `pkg/contract`）实现了 `ServiceExport`、`ServiceBindingApproval`（独立防自批 Admission CEL）、`ServiceBinding`（投影到本地 `ResourceBinding(form: SharedProvider)`）、Provider Boundary Gate（OBO 验签 → 实时绑定活性 → 本地 Cedar → 内存限流 → 独立审计与 `ProviderReceipt`）及 `./examples/env-kernel-service-binding/run.sh --local` 五幕实跑（含撤销后未过期令牌重放与配额超限）。**诚实边界**：使用 demo HS256 对称签名（非 SPIRE/Vault）、单副本内存滑动窗口限流、进程内模拟 SLO 计数、`ProviderReceipt` 暂序列化进 `ApplyResult.Operation`/`VerifyResult.Checks`、Phase 1 尚未在 `internal/controller/resolve.go` 加 `SharedProvider` `status.bound` 强校验；Docker 镜像构建与 `./run.sh --cluster` 控制面断言已于 2026-12-27 在有 Docker 权限的 Linux 主机实跑通过（防自批 CEL、binding Active/Revoked 投影）；数据面四幕经 `--local` loopback 实证。
