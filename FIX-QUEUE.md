# env-kernel 修复队列（AGY 审计 2026-12-19 对照 ADR/锁定决策）

日期：2026-12-19。来源：`AGY-AUDIT-2026-12-19.md`（Orchestrator Carbon，只读审核）。
对照基线：`docs/adr/0001–0004` + `ALIGNMENT.md` 32 条锁定决策。
本文只排队列，不改代码；分工与批次等 Ben 拍板。

## 结论先行

- AGY 总体判定成立：**不通过直接对外发布标准，4 项阻断**。逐条对照后：真缺陷约一半、披露缺失约三成、挑战不变式 3 条（前两条成立）、不认同/降级少数。
- 阻断的本质不是架构错，而是**宣称跑在实现前面**：steps 未被解释、digest 未校验、llm.go 写死 SRE、域逻辑寄生内核。POC 阶段写死可接受，未披露不可接受——面试证据的价值恰恰在诚实边界。
- 两条挑战（ToolAdapter 注册契约缺失、digest 手填信任倒置）按我们自己的准入测试成立，建议进 core，属于架构增量而非修补，**需 Ben 拍板**（会动八资源锁定决策 17）。
- 建议第一批（P0，纯文档/脚本断言，半天内）：README 诚实边界 + 开篇重写、DEMO 诚实边界补全、宣称降级（any OpenAI-compatible → 限定表述）、up.sh 补 agent SA 断言。做完即可对外发布 M3+扩展，不必等 P1/P2。

## 总览表

| 批次 | 主题 | 项数 | 总工作量 | 发布阻断？ |
|---|---|---|---|---|
| P0 | 披露与宣称对齐 | 6 | S×6 | 是（做完解除） |
| P1 | 阻断修复（域泄漏/llm/admission） | 6 | M×4 + S×2 | 否（但面试深挖会穿） |
| P2 | 架构增量（需 Ben 拍板） | 3 | L×2 + M×1 | 否 |
| P3 | 机械化（CI/AGENTS.md/schema） | 5 | M×3 + S×2 | 否 |

工作量标尺：S = 半天内，M = 1–2 天，L = 3 天以上或需设计轮次。

## 逐条分类台账

分类：**真缺陷**（实现与锁定决策/宣称矛盾）｜**披露缺失**（已知未做，文档没说）｜**挑战不变式**（需 Ben 拍板）｜**不认同/降级**（说明理由）。

### 审计 §1 说人话（README/DEMO）

| # | 发现 | 分类 | 依据 |
|---|---|---|---|
| 1.1 | README 开篇重复、不知是 K8s Operator+Temporal+Cedar 的 Go 项目 | 真缺陷（文档） | 决策 24 公开标准；AGY 建议文可用 |
| 1.2 | Quickstart 顺序跳步、Scene 5 无上下文 | 真缺陷（文档） | 同上 |
| 1.3 | 个人排障日志混入 Quickstart（5070/冷启动失败） | 真缺陷（文档） | 数字保留、叙事移走；诚实数字本身是对的 |
| 1.4 | 8 CRD 列两遍 + 内部黑话 | 真缺陷（文档） | 合并一表 |
| 1.5 | Milestones 日期流水账、README 无诚实边界 | 披露缺失 | 核心问题，P0 |
| 1.6 | DEMO 一句话论点三句堆术语、箭头长句 | 真缺陷（文档） | AGY 建议文可用 |
| 1.7 | DEMO 实验笔记细节、扩展例子位置跳步 | 真缺陷（文档） | 同 1.3 |
| 1.8 | 未说明五幕脚本全自动驱动 | 披露缺失 | 一句话的事，误解成本高 |

### 审计 §2 宣称 vs 证据

| # | 发现 | 分类 | 依据 |
|---|---|---|---|
| 2.1 | GoldenPath steps 未被引擎解释、pinned digest 未校验、demo 占位符 | 真缺陷 + 披露缺失 | 决策 11（声明式 DSL 由 Temporal 解释）、29（digest 钉住）均未实现到宣称程度；steps 解释器是 P1/P2，披露是 P0 |
| 2.2 | llm.go 无 API Key 鉴权 + 硬编码 SRE 校验，dataset 切真模型必失败 | 真缺陷 | 决策 22 本体可替换；宣称「any OpenAI-compatible」不成立 |
| 2.3 | Quickstart「only Docker and bash」实际需 curl/wget 且复用宿主未钉版二进制 | 真缺陷（宣称+脚本） | 改宣称或改脚本，二选一，P0 改宣称、P1 改脚本 |
| 2.4 | up.sh 未验证 agent SA 不能审批（只查 controller SA） | 真缺陷 | 决策 10/14；RBAC 本身没授错，缺运行时断言 |
| 2.5 | Admission 只查非空、digest 非空漏查、只拦 CREATE、只绑 payment 项目、无演示用例 | 真缺陷 | 决策 20（终态不可变）、25（admission 引用检查）；引用存在性部分见挑战 3 |
| 2.6a | Trigger/ToolGrant 空壳未披露 | 披露缺失 | 决策 17 资源在、逻辑未做；已知 |
| 2.6b | 补偿/不确定升级未实现未披露 | 披露缺失 | 决策 15；Verify 失败直接 Failed |
| 2.6c | dedupeKey/单活跃 PathRun 未实现未披露 | 披露缺失 | 决策 19 |
| 2.6d | 自审批拦截未实现、demo 以 cluster-admin 写 decidedBy | 真缺陷 + 披露缺失 | 决策 14 分离职责；机械化落法见 §5.2-6 |
| 2.6e | DEMO 称 Postgres emptyDir，实际无 volume 写容器层 | 真缺陷（文档事实错误） | P0 改对 |
| 2.6f | dataset run.sh 写死节点容器名正则 | 真缺陷（小） | P1 |
| 2.6g | make images 未转发代理 BUILD_ARGS | 真缺陷（小） | P1 |
| 2.6h | rbac.yaml 残留 M1 payment-prod controller SA/Role | 真缺陷（清理） | 权限面残留，P1 删 |

### 审计 §3 命名与域泄漏

| # | 发现 | 分类 | 依据 |
|---|---|---|---|
| 3.1.1 | CRD 打印列写死 Ready 与 status 脱节；shortNames 机械截取 | 真缺陷（打印列）/ 降级（shortNames） | 打印列随 P3 schema 一起修；shortNames 改名收益低、破坏肌肉记忆，可保留或删，不单独立项 |
| 3.1.2 | PathRun phase 枚举三处不一致（DESIGN/API/Workflow Denied） | 真缺陷 | 统一到 API 为准，DESIGN 标注 superseded 或同步 |
| 3.1.3 | Approval 结构、Namespace 标签、AllowWithApproval、location/uri 设计稿与代码漂移 | 披露缺失（DESIGN 是 v0.2 草稿） | 修法是给 DESIGN 加状态头（历史草稿，代码为准），不是改代码追草稿 |
| 3.1.4 | worker 术语与 Glossary Avoid 冲突 | 部分认同 | 基础设施层 Temporal worker 合法；用户叙述统一 Executor。文档级，P0 顺手 |
| 3.1.5 | sample AgentDefinition 残留 M2 宿主机模型配置 | 真缺陷（小） | 集群内不可达靠 inputs 覆盖，P1 清 |
| 3.2 阻断×3 | GitRollback Activity 名、llm.go 硬编码、activities.go 寄生 SRE 工具 | 真缺陷 | 决策 9（具体工具在内核外）、21；P1 主战场 |
| 3.2 重要×3 | cedarpolicy 默认回退 payment 主体（非 fail-closed）、controller 默认 GitRepository/repoPath、workflow types Scenario/RepoPath/Commit | 真缺陷 | 默认回退是安全问题，优先；其余随 P1 契约清理 |
| 3.2 建议 | Evidence 文案写死 Git commit 语义 | 真缺陷（小） | 随 P1 |
| 3.2 GitRef | 建议改名 SourceRef 防 OCI | **不认同（暂缓）** | 决策 5 Git=定义真相已锁定；为假想的 OCI 源提前改 API 名是过度抽象，v1alpha1 本就允许破坏性变更，真需要时再改 |
| 3.2 测试夹具 | payment/Dataset 出现在测试 | 认同 AGY 判定 | 非泄漏，不处理 |

### 审计 §4 代码可读性

| # | 发现 | 分类 | 依据 |
|---|---|---|---|
| 4.1 | reconcileTemporal 210 行单体、静默吞错、Sleep 阻塞 | 真缺陷 | 重构项，P1 后段；吞错与 Sleep 是正确性隐患不只是可读性 |
| 4.2 | 两套 Gate 实现 + 三套状态推进、ValidatePathRunUpdate 未被调用 | 真缺陷 | 决策 12 Gate 单一语义；删 internal/gate 重复规则 |
| 4.3 | Cedar 规则在 Go switch 重写一遍、丢弃 diag、每次重编译 | 真缺陷 | .cedar 非单一事实源，改阈值静默出错；P1 |
| 4.4 | workflow goto/手写 itoa/feedback 混拼 | 真缺陷（小） | 随 4.2/steps 解释器一起动，不单独排 |
| 4.5 | llm.go 网络错误伪装成提案不完整；envkernel-demo 遗留入口无说明 | 真缺陷 | 前者把基础设施故障送进修正循环，语义错误；后者补注释或移出构建 |

### 审计 §5 机械化机会

| # | 发现 | 分类 | 依据 |
|---|---|---|---|
| 5.1.1 | 扩展 import internal/workflow、独立建仓无法编译 | 真缺陷（阻断级） | 决策 9 单向依赖；提取 pkg/contract 是 P1 前置 |
| 5.1.2 | 内核零域泄漏 CI 检查 + cedarpolicy 缺参报错 | 真缺陷→机械化 | P3，依赖 P1 先清干净 |
| 5.1.3 | 契约枚举强类型化 + golangci-lint exhaustive | 认同，低优先 | P3 可选 |
| 5.2.4 | CRD 强 schema + controller-gen + 漂移检查 | 披露缺失→机械化 | 已知硬化项，P3 |
| 5.2.5 | Admission 全 Project + digest 非空 + UPDATE 不可变 | 真缺陷 | 同 2.5，P1（CEL 可达部分） |
| 5.2.6 | 自审批/Approval 不可篡改 admission | 真缺陷→机械化 | 同 2.6d，P1/P3 之间；需先区分提案/审批账号 |
| 5.2.7 | RBAC/token 静态门禁 + up.sh 断言补全 | 真缺陷→机械化 | P0 先补 up.sh 断言，CI 静态校验 P3 |
| 5.3.8 | GitHub Actions CI + AGENTS.md | 披露缺失→机械化 | 约束倒金字塔审计同结论，P3 |
| 5.4 | 软建议四条（进核测试/说人话/术语避讳/失败哲学） | 认同 | 写进 AGENTS.md 软层，不机械化 |

### 挑战不变式

| # | 挑战 | 分类 | 判断 |
|---|---|---|---|
| C1 | 八资源缺 ToolAdapter 注册契约，toolTaskQueue 塞 PathRun.inputs 交出路由控制权 | **挑战不变式，成立** | 决策 21 要求工具已注册，但注册表不存在；按准入测试安全边界会塌。需 Ben 拍板：新增第 9 资源 ToolAdapter，或收口进 ToolGrant/GoldenPath 平台受控字段 |
| C2 | pinned digest 提交者手填是信任倒置，应控制面准入/启动时自动解析锁定 | **挑战不变式，成立** | 决策 29「钉住」对、责任方错。需 Ben 拍板；与 C1 同属 P2 |
| C3 | Admission 引用检查与纯 CEL 张力，真做 SAR 必然引入 Webhook | **挑战不变式，预警成立** | 决策 25 的 admission 引用检查需划界：CEL 做结构/不可变，引用存在性+SAR 或归 controller 启动前校验、或引入 Webhook。需 Ben 拍板方向，短期建议前者并改文档表述 |

## 修复队列

### P0 披露与宣称对齐（发布前置，全部 S）

**P0-1 README 诚实边界 + 开篇重写**
- 问题：开篇重复、顺序跳步、无诚实边界，陌生架构师 5 分钟建不起心智（1.1/1.2/1.4/1.5）。
- 修法：采用 AGY 建议开篇（微调）；五幕证明什么提到 Quickstart 下；8 CRD 合并一表；Milestones 改「Current scope & honest boundaries」两列清单（已实证 / 未实现：steps 未解释、digest 未校验、Trigger/ToolGrant 空壳、补偿/dedupe/自审批未实现、Temporal 单副本、macOS/arm64 未测）。
- 工作量 S｜分工 AGY 起草、小马核事实｜依赖 无｜验收：README 前 10 行说清实体；诚实边界逐项与本台账披露缺失对应；无 5070 等私有代号（冷启动数字保留、叙事中性化，含 1.3）。

**P0-2 DEMO.md 诚实边界补全 + 说人话**
- 问题：诚实边界遗漏六项、Postgres emptyDir 事实错误、五幕自动驱动未说明（1.6/1.7/1.8/2.6a–e）。
- 修法：补 Trigger/ToolGrant 空壳、补偿、dedupe、自审批未实现；emptyDir 改「无 volume，Pod 重启即丢」；五幕标题下加自动驱动说明；论点句换 AGY 建议文；扩展例子移五幕后。
- 工作量 S｜分工 AGY 起草、小马核事实｜依赖 P0-1 口径一致｜验收：DEMO 与 README 诚实边界同集；事实错误清零。

**P0-3 宣称降级三处**
- 问题：「any OpenAI-compatible endpoint」、dataset「same provider switch」、「only Docker and bash / pinned binaries」与代码不符（2.2/2.3）。
- 修法：改为限定表述（无鉴权端点、dataset 真模型待 P1、需 Docker+bash+curl/wget、优先复用宿主二进制或钉版下载——按现状如实写）。
- 工作量 S｜分工 小马｜依赖 无（P1 修好后再升回宣称）｜验收：grep 全仓宣称句与代码事实一致。

**P0-4 up.sh 权限断言补全**
- 问题：宣称验证 agent SA 不能审批，实际只查 controller SA（2.4/5.2.7 前半）。
- 修法：up.sh 加 sre-agent SA `update approvals=no`、`get secrets=no` 断言（失败退出）；dataset run.sh can-i 改断言；加一条 malformed PathRun 被 admission 拒收断言。
- 工作量 S｜分工 小马｜依赖 无｜验收：5070 跑 up.sh 全断言 PASS；故意改 RBAC 能让断言红。

**P0-5 DESIGN.md 状态头 + 术语统一**
- 问题：设计稿与代码漂移被当缺陷读（3.1.2/3.1.3/3.1.4）。
- 修法：DESIGN.md 头部标注「v0.2 历史草稿，phase/标签/字段以 api/v1alpha1 代码为准」；README/DEMO 用户叙述 worker→Executor（Temporal worker 进程可括注）。
- 工作量 S｜分工 小马｜依赖 无｜验收：漂移项不再构成宣称矛盾。

**P0-6 审计报告与本队列入仓说明**
- 问题：AGY-AUDIT/FIX-QUEUE 是否随仓公开需定。
- 修法：建议公开（诚实边界的一部分，面试加分）；Ben 不点头则移出发布快照。
- 工作量 S｜分工 Ben 拍板｜依赖 无｜验收：发布清单明确含/不含。

### P1 阻断修复（面试深挖防线）

**P1-1 提取 pkg/contract，扩展独立 go.mod**
- 问题：扩展 import internal/workflow，独立建仓无法编译（5.1.1）。
- 修法：Input/Proposal/ApplyResult/Activity 名常量提至公开包 `pkg/contract`；examples/env-kernel-dataset 独立 go.mod 只依赖 pkg/contract。
- 工作量 M｜分工 小马（契约设计）｜依赖 无，P1-2/3 前置｜验收：扩展在独立目录 `go build` 通过；内核不 import examples。

**P1-2 内核去域化：SRE 工具移出 internal/workflow**
- 问题：GitRollback/payment.yaml/timeout_ms 硬编码寄生内核（3.2 阻断×3、2.2 后半）。
- 修法：SRE mock/Git 工具/校验移至 `examples/` 或 `internal/` 外的 slice 包，与 dataset 扩展同形态注册；workflow 只调度通用 Activity 名（Apply/Verify）；types 去 Scenario/RepoPath/Commit 改通用参数与 Revision；Evidence 文案去 Git 语义；controller 去 GitRepository 默认与 repoPath 耦合。
- 工作量 M（偏大）｜分工 共同（小马定契约、AGY 搬代码）｜依赖 P1-1｜验收：`grep -ri payment api/ internal/ --include=*.go` 非测试零命中；五幕+dataset 全 PASS。

**P1-3 llm.go 通用化**
- 问题：无 API Key、硬编码 SRE prompt/校验、网络错误伪装提案不完整（2.2/4.5）。
- 修法：Authorization header（key 经 env/Secret 注入、Agent 不可见）；prompt/validator 由 GoldenPath/context bundle 注入；传输错误返回 error 走 Activity 重试，只有解析/校验失败进修正循环。
- 工作量 M｜分工 小马｜依赖 P1-2（validator 外移）｜验收：带 key 端点可跑 scene 5；dataset 切 fake-model/真模型同路径；断网时 PathRun 报错而非 Gate 退回。

**P1-4 Admission CEL 可达部分补全**
- 问题：只拦 CREATE、只绑 payment、digest 非空漏查（2.5/5.2.5）。
- 修法：namespaceSelector 改 Exists 覆盖全 Project；CREATE 补 digest 非空；新增 UPDATE 规则（除 suspended 外 spec 不变、终态禁改 spec）。
- 工作量 S｜分工 小马｜依赖 无（C3 划界后引用检查不在此项）｜验收：analytics-prod 同样受约束；改 spec 被拒；demo 含拒收用例（P0-4 断言扩展）。

**P1-5 cedarpolicy fail-closed + 单一事实源**
- 问题：缺参默认回退 payment 主体；Go switch 重写 Cedar 规则（3.2 重要、4.3）。
- 修法：Principal/Resource/ResourceKind 缺失直接报错；PolicySet 预编译；四态决策由分步 Cedar 求值+diag 推导，删 Go 重写。
- 工作量 M｜分工 小马｜依赖 无｜验收：缺参单测报错；改 .cedar 阈值行为随之变（有单测证明）；diag reasons 进 Evidence。

**P1-6 清理包**
- 问题：rbac M1 残留、sample 残留模型配置、run.sh 节点名写死、make images 代理、envkernel-demo 无说明（2.6f/g/h、3.1.5、4.5 后半）。
- 修法：逐项删/改/补注释。
- 工作量 S｜分工 AGY｜依赖 无｜验收：grep 残留清零；make images 与 make demo 代理行为一致。

**P1-7 controller/workflow 可读性重构**
- 问题：reconcileTemporal 单体吞错 Sleep、两套 Gate、三套状态推进（4.1/4.2/4.4）。
- 修法：按 AGY 拆四方法、RequeueAfter 替 Sleep、删 internal/gate 统一 cedarpolicy、ExecutionDriver 接口消双轨、goto/itoa 清理。
- 工作量 M｜分工 AGY 重构、小马审 diff+跑五幕｜依赖 P1-5（Gate 统一后）｜验收：go test/vet 过；五幕 PASS；无静默吞错（err 显式处理）。

### P2 架构增量（需 Ben 拍板，动锁定决策）

**P2-1 ToolAdapter 注册契约（挑战 C1）**
- 问题：工具注册表不存在，执行路由由发起方经 inputs 指定，安全边界塌。
- 修法选项：A 新增第 9 资源 `ToolAdapter`（Provider/平台管理，声明 schema/风险/幂等/队列绑定，ToolGrant 引用它）；B 不加资源，队列绑定收口进 GoldenPath 平台受控字段 + admission 禁 inputs 指定队列。建议 A——决策 21 本就要求注册契约，A 是补实现不是改方向，但动决策 17 八资源，需 ADR-0005。
- 工作量 L｜分工 共同（小马设计、AGY 实现扩展侧）｜依赖 P1-1/2｜验收：inputs 指定队列被拒；dataset 扩展经注册契约路由；ADR-0005 记录。

**P2-2 digest 控制面锁定（挑战 C2）+ steps 解释**
- 问题：digest 手填信任倒置且未校验；GoldenPath steps 未被引擎解释（2.1）。
- 修法：PathRun 准入/启动时控制面从 GoldenPath 定义与基线策略解析 digest 写入 status/evidence 并校验，spec.pinned 改可选或移除；workflow 按 steps 声明解释执行（六种 step 类型，决策 11），写死流程退役。
- 工作量 L｜分工 小马｜依赖 P2-1（tool step 引用注册契约）、C3 划界｜验收：占位符 digest 不再出现；改 GoldenPath steps 行为随之变；运行中改定义不影响在跑 PathRun（有演示用例）。

**P2-3 Admission 引用检查划界（挑战 C3）**
- 问题：引用存在性+SAR 超出 CEL 能力，文档归给 Admission 不实。
- 修法选项：A 短期归 controller 启动前校验（引用不存在/无权则 PathRun Failed+Evidence），文档改表述；B 引入 ValidatingAdmissionWebhook。建议 A，Webhook 等真有外部用户再说。
- 工作量 M（A）｜分工 小马｜依赖 Ben 拍板方向｜验收：引用不存在的 PathRun 被明确拒绝且有 Evidence；文档与实现一致。

### P3 机械化（约束倒金字塔落地）

**P3-1 GitHub Actions CI 快检**
- 问题：无任何自动化回归防线（5.3.8）。
- 修法：gofmt/vet/test -race、shellcheck、gitleaks、内核边界 grep 检查（5.1.2）、RBAC/token 静态校验（5.2.7 后半）。
- 工作量 M｜分工 小马｜依赖 P1-2（边界清干净后检查才绿）｜验收：PR 触发全绿；故意引入 payment 字面量能红。

**P3-2 AGENTS.md 软层**
- 问题：无协作契约文件。
- 修法：一页，只写不可违背边界、必跑门禁、改能力同步诚实边界；5.4 四条软建议入内；机械化规则不写（写了说明没下沉）。
- 工作量 S｜分工 共同｜依赖 P3-1（门禁命令定版）｜验收：新 Agent 读完能正确跑门禁。

**P3-3 CRD 强 schema + controller-gen**
- 问题：8 CRD preserve-unknown-fields、打印列脱节、DeepCopy JSON 往返（5.2.4/3.1.1）。
- 修法：kubebuilder markers（validation+printcolumn Phase/Step/WorkflowID）、controller-gen 生成 CRD/DeepCopy、CI 漂移检查。
- 工作量 M｜分工 小马｜依赖 P2-1（若加第 9 资源一起生成）｜验收：非法字段 admission 拒；kubectl get 列有值；生成无 diff。

**P3-4 自审批 admission 机械化**
- 问题：分离职责只靠约定（2.6d/5.2.6）。
- 修法：approvals UPDATE 策略：Pending 才可决策、decidedBy 必须等于 request 用户、不得等于 requestedBy；demo 改用区分账号。
- 工作量 S–M｜分工 小马｜依赖 demo 账号拆分｜验收：自审批被拒有演示用例。

**P3-5 慢检 workflow（可选）**
- 问题：Quickstart 失真无人发现。
- 修法：手动/每日触发 make demo + dataset run.sh。
- 工作量 S｜分工 小马｜依赖 P3-1｜验收：手动触发全 PASS。

#### P3 完成记录（2026-12-22）

批次 A（P3-3 / P3-4）已由小马独立验收通过（21 项断言全过）；批次 B（P3-1 / P3-2 / P3-5 + 诚实边界同步 + marker 去重）已在本地实现并完成自查。历史队列正文保持不变。

| 项 | 状态 | 证据命令 / 结果 | 诚实标注 |
|---|---|---|---|
| P3-1 CI 快检 | 已入仓（本地通过，**GitHub 尚未实跑**） | `./scripts/ci/check-domain-words.sh`（PASS，14 个文件）、`./scripts/ci/check-import-boundary.sh`（PASS）、`python3 scripts/ci/check-rbac-static.py`（PASS，`workers=5, controllers=1, agentRoles=3, approverBindings=3`）、`python3 scripts/ci/check-crd-schema.py`（PASS，9 CRD）；三脚本故意违规测试均红灯（exit 1）并字节级还原；`.tools/shellcheck` v0.10.0 零告警；`.tools/actionlint` v1.7.7 与 PyYAML（处理 `on:`→`True`）校验 `.github/workflows/ci.yaml` 通过 | `.github/workflows/ci.yaml` 尚未在 GitHub Actions 实跑（push 后需验证）；`check-domain-words.sh` 不扫 `cmd/`（demo 接线）；`gitleaks` 未在本批接入 |
| P3-2 `AGENTS.md` 软层 | 完成 | [AGENTS.md](AGENTS.md)（60 行），覆盖进核测试、诚实数字、边界同步、Executor 术语、失败哲学与必跑门禁，不重复机械化规则 | 不变式指向 `ALIGNMENT.md` 与 `docs/adr/` |
| P3-3 CRD 强 schema + DeepCopy + 漂移检查 | 完成（批次 A 已验收；批次 B 完成 marker 去重） | `python3 scripts/ci/check-crd-schema.py` PASS；`api/v1alpha1/types.go`（18 处 `+kubebuilder:object:root=true`）与 `groupversion_info.go` 重复 marker 已去重，`zz_generated_deepcopy.go` 未重新生成 | DeepCopy 路线：`controller-gen v0.23.0`（无 `encoding/json`）；未知字段在 strict 客户端（`kubectl` 默认）被拒、非 strict 客户端（`--validate=false`）静默修剪；未写 `additionalProperties: false`（与 structural schema `properties` 互斥）；`GitRef.digest` 保持可选（ADR-0005） |
| P3-4 自审批 Admission CEL | 完成（批次 A 已验收） | `config/admission/approval-policy.yaml` + `make verify` 中五幕脚本三条负例（`decidedBy != user`、同账号自审批、空 `decidedBy`）全拒且正常审批通过 | 本地 demo 用 cluster-admin impersonation（`--as=demo-human` / `demo-data-owner` / `demo-sre-lead`）模拟审批人登录；真实部署须由审批人本人认证 |
| P3-5 慢检 workflow | 已入仓（**GitHub 尚未实跑**） | `.github/workflows/demo.yaml`（仅 `workflow_dispatch`，`timeout-minutes: 60`，执行 `make demo` + `./examples/env-kernel-dataset/run.sh`）；本地 `.tools/actionlint` v1.7.7 与 PyYAML 校验通过；本地等价验证 `make verify` 9/9 PASS（3m59s） | 尚未在 GitHub Actions 实跑，依赖 runner 上的 Docker |

## 建议的第一批

**P0 全部（6 项 S，约半天到一天）**：做完即可经输出端发布 M3+dataset 扩展，README/DEMO 宣称与事实对齐，诚实边界完整。P1 随后按 P1-1→2→3 主线推进（域泄漏是面试深挖最容易穿的一条），P2 三项等 Ben 拍板（尤其 C1 是否加第 9 资源），P3 在 P1 清干净后落地。

## 需 Ben 拍板清单

1. C1：新增 ToolAdapter 第 9 资源（建议）还是收口进 GoldenPath？
2. C2：digest 改控制面锁定（建议）——spec.pinned 移除还是保留可选？
3. C3：引用检查归 controller（建议短期）还是上 Webhook？
4. P0-6：审计报告与本队列是否随仓公开？
5. 分工：AGY 承担 P0 起草+P1-6+P1-7 重构，小马守契约与验收——是否按此？


## 批次状态追加记录（2026-12-24）

历史队列正文与 P3 完成记录保持原样不改，本节仅追加 2026-12-24 批次（脚本与 CI 卫生 + `ToolGrant` 控制面强制校验）的实测状态：

| 项 | 状态 | 实测证据命令 / 结果 | 诚实标注 |
|---|---|---|---|
| 脚本可执行位与 fresh-clone 模拟（Batch A-1 / A-3） | 完成 | `chmod 755 scripts/*.sh scripts/ci/*.sh examples/*/run.sh`，10 个脚本全部通过 `test -x`；复制到 `/tmp/env-kernel-freshclone`（排除 `.git`、`.tools`、`bin`）后 `chmod 644` 模拟快照剥离执行位，`make demo` 在入口即以 `make: ./scripts/up.sh: Permission denied`（exit 2）失败，恢复 `chmod +x` 后 10 个脚本全部通过 `test -x` 与 `bash -n` | 未在副本中执行完整 `make demo`（按任务书要求） |
| `.github/workflows/ci.yaml` 增量（Batch A-2，补 P3-1 `gitleaks` + exec-bit 防回归） | 本地校验通过（**新增步骤尚未在 GitHub Actions 实跑**） | 更新头部注释记录 2026-12-22 GitHub Actions 实跑结果（`ci` 全绿、`demo` 五幕 5m51s 通过）；新增 `Check script executable bits`（`test -x`）与 `Run gitleaks`（`gitleaks/gitleaks-action@v2`，保持 `permissions: contents: read`）；本地 `.tools/actionlint`（带 `.tools/shellcheck`）与 PyYAML 解析均通过 | 因 GitHub App 缺少 `workflows` 权限，`.github/workflows/ci.yaml` 变更需由 Ben 手工粘贴，新增两步**尚未在 GitHub Actions 实跑** |
| `ToolGrant` 控制面强制校验（Batch B，收敛 2.6a 半幅） | 完成（controller 强制 + 单测验证） | 按 `docs/toolgrant-enforcement-design-2026-12-24.md` 规则 1–7 在 `internal/controller/resolve.go` 的 `resolveRefs`（`ToolAdapter` 解析之后、digest 锁定与 workflow 启动之前）强制校验同 Project `ToolGrant`，拒绝时返回 `refLookupError`（`step=ToolGrantCheck`，`ToolGrantMissing` / `ToolGrantExpired` / `ToolGrantScopeMismatch`）并写入 `EvidenceBundle`；匹配授权名经 `contract.Input.ToolGrant` 流入 `PathRunWorkflow` 历史与 `WriteEvidence` 封存 JSON。快检门禁全过：`gofmt -l api cmd internal pkg examples` 为空；`go vet ./... && go test -race -count=1 ./...` 根模块 5 包 49 个顶层测试（含子测试 74 项）全 PASS、`examples/env-kernel-dataset` 2 项全 PASS、`examples/env-kernel-gate-prometheus` 4 项全 PASS；`check-domain-words.sh`（14 文件）、`check-import-boundary.sh`、`check-rbac-static.py`、`check-crd-schema.py`（9 CRD）、`.tools/shellcheck` v0.10.0（10 脚本）全部 PASS | 本批次按任务书要求**未跑**依赖集群的 `make verify` / `make demo`（由验收方单独执行，单测已加载三套现有项目清单核对 `ToolGrant` 解析无回归）；`Trigger` 仍为空壳 CRD，Credential Broker、`ToolGrant.status.active` 调谐与 `GoldenPath.spec.steps` 解释器尚未实现 |
| Credential Broker 契约+扩展点（ADR-0006）与 LLM 修正环 `go test` e2e（2026-12-24 独立副本批） | 完成（契约+扩展点+单测+demo fake 扩展；**未跑集群 `make verify`**） | 新增 `docs/adr/0006-credential-broker-contract-and-extension-point.md`、`pkg/contract/broker.go`、`examples/env-kernel-broker-fake/`（独立 `go.mod`，仅依赖 `pkg/contract`），扩展 `ToolAdapter.spec.credential` 与 `config/crd/tooladapters.yaml` 并重新生成 `zz_generated_deepcopy.go`；controller 在 `ToolGrantCheck` 后校验 `CredentialRequirement` 并剥离提交者覆写键；workflow 与 `BrokeredToolAdapter` 强制执行 fail-closed（未注册/拒绝/过期/超 15m 上限均停在 `CredentialBroker` 并封存不含凭据值的 Evidence）；`cmd/fake-model` 新增 `fake-sre-correction-1` 跑通 `PathRunWorkflow` 修正环 e2e；详情与实测计数见 [`BROKER-BATCH-LOG.md`](BROKER-BATCH-LOG.md) | 内核不做生产凭据签发（Vault/SPIRE/STS 属内核外扩展）；`examples/env-kernel-broker-fake/` 仅签发合成 demo token；因宿主机已有并行批 `k3d-env-kernel-server-0` 集群在运行，本批未跑集群版 `make verify` / `make demo` |

## 批次状态追加记录（2026-12-25）

| 项 | 状态 | 实测证据命令 / 结果 | 诚实标注 |
|---|---|---|---|
| Policy 编译层 POC（ADR-0007，4 切片） | 完成（已实证：单测 + 性质测试 + Benchmark + `make verify` 11/11 + 4 幕实跑 + CI 20/20） | 新增 `internal/policycompiler/`、`internal/cedarpolicy/cache.go`、`pkg/contract/policy.go`、`scripts/demo-policy-compiler.sh`、`docs/adr/0007-policy-compilation-layer.md`；扩展 `ToolGrant.spec.conditions` 与 `PinnedDefinitions` 并同步 `config/crd/{toolgrants,pathruns}.yaml` 与 `zz_generated_deepcopy.go`；去 `forbid` 短路、逐路径 `context.path` 求值、`effectiveRisk` 四源取 max、多 `ToolGrant` 歧义 `ToolGrantAmbiguous`、审批转发前 `ToolGrant` 存活复核 `ToolGrantRevoked`；`make verify` **11/11 PASS**；`./scripts/demo-policy-compiler.sh` **4/4 acts PASS**；`./scripts/ci/run.sh` **20/20 PASS**；`TestMonotonicityProperty1000` PASS（`seed=20261225`, 1000 trials, 0 relaxations）；Benchmark（Linux amd64, Go 1.27.5, Intel Core Ultra 7 265K）：缓存热路径求值 `1.5–2.7 µs/op`（1 规则×1 路径）、`34.6–70 µs/op`（50 规则×10 路径）、`106–211 µs/op`（200 规则×10 路径）；编译+AST 校验 `52–410 µs/op`（`forbidPaths=0..64`） | 本副本无 `.git`（未执行 git commit/push，`check-secrets.sh` 因此仅扫描 0 commit）；不新增第 10 CRD、不做外部 Git `policyRef` 拉取、不做 N 层组织树、不做运行时 `EntityMap`、不做 `ToolGrant.status.active` 调谐、不对在跑 `PathRun` 热更新、审批人 RBAC 仍归 K8s RBAC+CEL、不做扩展 Executor 二次求值 |
