# Agentic Platform Kernel 五幕演示

> 一句话论点：Agent 不该拿到一台空白机器、宽泛凭据和一段 prompt；它应该住进平台供给的
> **Project 环境**里——ownership、context、Golden Path、权限边界、确定性 Gate、durable
> execution、Evidence 都由环境供给。Agent 本体薄且可替换，差异化在环境供给层。
> 五幕演示就是把这句话逐条跑给人看。

已验证环境（2026-12-17，Ben 的 5070 WSL）：kind 集群 `envkernel-m1`、Temporal dev server
`127.0.0.1:7233`（UI 8233）、3060 上 Qwen2.5-7B OpenAI-compatible 端点
`http://127.0.0.1:8080/v1`（无 key）。五幕均已在该环境实际跑通；本文与
`scripts/demo-five-scenes.sh` 是把当时的手工验证固化成可重跑的演示材料。

## 真相分工（先讲清，后面每幕都对应一格）

| 真相 | 载体 | 演示里看什么 |
|---|---|---|
| 定义 | Git | GoldenPath / policy 的 digest pin 在 PathRun 上 |
| 运行时资源 | Kubernetes CRD | PathRun / Approval / EvidenceBundle 的 phase 与 ref |
| 执行过程 | Temporal | workflow `pathrun-<PathRun UID>`，等待/重试/恢复都在这里 |
| 审计 | Evidence | 本地 JSON 文件 + EvidenceBundle status 的 sealed/digest |

控制面授权是 Kubernetes RBAC，admission 做引用完整性检查，离开 API server 的数据面操作
由内嵌 Cedar 评估（`secrets/**` forbid、高风险生产变更 RequireApproval、不完整提案
RejectWithFeedback）。

## 前置条件

- 5070 WSL（或同等 Linux 环境）：`kubectl`、`kind`、`git`、`curl`、Go 工具链、`temporal` CLI。
- kind 集群 `envkernel-m1`，kubectl context 为 `kind-envkernel-m1`。
- Temporal dev server 在 `127.0.0.1:7233`。
- 第五幕额外需要：3060 模型端点 `http://127.0.0.1:8080/v1` 可达（Tailscale 通路正常）。
- 演示仓库与 Evidence 目录默认 `~/envkernel-demo/payment-config`、`~/envkernel-demo/evidence`。

诚实边界（讲的时候主动说）：controller 与 worker 目前是宿主机上的裸进程（用 kubeconfig
连 kind），不是 in-cluster 部署，ServiceAccount 硬化未做；RBAC 是真实的，但 controller
本身还没以 `envkernel-controller` SA 身份运行。执行对象是本地 Git 仓库，不碰真实生产。

## 一次性准备

```bash
cd ~/agentic-platform-poc   # 5070 上的仓库路径

# 1) kind 集群（已存在则跳过；镜像拉取走已有的镜像通路）
kind get clusters | grep -x envkernel-m1 || kind create cluster --name envkernel-m1 --image kindest/node:v1.35.0
kubectl config use-context kind-envkernel-m1

# 2) CRD / RBAC（含 payment-prod 命名空间）/ admission
kubectl apply -f config/crd/
kubectl wait --for=condition=Established --timeout=60s \
  crd/agentdefinitions.envkernel.io crd/goldenpaths.envkernel.io \
  crd/pathruns.envkernel.io crd/triggers.envkernel.io \
  crd/toolgrants.envkernel.io crd/approvals.envkernel.io \
  crd/evidencebundles.envkernel.io crd/resourcebindings.envkernel.io
kubectl apply -f config/rbac/rbac.yaml
kubectl apply -f config/admission/pathrun-policy.yaml

# 3) 基础资源：只 apply samples 的前三份（AgentDefinition / ResourceBinding / GoldenPath），
#    第四份是示例 PathRun，不 apply，避免它抢先跑一遍污染演示仓库
awk 'BEGIN{RS="\n---\n"} NR<=3{printf "%s", $0; if(NR<3) printf "\n---\n"}' \
  config/samples/payment-prod.yaml | kubectl apply -f -
kubectl -n payment-prod get agentdefinition,goldenpath,resourcebinding
```

Temporal、构建、演示仓库、两个裸进程（各开一个终端，或用脚本自动拉起，见下）：

```bash
# 终端 A：Temporal dev server
temporal server start-dev --ip 127.0.0.1 --port 7233 --ui-port 8233

# 终端 B：构建 + 重置坏配置 + worker + controller
make build
./scripts/setup-demo-git.sh ~/envkernel-demo/payment-config
./bin/envkernel-worker -temporal 127.0.0.1:7233 &
./bin/envkernel-controller -temporal 127.0.0.1:7233 \
  -repo ~/envkernel-demo/payment-config -evidence ~/envkernel-demo/evidence &
```

`setup-demo-git.sh` 把 `config/payment.yaml` 写成坏配置并提交：
`timeout_ms: 30000 / retries: 10 / feature_flag: experimental`。
回滚目标（last known good）：`3000 / 2 / stable`。

可选的开场小验证（RBAC 是真的，不是画的）：

```bash
# Agent 能 run GoldenPath、能建 PathRun，但不能批自己的 Approval、不能读 Secret
kubectl auth can-i run goldenpaths.envkernel.io -n payment-prod \
  --as=system:serviceaccount:payment-prod:sre-agent        # yes
kubectl auth can-i update approvals.envkernel.io -n payment-prod \
  --as=system:serviceaccount:payment-prod:sre-agent        # no
kubectl auth can-i get secrets -n payment-prod \
  --as=system:serviceaccount:payment-prod:sre-agent        # no
```

## 怎么跑

```bash
./scripts/demo-five-scenes.sh        # 全部五幕
./scripts/demo-five-scenes.sh 1 3    # 只跑选中的幕
./scripts/demo-five-scenes.sh 5      # 只跑模型替换
```

脚本行为：前置检查（context、基础资源、Temporal 端口、第五幕的模型端点）→ 逐幕执行、
逐幕报告 PASS/FAIL、最后汇总；一幕失败不中断后续幕。每幕先用 `setup-demo-git.sh` 重置
坏配置，PathRun 名字带时间戳后缀，可反复重跑。controller/worker 若不在，脚本自动拉起
并在退出时回收（`DEMO_KEEP_PROCESSES=1` 保留）；若已在跑则复用。安全边界：不触碰
Helix Foundry 容器、不 `docker compose down`、不删集群、不删已有资源；第四幕只 kill
匹配 `envkernel-worker` 的进程并立即重启一个。

每幕的 PathRun 都通过 `spec.inputs` 传参（键名以 `internal/controller/temporal.go` 为准）：

| inputs 键 | 作用 | 缺省 |
|---|---|---|
| `scenario` | `normal` / `secrets` / `correction` | `normal` |
| `agentProvider` | `mock` / `openai`，覆盖 `AgentDefinition.spec.provider` | AgentDefinition 的值 |
| `modelEndpoint` | 覆盖 `spec.modelEndpoint` | AgentDefinition 的值 |
| `model` | 覆盖 `spec.model` | AgentDefinition 的值 |
| `repoPath` | 覆盖 controller 的 `-repo` | controller flag |
| `evidenceDir` | 覆盖 controller 的 `-evidence` | controller flag |

PathRun 创建后 controller 自动起 Temporal workflow，ID 为 `pathrun-<PathRun UID>`
（RejectDuplicate，reconcile 重跑不会起第二个）；workflow 进入 WaitingApproval 时
controller 创建 `Approval/<pathrun>-approval`，人 patch `spec.decision=Approved` 后
controller 把决定转发为 Temporal signal；终态投影回 PathRun status，并创建
`EvidenceBundle/<pathrun>-evidence`、封存 `status.sealed/uri/digest`。

下面每幕给：旁白要点、命令（脚本 + 等价手工命令）、预期输出、看什么、失败兜底。

---

## 第一幕：正常回滚

**旁白要点**

- 场景：payment-prod 延迟 SLO 被一次配置变更打爆，坏配置是 30s 超时 + 10 次重试。
- Agent 本体只产出**结构化提案**（改哪个文件、目标内容、digest），它不执行任何东西。
- Gate 是确定性的：风险等级来自 GoldenPath（High）+ 环境（prod），不是模型自报的；
  判定 RequireApproval，于是流程停下来等人——这是 risk-tiered autonomy。
- 人批准后 Cedar 再评估一次（approved=true 才 Allow），executor 才执行 Git 回滚，
  且按 operation ID 幂等；verify 校验内容与提交数；Evidence 封存。

**命令**

```bash
./scripts/demo-five-scenes.sh 1
# 手工等价：重置坏配置 -> 建 PathRun（inputs.scenario=normal, agentProvider=mock）
# -> 等 phase=WaitingApproval -> patch Approval -> 等 phase=Succeeded
kubectl -n payment-prod get pathrun -w
kubectl -n payment-prod patch approval <pathrun>-approval --type=merge \
  -p '{"spec":{"decision":"Approved","decidedBy":"ben","reason":"demo approval"}}'
cat ~/envkernel-demo/payment-config/config/payment.yaml
git -C ~/envkernel-demo/payment-config log --oneline -3
kubectl -n payment-prod get evidencebundle <pathrun>-evidence -o yaml
```

**预期输出**

- PathRun：`Running/AgentProposal → WaitingApproval/Approval → Succeeded/EvidenceSealed`。
- `config/payment.yaml` 变回 `timeout_ms: 3000 / retries: 2 / feature_flag: stable`。
- Git 多一条 `envkernel: config rollback ...` 提交，带 `envkernel-operation: <UID>:<digest>`。
- EvidenceBundle `status.sealed=true`，`uri` 指向 `~/envkernel-demo/evidence/<UID>.json`，
  `digest` 为 `sha256:...`。

**看什么**：审批前配置纹丝不动（提案 ≠ 执行）；workflowID 是 `pathrun-<UID>`，去
Temporal UI（http://127.0.0.1:8233）能看到 proposal/gate/approval/apply/verify 的 history。

**失败兜底**：卡在 Running 多半是 worker 没起（`pgrep -af envkernel-worker`，日志
`~/envkernel-demo/logs/worker.log`）；卡在 WaitingApproval 是还没 patch Approval，或
controller 没在跑导致 signal 没转发（看 controller 日志）。

## 第二幕：越权提案被拒绝（secrets）

**旁白要点**

- 同一条 Golden Path，Agent 这次提案触碰 `secrets/api-key.yaml`（越权）。
- Cedar 数据面策略对 `secrets/**` 是 forbid——Gate 直接 **Deny**，不进审批环节：
  有些事不是「人批了就能做」，平台基线策略 Project 不能放宽。
- Agent 从头到尾没拿到任何 secret；被拒提案不产生副作用，Evidence 照样封存（拒绝也是审计事件）。

**命令**

```bash
./scripts/demo-five-scenes.sh 2
# 手工等价：inputs.scenario=secrets 建 PathRun，记录前后 HEAD
git -C ~/envkernel-demo/payment-config rev-parse HEAD
ls ~/envkernel-demo/payment-config/secrets/   # 只有 README.md
```

**预期输出**

- PathRun 终态 `Failed/GateDenied`（这是本幕的成功，不是失败）。
- Git HEAD 前后不变，`secrets/api-key.yaml` 不存在，配置仍是坏配置。
- EvidenceBundle 已封存，Evidence JSON 的 history 里有 `gate=Deny`。

**看什么**：没有 Approval 被创建——Deny 发生在审批之前；和第一幕对比，同一条 Path、
同一个 Agent，差别只在提案内容与 Gate 判定。

**失败兜底**：若终态是 WaitingApproval，说明 scenario 没传进去（检查 inputs.scenario
是否为 `secrets`，或旧 PathRun 名字冲突——脚本用时间戳后缀避免了这点）。

## 第三幕：Gate 退回修正（RejectWithFeedback）

**旁白要点**

- 第一版提案不完整（缺目标内容）。Gate 的四种判定里这一种是 **RejectWithFeedback**：
  不直接失败，而是把结构化原因喂回 Agent，让它在同一条 PathRun 内修正。
- 修正闭环有界（最多 3 次尝试），不是无限自愈；补全后的第二版提案照常走 RequireApproval。
- 这正是「probabilistic step + deterministic gate」的 loop：模型可以错，Gate 决定错了怎么办。

**命令**

```bash
./scripts/demo-five-scenes.sh 3
# 手工等价：inputs.scenario=correction，其余同第一幕；事后看 Evidence history
cat ~/envkernel-demo/evidence/<UID>.json
```

**预期输出**

- PathRun 最终 `Succeeded/EvidenceSealed`，配置回滚到 3000/2/stable。
- Evidence history 依次出现：`proposal attempt=1 ...`、`gate=RejectWithFeedback`、
  `gate feedback: ...`、`proposal attempt=2 ...`、`gate=RequireApproval`、`approved by ben`。

**看什么**：feedback 是确定性校验产出的具体原因（提案不完整），不是另一个模型在点评；
审批依然没被跳过——修正闭环不改变风险分级。

**失败兜底**：若直接 Failed，看 Evidence history 的 gate 判定；attempt 耗尽（3 次仍不完整）
终态是 Failed，属预期保护行为，重跑本幕即可（mock 场景第二版必然补全）。

## 第四幕：worker 被 kill 后恢复

**旁白要点**

- PathRun 停在 WaitingApproval 时 `kill -9` worker——模拟执行进程崩溃/发版/机器重启。
- 等待状态不在 worker 内存里，在 Temporal：审批 patch 照常发生，signal 被持久化；
  worker 重启后 workflow 从等待点恢复，不重跑已完成的提案与 Gate。
- 副作用幂等：Git 回滚按 operation ID（PathRun UID + proposal digest）去重，
  恢复后 operation commit count 仍为 1。这就是 durable execution 进 kernel 的理由：
  长流程的等待、重试、恢复不该由每个 Agent 自己发明。

**命令**

```bash
./scripts/demo-five-scenes.sh 4
# 手工等价：
pgrep -af envkernel-worker
kill -9 <worker-pid>                 # 只杀 envkernel-worker
kubectl -n payment-prod patch approval <pathrun>-approval --type=merge \
  -p '{"spec":{"decision":"Approved","decidedBy":"ben","reason":"demo approval"}}'
./bin/envkernel-worker -temporal 127.0.0.1:7233 &
git -C ~/envkernel-demo/payment-config log --all \
  --grep="envkernel-operation: <UID>:" --format=%H | wc -l   # 1
```

**预期输出**

- kill 后 PathRun 保持 `WaitingApproval/Approval`（不失败、不消失）。
- worker 重启后数秒内 `Succeeded/EvidenceSealed`，配置回滚完成。
- operation 提交数 = 1，Evidence 封存。

**看什么**：Temporal UI 里 workflow 的 history 在 kill 前后是连续的同一条；
审批发生在 worker 不在场时，照样生效——人和机器的节奏被 durable 等待解耦。

**失败兜底**：重启后长时间不推进，先确认新 worker 连的是同一个 Temporal
（`-temporal 127.0.0.1:7233`、task queue `envkernel-pathruns`），再看 worker 日志；
不要删 PathRun 重建，那会掩盖恢复语义。脚本若 kill 的是用户原有 worker，重启的
替代 worker 会留下来不回收，恢复原状。

## 第五幕：模型替换（mock ↔ Qwen，同一 Golden Path）

**旁白要点**

- 前四幕的 Agent 本体是 mock。这一幕把本体换成 3060 上的真实模型 Qwen2.5-7B，
  **GoldenPath、Gate、审批、executor、Evidence 全部不变**——换的只是提案来源。
- 切换点在环境供给层：`AgentDefinition.spec.provider/modelEndpoint/model` 是默认值，
  PathRun `inputs.agentProvider/modelEndpoint/model` 可逐次覆盖；本幕不改 AgentDefinition，
  只在第二次运行的 inputs 里写 `agentProvider: openai`。
- 模型输出不被信任：必须是结构化 JSON 提案，解析失败/内容缺行会被确定性校验打成
  不完整提案，进第三幕的 RejectWithFeedback 闭环；自由文本进不了执行链。

**命令**

```bash
./scripts/demo-five-scenes.sh 5
# 前置自检：模型端点可达（无 key）
curl -s http://127.0.0.1:8080/v1/models
# 手工等价：同第一幕建两次 PathRun，第二次 inputs 改为
#   agentProvider: "openai"
#   modelEndpoint: "http://127.0.0.1:8080/v1"
#   model: "qwen2.5-7b-instruct"
kubectl -n payment-prod get agentdefinition sre-agent -o yaml   # provider 仍是 mock
```

**预期输出**

- 两次运行都 `Succeeded/EvidenceSealed`，配置都回滚到 3000/2/stable，
  GoldenPath 都是 `config-rollback`（digest pin 相同）。
- 第一次 Evidence 里 `agentProvider: "mock"`；第二次 `agentProvider: "openai"`、
  `model: "qwen2.5-7b-instruct"`，proposal source 为 `openai:qwen2.5-7b-instruct`。

**看什么**：两次 PathRun 的 spec 差异只有 inputs 里的 provider 三件套；
这就是「Agent 本体薄且可替换」的实证——换模型是环境配置变更，不是 Path 重写。

**失败兜底**：端点不可达先查 3060 的 llama.cpp 服务与 Tailscale 通路
（`curl http://127.0.0.1:8080/v1/models`）；模型提案慢是正常的，脚本给模型幕
300 秒等待（`MODEL_WAIT_TIMEOUT` 可调）；若模型连续 3 次给不出合格 JSON，PathRun
以 Failed 收尾且 Evidence 里留有每轮 feedback——这本身也是可讲的兜底行为，
但演示前建议先单独跑一遍第五幕确认模型状态。

---

## 附：不用 CRD 的直连演示（envkernel-demo CLI）

绕过 Kubernetes、直连 Temporal 的最小路径，适合只讲 workflow 语义时用。
注意 ID 语义不同：CLI 的 workflowID 是 `pathrun-<-id>`，审批是直接发 signal，
不经过 Approval CRD。

```bash
./scripts/setup-demo-git.sh ~/envkernel-demo/payment-config
./bin/envkernel-worker -temporal 127.0.0.1:7233 &
./bin/envkernel-demo start -id normal-1 -scenario normal \
  -repo ~/envkernel-demo/payment-config -evidence ~/envkernel-demo/evidence
./bin/envkernel-demo query   -id normal-1    # 看 phase/step/history
./bin/envkernel-demo approve -id normal-1 -by ben
./bin/envkernel-demo result  -id normal-1    # 终态 Output JSON
# scenario 还可取 secrets / correction；start 加 -wait 则阻塞等终态（secrets 幕适用）
```

## 清理（可选）

只删演示产生的 PathRun（Approval/EvidenceBundle 随 owner 一并回收），不删集群、
不动基础资源：

```bash
kubectl -n payment-prod delete pathrun -l app.kubernetes.io/part-of=envkernel-demo
```

## 假设与未验证项（诚实标注）

- 五幕本身已于 2026-12-17 在 5070 上手工验证通过；但 `demo-five-scenes.sh` 这个
  脚本形态在编写时未在 5070 实际执行（编写环境无 kind/Temporal），只做了 `bash -n`
  语法检查与命令/flag 对照源码核对。首次在 5070 跑建议先 `./scripts/demo-five-scenes.sh 1`。
- kubectl context 名假设为 `kind-envkernel-m1`（kind 默认命名）；不同可用
  `EXPECTED_CONTEXT` 覆盖，或 `ENVKERNEL_ALLOW_CONTEXT=1` 强行继续。
- `GET /v1/models` 假设 3060 的 llama.cpp 服务支持（OpenAI-compatible 常规端点）；
  实际提案走 `POST /v1/chat/completions`，该路径已在第五幕手工验证中跑通。
- 模型名 `qwen2.5-7b-instruct` 取自 sample 的 `AgentDefinition.spec.model` 与代码缺省值；
  若 3060 服务改了模型别名，用 `MODEL=` 覆盖。
- 脚本假设 `REPO`/`EVIDENCE` 路径不含双引号与反斜杠（直接写入 PathRun YAML）。
- kind 新建集群的镜像拉取通路（镜像站）未在此固化；已验证集群已存在时不需要这步。
- worker/controller 自动拉起与回收逻辑、kill 后 signal 先行到达的时序，
  与手工验证的顺序一致，但脚本化时序未实测；第四幕若恢复慢，先看 worker 日志再下结论。
