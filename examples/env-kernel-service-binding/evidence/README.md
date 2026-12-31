# Stage 1 `evidence-bundle.json` 契约文档

本目录存放 `env-kernel-service-binding` 阶段 1 生成的**环境为中心（Environment-Centric）证据包**与对比基线：

- `evidence-bundle.json`：最近一次验收运行产出的 4 剧本因果证据包。
- `baseline-bundle.json`：锁定基线副本，供阶段 2 Live 控制台与 CI 计算 **Run Delta**。
- 实现与校验代码：`internal/evidencebundle/bundle.go`（`BuildBundle` + `Validate`）。

> **诚实标注（文件来源）**：若仓库中当前检入的 `evidence-bundle.json` / `baseline-bundle.json` 顶层 `source.mode` 为 `"local"`（`source.clusterName: null`），说明该样本由无 Docker 环境下的真实 loopback 运行（`./examples/env-kernel-service-binding/run.sh --local --bundle-out ...`）实测生成；在具备 Docker + k3s 集群的验收机上执行：
>
> ```bash
> ./examples/env-kernel-service-binding/run.sh --cluster \
>   --bundle-out examples/env-kernel-service-binding/evidence/evidence-bundle.json
> cp examples/env-kernel-service-binding/evidence/evidence-bundle.json \
>   examples/env-kernel-service-binding/evidence/baseline-bundle.json
> ```
>
> 即可生成带真实 Kubernetes `metadata.resourceVersion`、`clusterName` 与 `NetworkPolicy` 探针结果的集群版基线。

---

## 1. 表达目标：把「抽象实体环抱 Agent」的因果链装进数据契约

Bundle 不只是断言通过与否的测试报告，而是直接承载**「实体配置变更 → 实体状态变化 → Gate 判定 → Agent 行为变化 → Evidence 落点」**的完整因果链，使访客与阶段 2 前端无需硬编码即可回答 6 个核心问题：

1. **Agent 住在哪**：`environmentEnvelope.agentHome`（`AgentDefinition:payment-collab-prod/sre-agent`）与 `agentPathContract`（`GoldenPath:payment-collab-prod/risk-check-call`）。
2. **边界归谁**：`environmentEnvelope.boundaryOwners[]`（Consumer Project、Provider Project、Control-Plane Sync Bridge 三方权责与所属实体）。
3. **手里句柄是什么**：`environmentEnvelope.executionHandle` 与各事件 `evidenceRef.credentialRef`（Agent 永不持密；无 K8s Token 的 Executor 在进程内拿 `TTL <= 5m` 的 OBO JWT，外部只落 `obo-cred-*` 引用）。
4. **Gate 为何放行/拦截**：`events[].gate{httpStatus, decision, reasonCode, ruleBasis, policyDigest, snapshotAgeSeconds}`（无 AI 判 AI，全部为确定性新鲜度、OBO、绑定活性、Cedar forbid 规则与配额判定）。
5. **配置收紧/撤权/失联后 Agent 行为如何变**：`events[].agentBehavior`（只记录实测外部行为差异，如 `403 ProviderPolicyDenied` 单操作停手而同绑定只读操作保持 `200 OK`、`503 SnapshotStale` 断联停手与心跳恢复自动放行、未过期旧令牌重放 `403 BindingRevoked`，**绝不编造 LLM 思考流**）。
6. **证据落在哪**：`events[].evidenceRef{consumer, provider, providerEvidenceDigest, credentialRef, correlationId}`（双边物理隔离、凭 `correlationId` 与 `credentialRef` 交叉核验）。

---

## 2. 顶层与剧本结构字段表

### 2.1 顶层字段（`Bundle`）

| 字段 | 类型 | 必填 | 语义说明 |
|---|---|---|---|
| `schemaVersion` | `string` | 是 | 固定为 `"v1"` |
| `generatedAt` | `string` (RFC3339) | 是 | Bundle 生成的 UTC 时间戳 |
| `commit` | `string` | 是 | 来自 `ENVKERNEL_COMMIT` / `GIT_COMMIT` / `git rev-parse --short HEAD`；不可取时填 `"unknown"` |
| `source.mode` | `"cluster" \| "local"` | 是 | `"cluster"` 表示 k3s/k8s 集群内真 Pod 实跑；`"local"` 表示进程内 loopback HTTP 实跑 |
| `source.clusterName` | `string \| null` | 是 | 集群模式下为集群名（如 `"env-kernel"`）；`local` 模式下为 `null` |
| `honesty.hs256DemoSigning` | `bool` | 是 | `true`（当前 OBO 使用 demo 级对称 HS256） |
| `honesty.ed25519` | `string` | 是 | `"not-yet"`（非对称 Ed25519 / SPIFFE 尚未实现） |
| `honesty.riskCheckSimulated` | `bool` | 是 | `true`（`risk-check` 业务打分为确定性模拟逻辑） |
| `honesty.syncAuth` | `string` | 是 | `"bearer-token-demo-secret"`（`/internal/sync` 采用静态 Secret Bearer Token） |
| `honesty.snapshotFreshnessSeconds` | `int64` | 是 | Provider Gate 允许的最大快照年龄（默认 `10` 秒） |
| `honesty.networkPolicy` | `string` | 是 | 如实标注当前运行模式下 `NetworkPolicy/risk-service-ingress` 的生效状态 |
| `environmentEnvelope` | `object` | 是 | 环境环抱总览（`agentHome`、`agentPathContract`、`boundaryOwners[]`、`executionHandle`、`gateMechanisms[]`、`evidenceLocations[]`） |
| `securityProbes` | `object` | 是 | 辅助安全边界实测结果（防自批 CEL、无/错 sync token `401/401`、`rogue-prod` NetworkPolicy 阻断与 DNS 正常性） |
| `scripts` | `Script[]` | 是 | 4 个核心剧本数组（按实际执行顺序排列，见 2.2） |
| `verdict` | `object` | 是 | 汇总结果：`{passed, totalScripts, passedScripts, totalEvents, summary}` |

### 2.2 剧本字段（`scripts[]`）

4 个必含剧本 `id`（按可重复状态机执行顺序排列：先在 `Active` 状态下验证控制面失联 `503` 与恢复 `200`，最后进入不可逆终态 `Revoked`）：

1. `act1-normal-invocation`（正常审批放行与跨 Project OBO 调用 `200 OK`）
2. `act3-policy-tightening`（Provider 单方收紧 `policyBaseline`：`freeze-override` `403 ProviderPolicyDenied`，`evaluate-change` `200 OK`）
3. `act6-controller-outage`（`binding-controller` `replicas: 1 -> 0` 超过 `10s` 触发 `503 SnapshotStale`，恢复 `0 -> 1` 后恢复 `200 OK`）
4. `act4-emergency-revocation`（`ServiceBindingApproval` `Approved -> Revoked`，重放撤销前未过期 OBO 令牌仍被实时拦截 `403 BindingRevoked`）

| 字段 | 类型 | 必填 | 语义说明 |
|---|---|---|---|
| `id` | `string` | 是 | 剧本稳定标识符 |
| `title` | `string` | 是 | 人类可读剧本标题 |
| `executionOrder` | `int` | 是 | 本次运行中的实际执行序号（`1..4`） |
| `passed` | `bool` | 是 | 本剧本控制面与数据面断言是否全部通过 |
| `claim` | `string` | 是 | 一句话治理主张（该剧本证明了哪条环境边界不变量） |
| `entities[]` | `EntityRole[]` | 是 | 参与本剧本的抽象实体清单：`{kind, namespace, name, role, changeInScript}` |
| `events[]` | `Event[]` | 是 | 按因果与时间顺序排列的结构化事件流 |

---

## 3. `phase` 四阶段语义（无 LLM 确定性状态流）

每个剧本的 `events[]` 必须完整覆盖以下 4 个阶段（同一剧本有多次数据面动作时可有多个 `Act` 事件）：

| `phase` | 语义定位 | 典型承载内容 |
|---|---|---|
| `Observe` | 环境基线观测 | 记录变更前的实体配置、状态、策略摘要（`providerPolicyDigest`）、心跳健康度或防自批前置约束 |
| `Decide` | 环境实体变更与控制面调谐 | 记录人类 Owner / 运维对抽象实体的配置变更（如 `Pending -> Approved`、`forbidOperations` 收紧、`replicas: 1 -> 0`、`Approved -> Revoked`）及 controller 同步后的状态跃迁 |
| `Act` | 受控执行器代 Agent 发起数据面动作 | 无 K8s Token 的 Executor（或集群内 `dataplane-probe`）持 OBO 委托句柄撞击 Provider Boundary Gate |
| `Verdict` | Gate 终局裁决与双边证据落盘 | 汇总 Gate 的 HTTP 状态码、`reasonCode`、规则依据、Agent 最终行为变化以及双边无密证据落点 |

---

## 4. 事件与因果链字段填写规则

| 字段 | 类型 | 填写与 `null` 规则 |
|---|---|---|
| `index` | `int` | 剧本内从 `1` 开始递增的事件序号 |
| `timestamp` | `string` (RFC3339) | 事件发生的实测 UTC 时间戳 |
| `phase` | `string` | `Observe` / `Decide` / `Act` / `Verdict` |
| `actor` | `string` | 触发或裁决该事件的主体（如 `demo-risk-owner`、`binding-controller`、`executor:... (obo ...)`、`provider-gate:...`） |
| `summary` | `string` | 一句话事实摘要 |
| `entity` | `{kind, namespace, name}` | **必填非空**：指向本事件主角抽象实体（如 `ServiceExport`、`ServiceBindingApproval`、`ServiceBinding`、`ResourceBinding`、`ProviderGate`、`Deployment`、`CredentialBroker`） |
| `resourceRef` | `string` | `<kind>:<namespace>/<name>` 规范化实体键 |
| `resourceVersion` | `string \| null` | `--cluster` 模式下填写 `kubectl get` 实测读取的 `metadata.resourceVersion`；`--local` loopback 模式下无 API server，**必须填 `null`** 并在 `statusChange.note` 说明 |
| `configChange` | `{field, before, after, note?}` | **必填**：`before` / `after` 必须是实测配置值（例如 `[] -> ["ops/freeze-override"]`、`"Approved" -> "Revoked"`、`1 -> 0`）；若本阶段仅在现行配置下执行而未改 spec，`before` 与 `after` 填当前实测值并在 `note` 注明配置未变 |
| `statusChange` | `{field, before, after, resourceVersion, note?}` | **必填**：记录因配置或心跳变化引发的状态跃迁（如 `"PendingApproval/false" -> "Active/true"`、`providerPolicyDigest` 新旧 SHA-256、`/readyz` 状态切换）；初次封存前无历史审计记录时 `before` 填 `null` 并在 `note` 说明 |
| `httpStatus` | `int \| null` | 数据面 / 探针事件填实测 HTTP 状态码（`200` / `403` / `503`），且必须与 `gate.httpStatus` 一致；纯控制面 `Observe`/`Decide` 未发数据面 HTTP 请求时填 `null` |
| `reasonCode` | `string` | 实测判定原因码（如 `OK`、`ProviderPolicyDenied`、`SnapshotStale`、`BindingRevoked`、`ProviderApproved`） |
| `gate` | `{httpStatus, decision, reasonCode, ruleBasis, policyDigest, snapshotAgeSeconds}` | **必填**：`decision` 为 `Allow` / `Deny` / `ControlPlane`；`ruleBasis` 写明命中的具体确定性规则；失联 `SnapshotStale` 事件的 `snapshotAgeSeconds` 必须填写从 Gate 响应/审计记录提取的实测秒数（其余非失鲜事件填 `null`） |
| `correlationId` | `string \| null` | 跨边界调用关联 ID（如 `run-act1:1` / `probe-xxxx:1`），与 `evidenceRef.correlationId` 严格一致 |
| `agentBehavior` | `string` | **必填非空**：环境护栏变化导致 Agent / Executor 发生的实测外部行为差异（放行、局部停手降级、断联停手、撤权拒签/拒放），严禁编造模型内心独白 |
| `evidenceRef` | `{consumer, provider, providerEvidenceDigest, credentialRef, correlationId}` | 双边证据落点：`consumer` 指向 Consumer 证据文件或 probe 记录，`provider` 指向 `provider-audit/<providerEvidenceId>.json`，`providerEvidenceDigest` 为 `sha256:...`，`credentialRef` 仅允许非机密 `obo-cred-*` ID |

**机密零容忍校验（`evidencebundle.Validate` 机械强制）**：序列化后的 JSON 若包含 `OBO_SIGNING_KEY`、`SYNC_TOKEN` 或任何 JWT Base64URL 头部前缀 `eyJhbGci`，生成器直接报错失败，拒绝写出文件。

---

## 5. Run Delta：如何用 `baseline-bundle.json` 对比新运行结果

每次运行都会产生变化的**瞬态字段（Ephemeral Fields）**：

- 顶层：`generatedAt`、`commit`
- 事件级：`timestamp`、`resourceVersion`、`statusChange.resourceVersion`、`correlationId`、`evidenceRef.{consumer, provider, providerEvidenceDigest, credentialRef, correlationId}`、`gate.snapshotAgeSeconds`（实测浮点耗时，需满足 `> snapshotFreshnessSeconds`）

跨运行必须保持稳定的**契约不变量（Invariant Fields）**：

- `schemaVersion`、`honesty`、`securityProbes`
- `scripts[].{id, executionOrder, passed, claim}` 与 `scripts[].entities[].{kind, namespace, name}`
- `scripts[].events[].{index, phase, entity, resourceRef, configChange.field, configChange.before, configChange.after, httpStatus, reasonCode}` 以及 `gate.{httpStatus, decision, reasonCode}`（注：`providerPolicyDigest` 对同一 `ServiceExport` spec 确定性恒等！）

使用 `python3` 一键计算 **Normalized Run Delta**（剥离瞬态字段后应零差异，同时输出实测耗时/版本增量摘要）：

```bash
python3 - examples/env-kernel-service-binding/evidence/baseline-bundle.json \
          examples/env-kernel-service-binding/evidence/evidence-bundle.json <<'PY'
import json, sys

base = json.load(open(sys.argv[1]))
curr = json.load(open(sys.argv[2]))

def scrub(b):
    out = {
        "schemaVersion": b["schemaVersion"],
        "sourceMode": b["source"]["mode"],
        "honesty": b["honesty"],
        "securityProbes": b["securityProbes"],
        "verdictPassed": b["verdict"]["passed"],
        "scripts": [],
    }
    for sc in b["scripts"]:
        events = []
        for ev in sc["events"]:
            age = ev["gate"].get("snapshotAgeSeconds")
            events.append({
                "index": ev["index"],
                "phase": ev["phase"],
                "entity": ev["entity"],
                "configChange": ev["configChange"],
                "httpStatus": ev["httpStatus"],
                "reasonCode": ev["reasonCode"],
                "gateDecision": ev["gate"]["decision"],
                "gateReason": ev["gate"]["reasonCode"],
                "policyDigest": ev["gate"]["policyDigest"],
                "hasValidStaleAge": (age is not None and age > b["honesty"]["snapshotFreshnessSeconds"]) if ev["reasonCode"] == "SnapshotStale" else True,
            })
        out["scripts"].append({"id": sc["id"], "passed": sc["passed"], "events": events})
    return out

sb, sc = scrub(base), scrub(curr)
if sb == sc:
    print(f"RUN DELTA: CLEAN (0 semantic regressions; baseline={base['generatedAt']} -> current={curr['generatedAt']}, mode={curr['source']['mode']})")
else:
    print("RUN DELTA: DRIFT DETECTED")
    sys.exit(1)
PY
```

---

## 6. 阶段 2 前端 / Live 控制台消费方式

阶段 2 UI 直接读取单个 `evidence-bundle.json`（可选配 `baseline-bundle.json` 计算 Delta），按以下四块无状态渲染：

1. **顶部诚实边界条（Honesty Banner）**：直接绑定 `honesty` 与 `source`（展示 `mode=cluster/local`、`HS256 demo`、`Ed25519: not-yet`、`syncAuth: bearer-token-demo-secret`、`snapshotFreshness: 10s`、`networkPolicy`）。
2. **中心「环境实体环抱 Agent」拓扑环（Entity Ring）**：
   - 圆心渲染 `environmentEnvelope.agentHome`（`AgentDefinition/sre-agent`）；
   - 内环与外环按 `environmentEnvelope.boundaryOwners[]` 及当前选中剧本的 `scripts[i].entities[]` 渲染抽象实体卡片，高亮 `changeInScript` 发生变更的实体节点。
3. **四阶段因果时间轴（`Observe → Decide → Act → Verdict`）**：
   - 遍历 `scripts[i].events[]`：左侧显示 `entity` + `configChange (before → after)` + `statusChange (before → after @ rv)`；中间显示 `gate (httpStatus + reasonCode + ruleBasis)`；右侧显示 `agentBehavior` 与可展开的 `evidenceRef`（`correlationId` / `credentialRef` / `providerEvidenceDigest`）。
4. **Run Delta 对比抽屉**：将当前 `evidence-bundle.json` 与 `baseline-bundle.json` 按第 5 节归一化规则对比，展示每个剧本的策略摘要一致性、HTTP/ReasonCode 稳定性以及 `SnapshotStale` 实测年龄变化。
