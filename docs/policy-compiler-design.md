# Policy 编译层 POC 设计稿

- 日期：2026-12-25
- 来源：Ben 判断（Cedar 是编译目标不是源语言；层次编译期拍扁）→ AGY Orchestrator Carbon 讨论稿（`policy-compiler-agy-2026-12-25.md`，52KB 全文）→ Muse review
- 状态：已实施（2026-12-25，ADR-0007，make verify 11/11）

## 一句话

授权声明写在 `ToolGrant.spec.conditions`（不新增第十 CRD），controller 在 PathRun 首次 reconcile 锁 digest 时，把「平台基线 + Project 归属/风险 + ToolGrant 收紧条件」拍扁编译成纯 `forbid` 的扁平 Cedar，digest 钉入 Temporal 输入，Executor 本地微秒求值，编译产物+溯源+diagnostics 封存 Evidence。

## 核心设计（AGY 方案，Muse 认同）

1. **声明落点 ToolGrant.conditions**：environments / requireApproval / maxFilesChanged / forbidPaths / allowedPaths。ToolGrant 本就是 Subject×Tool×Target 授权对象，Agent 无写权限，语义与 RBAC 同层。GoldenPath（流程契约混杂）、ToolAdapter.config（能力注册错位）否决。
2. **编译时机 PathRun 首次 reconcile**：复用 ADR-0005 digest 锁定点；Executor 无 K8s token，编译产物（1–4KB）经 contract.Input 进 Temporal 历史，pinning 天然成立，在跑实例不受声明变更影响。ToolGrant 预编译调谐器留 Phase 2 补即时反馈。
3. **单调收紧靠代数兜底**：编译器语法上只生成 `forbid`、永不生成 `permit`，Cedar forbid 优先语义保证 `Allow(基线∪编译) ⊆ Allow(基线)`——编译器有 bug 也放松不了基线。这是全案最漂亮的一手。
4. **拍扁线**：归属/成员/风险编译期展开（effectiveRisk = max(Namespace, ResourceBinding, GoldenPath, ToolAdapter 四处 risk)；principal/resource 精确绑定消灭通配）；提案事实（proposalComplete/filesChanged/path/approved）留运行时 context。路径规则逐路径 `context.path` + Cedar `like`，不把匹配逻辑泄漏回 Go。
5. **实体模型走扁平路线**：空 EntityMap + 精确 scope + context 事实，Project 层次完全被编译吃掉；静态 EntityMap 快照留 Phase 2。
6. **Evidence 可离线复现**：compiledPolicy 全文 + 双 digest + policySources（声明 uid/generation）+ policyDecisions[]（含 evalDurationMicros）；单测回放验证。

## AGY 挖出的真问题（Muse 已核实）

- **forbid 短路陷阱**：`policy.go` Step 1 一见 forbid 命中就硬 Deny。收紧型 forbid（requireApproval/maxFiles）会被误判 Deny 而非 RequireApproval/RejectWithFeedback。解法：去掉短路、让反事实探测走完——硬禁令不依赖 approved/filesChanged，探测后依然 Deny，数学上严谨。
- **risk 只取 GoldenPath**：`temporal.go` Risk = path.Spec.Risk，低风险 Path 可绕过高风险 ResourceBinding/Project。effectiveRisk 取四处 max 堵漏。
- **多 ToolGrant 按名取第一条**：加了 conditions 后顺序依赖变隐蔽陷阱，建议多匹配 fail-closed（与 ToolAdapterAmbiguous 一致）。
- 5070 仓库副本落后于云端（无 ADR-0006），实施前先同步。

## 验收标准

- 改声明即变行为：patch maxFilesChanged 10→3，5 文件提案被 RejectWithFeedback、digest 变化、不碰 .cedar；forbidPaths 命中硬 Deny；requireApproval 翻转 Allow→RequireApproval。
- 五幕 + make verify 零回归；5 类负例（放松被拒/无效）+ 千次随机单调性性质测试。
- Benchmark：热路径目标 <100µs/op（设计目标，非实测；实施后报实测值）。

## 待 Ben 拍板（4 项，AGY 推荐在前）

1. 放松基线声明：**编译期硬拒绝**（fail-closed 留 Evidence）vs 钳制+告警。
2. Pinning vs 撤销：维持严格 pinning（止血走拒批/suspended）vs controller 转发审批信号前复核 grant 存活（建议顺手纳入 POC，不破 Executor 无 token 边界）。
3. 多 ToolGrant 匹配：**fail-closed 歧义拒绝** vs 条件取交集。
4. 基线演进：POC 保持 policy.cedar 嵌入不变、只编译收紧层，Phase 2 基线再声明化 vs 一步到位。

## 诚实边界（本期不做）

不新增 CRD、不拉外部 Git policyRef、不做 N 层组织树、不做运行时 EntityMap、不做在跑 PathRun 热更新、不把 RBAC 审批人组编译进 Cedar、扩展 Executor 二次求值留 Phase 2。

## 最小 POC 切法

4 切片：API/CRD schema → policycompiler 包 + cedarpolicy 升级（去短路、逐路径、缓存）→ controller/workflow/Evidence 闭环 → demo 脚本 + ADR-0007 + 诚实边界同步。文件级清单见 AGY 全文。
