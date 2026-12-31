# `env-kernel-demo-live` — Loopback / Tailnet 受控 Live 证据控制台（阶段 3）

本目录提供 `env-kernel` 演示阶段 3 的**零第三方依赖 Go 薄封装服务（Live Wrapper）**。它在本地 `k3d` 集群宿主机的 loopback 地址（默认 `127.0.0.1:18087`）上复用阶段 2 静态前端 [`examples/env-kernel-demo-site/`](../env-kernel-demo-site/)，并增量挂载实时集群脉搏（`GET /api/pulse`）与固定参数白名单写接口（整轮重跑 4 剧本、停/恢复同步桥看 `503 SnapshotStale` 熔断）。

内核术语首现说明：**Project**（对应隔离权责边界的 Kubernetes Namespace）、**GoldenPath**（平台预定义的版本化路径契约）、**PathRun**（单次路径受控运行记录）、**Gate**（无“AI 判 AI”的确定性策略/新鲜度/指标门禁）、**Approval**（职责分离的防自批人工审批资源）、**ToolAdapter**（平台托管的工具路由与短时凭据需求契约）、**ToolGrant**（限定风险与目标的窄权限许可）、**ResourceBinding**（外部或跨项目标的归属形态投影）、**EvidenceBundle**（只存引用与摘要的无密证据资源），数据面实际动作由不挂载 Kubernetes Token 的受控执行器 **Executor**（内核中为 Temporal worker 进程）代为发起。

---

## 为什么采用独立零依赖 `go.mod`

在“独立 `go.mod`”与“并入根 module”二选一中，本组件选择**独立 `go.mod`（仅含 `go 1.27.0`，零 `require` 依赖）**，理由如下：

1. **机械化保证零第三方依赖**：`go.mod` 无任何外部包（甚至无需 `go.sum`），100% 基于 Go 标准库实现，即使在离线或出站代理不可用的主机上编译/测试也零网络下载。
2. **严守内核/扩展边界（`AGENTS.md` 第 1 节）**：Live 演示封装属于内核外观测与触发薄层，不向根模块或冻结的 9 个核心资源引入任何演示耦合。
3. **自动纳入全仓 CI 门禁（`AGENTS.md` 第 6 节）**：`scripts/ci/run.sh`（`make ci`）会自动递归发现仓库内所有 `go.mod`，对本模块执行 `gofmt -l`、`go vet ./...` 与 `go test -race ./...`，同时也支持在本目录独立一键执行 `go test -race ./...`。

---

## 架构与数据流

```text
Tailscale tailnet 浏览器 (tailscale serve HTTPS -> http://127.0.0.1:18087)
        │
        ▼
  demo-live (仅绑 loopback 127.0.0.1:18087，非 loopback 拒绝启动，不开 CORS)
   ├─ GET / , /app.js , /style.css         ──► 服务 examples/env-kernel-demo-site/（防路径穿越与软链逃逸）
   ├─ GET /data/{evidence,baseline}-bundle.json ──► 每次请求实时读盘（Cache-Control: no-store，缺失如实 404）
   ├─ GET /api/pulse                       ──► 并发有界超时（默认 5s/项）采集集群与磁盘状态，失败项 null + errors[]
   │    ├─ kubectl get --raw /api/v1/namespaces/risk-prod/services/risk-service:8080/proxy/readyz -v=8
   │    ├─ kubectl get deployment env-kernel-service-binding-controller -n envkernel-system -o json
   │    ├─ kubectl get <9 core .envkernel.io + 2 .collab.envkernel.io> -A -o json
   │    └─ 磁盘 evidence-bundle.json (verdict / generatedAt / commit) + 当前写动作状态
   ├─ GET /api/actions/status              ──► state(idle/running/done/failed), startedAt, finishedAt, exitCode, logTail(<=8KiB)
   └─ POST /api/actions/{rerun,controller-stop,controller-start}
        └─ 单互斥锁串行（忙碌返回 HTTP 409）、零自由参数、固定 argv 执行（无 shell 拼接）
```

### 为什么 `/readyz` 采用 `kubectl` Service Proxy 而非 `kubectl port-forward`

1. **跨越 Pod 重启无断流**：执行 `POST /api/actions/rerun` 时，`run.sh --cluster` 会执行 `rollout restart deployment/risk-service`。常驻 `kubectl port-forward` 会在启动时锁定单一后端 Pod 连接，Pod 滚动重建后隧道即永久断开并需要额外守护重连与本地端口分配；而 apiserver Service Proxy（`/services/risk-service:8080/proxy/readyz`）每次轮询为无状态短请求，按当前 `Endpoints` 动态路由（`risk-service` 的 Kubernetes `readinessProbe` 故意绑在 `/healthz`，因此在 `/readyz` 返回 `503 SnapshotStale` 熔断期间 Service 端点依然保持在位）。
2. **零额外监听端口**：直接复用已收敛在 `127.0.0.1:44225` 的本地 apiserver 连接，不在宿主机增开任何转发端口。
3. **保留 HTTP `503` 熔断响应体中的实测快照年龄**：当 `binding-controller` 停机超过 `10s`、`risk-service /readyz` 返回 `503 SnapshotStale` 时，常规 `kubectl get --raw` 因响应非 `metav1.Status` 会以退出码 `1` 丢弃 `stdout`。本封装传入 `-v=8` 并同时解析 `stdout` 与 client-go `Response Body` 原始报文，确保 `503` 下的 `ready=false`、`reason="SnapshotStale"` 与 `snapshotAgeSeconds` 被原样提取，绝不把确定性门禁熔断误吞为传输错误。

---

## 配置项（CLI Flags 与环境变量）

所有运行参数均可通过命令行 Flag 或环境变量配置（Flag 优先级高于环境变量）：

| CLI Flag | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `-addr` | `DEMO_LIVE_ADDR` | `127.0.0.1:18087` | 监听地址；host 必须为 `127.0.0.1`、`::1` 或 `localhost`，否则启动直接退出（exit `2`） |
| `-root` | `DEMO_LIVE_ROOT` | `.`（当前工作目录） | 仓库根目录，用于推导下方各默认相对路径 |
| `-site` | `DEMO_LIVE_SITE` | `<root>/examples/env-kernel-demo-site` | 静态前端资产目录 |
| `-bundle` | `DEMO_LIVE_BUNDLE` | `<root>/examples/env-kernel-service-binding/evidence/evidence-bundle.json` | 当前证据包 JSON 路径 |
| `-baseline` | `DEMO_LIVE_BASELINE` | `<root>/examples/env-kernel-service-binding/evidence/baseline-bundle.json` | Run Delta 对比基线 JSON 路径 |
| `-kubectl` | `DEMO_LIVE_KUBECTL` | `<root>/.tools/kubectl`（不存在则查 `PATH`） | `kubectl` 可执行文件路径 |
| `-kubeconfig` | `DEMO_LIVE_KUBECONFIG` | `<root>/.tools/kubeconfig`（不存在则回退 `KUBECONFIG`） | 集群 `kubeconfig` 文件路径 |
| `-rerun-script` | `DEMO_LIVE_RERUN_SCRIPT` | `<root>/examples/env-kernel-service-binding/run.sh` | 整轮重跑调用的验收脚本 |
| `-rerun-mode` | `DEMO_LIVE_RERUN_MODE` | `--cluster` | 仅允许 `--cluster` 或 `--local`（其他值拒绝启动） |
| `-pulse-timeout` | `DEMO_LIVE_PULSE_TIMEOUT` | `5s` | `/api/pulse` 内单条 `kubectl` 子进程超时上限 |
| `-rerun-timeout` | `DEMO_LIVE_RERUN_TIMEOUT` | `15m` | `POST /api/actions/rerun` 整轮重跑有界超时 |
| `-scale-timeout` | `DEMO_LIVE_SCALE_TIMEOUT` | `30s` | `controller-stop` / `controller-start` / 重跑后恢复副本超时 |
| `-risk-namespace` | `DEMO_LIVE_RISK_NAMESPACE` | `risk-prod` | Provider `risk-service` 所在 Namespace |
| `-risk-service` | `DEMO_LIVE_RISK_SERVICE` | `risk-service` | Provider `Service` 名称 |
| `-risk-port` | `DEMO_LIVE_RISK_PORT` | `8080` | Provider `Service` 端口 |
| `-controller-namespace` | `DEMO_LIVE_CONTROLLER_NAMESPACE` | `envkernel-system` | `binding-controller` Deployment 所在 Namespace |
| `-controller-deployment` | `DEMO_LIVE_CONTROLLER_DEPLOYMENT` | `env-kernel-service-binding-controller` | `binding-controller` Deployment 名称 |
| `-log-tail-bytes` | `DEMO_LIVE_LOG_TAIL_BYTES` | `8192` | `logTail` 保留的尾部最大字节数（UTF-8 边界安全截断 + ANSI 剥离） |

---

## 构建、测试、启动与实操命令

以下命令假设在仓库根目录执行，且集群宿主机上的 Go 位于 `~/.local/go/bin`、`kubectl` 与 `kubeconfig` 位于 `.tools/`：

### 1. 单元测试与静态检查（不依赖真集群）

```bash
export PATH="$HOME/.local/go/bin:$PATH"
(cd examples/env-kernel-demo-live && go vet ./... && go test -race -v -count=1 ./...)
```

### 2. 编译与启动 Loopback Live 服务

```bash
export PATH="$HOME/.local/go/bin:$PATH"
mkdir -p bin
(cd examples/env-kernel-demo-live && go build -trimpath -o ../../bin/env-kernel-demo-live ./cmd/demo-live)

# 在仓库根目录启动（默认绑定 127.0.0.1:18087，自动读取 .tools/kubectl 与 .tools/kubeconfig）
./bin/env-kernel-demo-live
```

如需接入 Tailscale tailnet（仅 tailnet 设备可达，**严禁**开启 Funnel 或公网暴露）：

```bash
tailscale serve --bg http://127.0.0.1:18087
tailscale serve status
```

### 3. `curl` 脉搏观测与受控触发示例

```bash
# 1) 读取实时集群脉搏（readyz 年龄、controller 副本、9+2 CR 计数、当前 bundle 汇总）
# 注：若宿主机 shell 配有 HTTP_PROXY，请附带 --noproxy 127.0.0.1 直连本地回环
curl --noproxy 127.0.0.1 -fsS http://127.0.0.1:18087/api/pulse | python3 -m json.tool

# 2) 熔断演练：停掉 binding-controller (replicas=0)，每 3s 观察 snapshotAgeSeconds 增长，
#    超过 10s 后 /api/pulse 中 ready 翻转为 false、reason 变为 "SnapshotStale"
curl --noproxy 127.0.0.1 -i -X POST http://127.0.0.1:18087/api/actions/controller-stop
curl --noproxy 127.0.0.1 -fsS http://127.0.0.1:18087/api/actions/status | python3 -m json.tool

# 3) 恢复 binding-controller (replicas=1)，观察 /readyz 自动恢复为 ready=true, reason="OK"
curl --noproxy 127.0.0.1 -i -X POST http://127.0.0.1:18087/api/actions/controller-start

# 4) 触发整轮重跑（act1 -> act3 -> act6 -> act4），生成新 bundle 原子覆盖并强制恢复 controller=1
curl --noproxy 127.0.0.1 -i -X POST http://127.0.0.1:18087/api/actions/rerun
curl --noproxy 127.0.0.1 -fsS http://127.0.0.1:18087/api/actions/status | python3 -m json.tool
```

---

## `/api/pulse` 字段口径说明

- **`ready` / `reason` / `snapshotAgeSeconds`**：来自 `risk-service` `/readyz`；`503 SnapshotStale` 或 `503 SnapshotNotReady` 时原样保留 `ready=false` 及实测秒数；仅当 apiserver / Service 不可达或非 `/readyz` 响应时置 `null` 并写入 `errors[]`。
- **`resources`（9 核心 + 2 扩展活跃 CR 计数口径）**：分别执行 `kubectl get <plural>.<group> -A -o json`（9 个 `.envkernel.io` 核心资源：`agentdefinitions`、`approvals`、`evidencebundles`、`goldenpaths`、`pathruns`、`resourcebindings`、`tooladapters`、`toolgrants`、`triggers`；2 个 `.collab.envkernel.io` 扩展资源：`servicebindings`、`servicebindingapprovals`），统计全命名空间下 `items[]` 中**未处于删除终结态（即 `metadata.deletionTimestamp` 为空）**的活跃对象数；单个 CRD 查询失败仅将该键置为 `null` 并记入 `errors[]`。
- **`controller`**：读取 `envkernel-system/env-kernel-service-binding-controller` 的 `spec.replicas`（`desired`）与 `status.readyReplicas`（`ready`，遵循 Kubernetes `DeploymentStatus` 零值 `omitempty` 语义）。
- **`bundle`**：实时读取磁盘 `evidence-bundle.json` 的 `verdict.{passed,passedScripts,totalScripts,totalEvents,summary}`、`generatedAt`、`commit` 与 `source.{mode,clusterName}`。

---

## 安全与诚实边界

- **仅绑 Loopback（物理拒绝非回环监听）**：启动时先经 `ValidateLoopbackAddr` 校验 host 必须为 `127.0.0.1`、`::1` 或 `localhost`（`0.0.0.0`、`:18087`、局域网/Tailscale IP 一律拒绝启动），监听建立后再对 `net.TCPAddr.IP.IsLoopback()` 做二次校验；不输出任何 CORS 响应头（同源访问）。
- **写接口严格白名单与单锁串行**：仅开放 `POST /api/actions/rerun`、`POST /api/actions/controller-stop`、`POST /api/actions/controller-start` 三个路径；忽略一切请求体与查询参数，使用固定参数切片直接 `exec.CommandContext`（无 `sh -c` 拼接），进程组超时强杀（`Setpgid`）；任一动作运行中新的 `POST` 立即返回 `409 Conflict`；`rerun` 先写入与目标 bundle 同目录的隐藏临时文件，通过 JSON 与无密红线校验后原子 `os.Rename`，且无论成败结束后均强制执行 `kubectl scale ... --replicas=1` 恢复同步桥。
- **剧本 4 终态与整轮重跑诚实标注**：`ServiceBindingApproval` 一旦进入 `Revoked` 即受 Admission CEL 保护成为不可逆终态，因此不存在“单剧本任意重入”；重跑按钮如实执行整轮 `run.sh --cluster`（重建审批基线并顺序跑完 `act1 → act3 → act6 → act4`）。
- **网络暴露边界**：本服务自身不含内置用户认证，远程访问安全边界完全由宿主机 Tailscale tailnet（`tailscale serve` 反代至 `127.0.0.1:18087`，不开 Funnel、不开公网 Tunnel）承载；访客公网侧仅提供纯静态、零写接口的阶段 2 证据回放站。
- **继承阶段 1 密码学与运行时边界**：当前跨项 OBO 令牌仍为 demo 级对称 `HS256` 签名，**非对称 `Ed25519` 与 SPIRE/Vault 签发尚未实现（`not-yet`）**；`/internal/sync` 采用静态 demo Bearer Secret；`risk-check` 为确定性模拟打分；代码处于本地未 commit、未 push、未公网发布状态。
