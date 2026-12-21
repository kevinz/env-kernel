# Agent 本体趋同，差异化在环境供给：一个以环境为中心的 Agentic Platform Kernel

> Ben，前蚂蚁平台工程 / AI Infra 架构师。本文记录我 2026 年 12 月做的一个 POC：Agentic Platform Kernel。它不是一个 Agent 框架，也不是又一个聊天机器人壳子。它试图回答一个更靠下的问题：如果 Agent 本体正在趋同，平台工程师真正应该供给的，到底是什么？

## 一、先说判断：本体趋同，环境分化

这两年看 Agent 产品，我有一个越来越确定的判断：Agent 本体在趋同。

所谓本体，就是那个循环：读上下文、调模型、选工具、看结果、再调模型。ReAct 也好，plan-and-execute 也好，各种 harness 的花样也好，拆到最后都是一个概率性的推理循环，外加工具调用的胶水。模型厂商在收敛它，开源框架在收敛它，连模型本身的工具调用协议都在收敛。这一层当然还有工程含量，上下文工程、压缩、重试、子 Agent 编排都不 trivial；但它的差异化半衰期很短。今天你精心调的 prompt 结构，明天换一个模型可能就要重调；今天你自研的循环，明天框架一个版本就补齐了。

真正拉开差距的，是 Agent 生活在什么环境里。

打个不完全准确的比方。容器本体也趋同了：就是一个进程加 namespace 加 cgroup。但 Kubernetes 的价值不在“跑一个容器”，而在它供给的环境：Namespace 是所有权边界，资源有 spec 和 status，权限有 RBAC，变更有 admission，状态可查询、可审计、可收敛。没人会因为“我的容器运行时写得好”就说自己有平台；平台是那一整套让工作负载能被拥有、被约束、被观测、被恢复的供给。

Agent 也一样。把一个 Agent 丢到一台空白机器上，给它宽泛的凭证和一段 prompt，这不叫平台，这叫把风险外包给概率。企业里真正难的问题从来不是“模型能不能想出下一步”，而是：

- 这个 Agent 代表谁，在哪个系统、哪个环境里行动？
- 它能碰哪些资源，哪些资源只是引用、哪些是它真正拥有的？
- 它提出的操作，风险由谁判定？模型能不能自己把风险说低？
- 高风险动作谁批准，批准的是哪一份具体的提案？
- 进程崩了、机器重启了，执行到一半的工作怎么办，会不会重复执行、重复提交？
- 事后审计时，能不能还原：谁在什么上下文下、依据什么定义版本、经过什么门禁、执行了什么、验证结果如何？

这些问题，模型再强也不会替你回答。它们是环境供给的问题，是平台工程的老本行：资源模型、所有权、权限边界、门禁、持久执行、证据。

所以这个 POC 的出发点只有一句话：**Agent 不应该被给一台空白机器、宽泛凭证和一段 prompt；它应该住在一个由平台供给的环境里。**平台供给所有权、上下文、触发器、Golden Path、权限边界、确定性 Gate、持久执行和证据。Agent 本体保持薄、可替换；差异化在环境供给层。

我把这个环境内核叫 Agentic Platform Kernel，API group 是 `envkernel.io/v1alpha1`。它刻意只包含六件事：Project / 所有权资源模型，Golden Path 与 PathRun 契约，身份与授权边界，确定性 Gate，持久执行，Evidence。Agent 本体、具体工具、UI、模型网关、知识库、完整的观测平台，全部在内核之外。这个“只包含”很重要。平台工程最容易犯的错误，就是把什么都塞进平台，最后平台变成一个谁都不敢动的大泥球。内核的价值恰恰来自于它拒绝承载的东西。

第一位住民，我选了 SRE Agent；第一条垂直切片，选了生产配置回滚。原因很实际：配置回滚的动作面窄、结果可验证、失败可补偿，又恰好是高风险动作——它天然需要提案、门禁、审批、执行、验证、证据这一整条链。切片窄，但链路完整。平台判断如果不能在一个窄切片上闭环，写再多架构图也是空的。

下面我按设计顺序讲：先是 Project 与所有权模型，再是授权三分，然后是 Hybrid Golden Path 与 Gate，接着是 Temporal 持久执行与 truth split，最后是 Evidence、五幕演示的实证，以及我必须诚实交代的边界。

## 二、Project：应用系统 × 环境，而不是团队、不是租户

环境供给的第一件事，是给 Agent 一个“住址”。这个住址我叫 Project。

定义只有一句：**Project = 一个应用系统 × 一个环境**，由一个 Kubernetes Namespace 实现。例如 `payment-prod`：payment 是应用系统，prod 是环境。它拥有属于这个系统—环境对的 DevOps 资源、基础设施资源、Agent 资源和上下文资源。

为什么是“应用系统 × 环境”，而不是团队？因为所有权和风险都是按这个粒度成立的。同一个支付系统，prod 和 staging 的风险等级、审批要求、可用工具完全不同；把它们放进同一个容器，权限边界就只能取最宽或最严，前者危险，后者难用。为什么不是“应用跨所有环境”？因为一次具体的变更永远发生在某个环境里，门禁判定需要知道“这是不是 prod”。为什么不是纯环境？因为所有权归属的是系统，`prod` 这个大筐里装几百个系统，Namespace 就失去了所有权边界的意义。

这里我借用了自己多年的一个判断：Kubernetes 是资源中心的，Namespace 是所有权边界，状态和归属可以通过统一 API 查询；而很多应用框架是库中心的，运维能力散落在各个进程和点击式控制台里，最后沉淀出一套事实上的、不可编程的运维系统。Agent 要行动，前提是世界对它来说是资源化的：有名字、有归属、有 spec/status、能用 API 读写。如果目标系统只有控制台点击和口头约定，Agent 再聪明也只能去模拟点击，那不是平台化，那是把 RPA 换了个名字。

所以 Project 的实现选择 Namespace，不是因为我要做容器调度——恰恰相反，这个内核不做容器调度，不做 sandbox runtime。我用的是 Kubernetes 的 API Server、CRD 和 controller 语义：资源模型、RBAC、admission、status 子资源、watch 与收敛。Namespace 在这里是所有权容器，带上标签声明它是谁：

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: payment-prod
  labels:
    envkernel.io/project: payment
    envkernel.io/environment: prod
    envkernel.io/risk: high
```

平台管理员创建和治理 Project；应用与 SRE 团队在 Project 内部自治。这一条划清了平台与团队的边界：平台不替团队写每条 Golden Path（那是联邦制的，见后文），但 Project 的存在本身、基线策略、风险等级，不是团队或 Agent 能自助放宽的。

内核里只有九个资源：`AgentDefinition`、`GoldenPath`、`PathRun`、`Trigger`、`ToolGrant`、`ToolAdapter`、`Approval`、`EvidenceBundle`、`ResourceBinding`。（2026-12-21 更新：初版八资源，独立审计后按 ADR-0005 新增 `ToolAdapter` 注册契约，成为第九个；本文其余按初版叙述，现状以 README 为准。）注意这里没有 Application、Database、Dataset 这类企业资源目录。那些是被引用的目标或绑定，不是内核拥有的 CRD。内核建模的是“Agent 如何在环境里行动”的契约，不是整个企业的资产台账。想把资产台账也建模进来的冲动，我在蚂蚁见过太多次，结局通常是模型永远追不上现实，最后没人信它。

### 四种所有权形态：承认世界不理想

Project 模型里我最在意的一点，是所有权形态的划分。很多平台设计默认一个理想世界：所有资源都被平台纳管、生命周期完整、状态可查。现实不是这样。企业里大量资源在外部系统里、是共享的、是遗留的、甚至没人真正拥有。如果模型只承认“完全拥有”，这些资源就只能被排除在外，Agent 的行动面随之被切碎；如果模型假装它们都被拥有，授权和审计就会撒谎。

所以我把资源与 Project 的关系分成四种形态：

- **Native Owned（原生拥有）**：生命周期和状态都在 Project 内，内核资源本身大多属于这一类。
- **Bound / Claimed（绑定/认领）**：外部资源通过显式的 `ResourceBinding` 进入 Project 的所有权图谱，但底层系统仍然在外部。演示里的支付配置 Git 仓库就是 Bound：它不在集群里，但“payment-prod 的配置回滚可以作用于这个仓库”这件事被显式声明了。
- **Shared Provider（共享提供者）**：资源由另一个 Provider Project 拥有，本 Project 是消费者。比如共享的模型服务、共享的工具能力。所有权在提供者那边，消费关系要显式。
- **External Unowned（外部无主）**：只能被引用，不能被拥有或完全控制。遗留系统、第三方服务多属此类。对它能做什么，必须比对自有资源更克制，且这种克制要写在模型里，而不是靠 prompt 提醒模型“小心点”。

`ResourceBinding` 就是 Project 本地的声明，把目标资源以 bound、shared 或 external 的形态接入所有权图谱。演示样本里长这样（仓库样本是 JSON 形式的 YAML，这里节选）：

```json
{
  "apiVersion": "envkernel.io/v1alpha1",
  "kind": "ResourceBinding",
  "metadata": { "name": "payment-config", "namespace": "payment-prod" },
  "spec": {
    "form": "Bound",
    "targetRef": { "kind": "GitRepository", "name": "payment-api-config" },
    "externalID": "git:payment-api-config",
    "risk": "High"
  }
}
```

这四种形态的意义不在分类本身，而在于它让授权、门禁和证据有了一个诚实的输入：同样是“改配置”，改 Native Owned 资源和改 External Unowned 资源，风险判定和审批要求不应该一样。所有权模型如果撒谎，后面每一层都会跟着撒谎。

与所有权配套的还有几条运行语义，我在设计时就锁死了：Trigger 按 key 去重；默认同一目标 + 同一条 Golden Path 只允许一个活跃的 PathRun——两个 Agent 同时修同一个目标，是事故的经典配方；终态 PathRun 不可变，修正靠 supersede（新开一个并声明取代关系），不许改历史。这些都不是功能点，是环境供给的纪律：Agent 可以概率性地思考，但它生活的世界必须是确定性的。

## 三、授权三分：RBAC 管控制面，Admission 管引用，Cedar 管数据面

授权是这个 POC 里我花心思最多的部分，也是我最想反对一种流行做法的地方：给 Agent 造一个云 IAM 式的大授权系统。

云 IAM 的问题不是它不强大，而是它太强大、太通用：主体、策略、条件、边界、会话、跨账号……一整套语言和运行时，运维成本和心智负担都极高，最后往往变成只有少数人敢改、其余人绕着走的系统。Agent 场景真正需要的授权判断，其实可以拆成三个性质完全不同的问题，分别交给已经成熟的机制，而不是新造一个大系统。

**第一问：谁能操作控制面资源？**比如谁能创建 PathRun、谁能运行某条 Golden Path、谁能批准 Approval。这是 Kubernetes RBAC 的主场，直接用，不重造。但有个细节：标准动词（get/list/watch/create/update）表达不了“运行一条 Golden Path”这种领域语义。所以我在 RBAC 里用了自定义动词：对 `goldenpaths` 的 `run`、对 `agentdefinitions` 的 `invoke`、对 `resourcebindings` 的 `use`。RBAC 的动词本来就是开放字符串，这不是 hack，是把领域语义写进授权模型。演示里 SRE Agent 的 Role 节选：

```json
{
  "apiVersion": "rbac.authorization.k8s.io/v1",
  "kind": "Role",
  "metadata": { "name": "envkernel-agent", "namespace": "payment-prod" },
  "rules": [
    { "apiGroups": ["envkernel.io"], "resources": ["goldenpaths"],
      "verbs": ["get", "list", "watch", "run"] },
    { "apiGroups": ["envkernel.io"], "resources": ["agentdefinitions"],
      "verbs": ["get", "invoke"] },
    { "apiGroups": ["envkernel.io"], "resources": ["resourcebindings"],
      "verbs": ["get", "use"] },
    { "apiGroups": ["envkernel.io"], "resources": ["pathruns"],
      "verbs": ["create", "get", "list", "watch"] },
    { "apiGroups": ["envkernel.io"], "resources": ["evidencebundles"],
      "verbs": ["get", "list", "watch"] }
  ]
}
```

注意这个 Role 里没有的东西：Agent 不能 update Approval（批准不是它的事），不能读 Secret。身份也是分开的：Agent、Executor、Controller 三个身份，三个 ServiceAccount。Agent 负责提案，Executor 负责执行已批准的工具动作，Controller 负责收敛状态。把三者合成一个万能身份，是很多 Agent 系统的默认做法，也是最危险的做法——提案者同时是执行者和审批者，门禁就成了摆设。高风险工作要强制职责分离，这不是合规话术，是结构问题。

**第二问：这个对象引用的东西，创建者真的有权用吗？**这是 admission 的地盘，也是防 confused deputy（混淆代理人）的关键一层。设想：Agent 有权创建 PathRun，它在 PathRun 里引用一条自己无权 `run` 的 Golden Path、一个自己无权 `invoke` 的 AgentDefinition、一个自己无权 `use` 的 ResourceBinding。如果只看“能不能 create pathruns”，检查就漏了——Controller 会以自己的高权限身份去执行这些引用，Agent 借 Controller 的手完成了越权。这就是 confused deputy。

所以 admission 在 PathRun 创建时要做引用检查：对每一个被引用的资源，按创建者的身份做 SubjectAccessReview 式的授权校验——你引用它，你就必须对它有相应的领域动词权限。当前实现里，ValidatingAdmissionPolicy 先守住结构完整性：`goldenPathRef`、`agentRef`、`targetRef` 必须存在，`dedupeKey` 必须有，Golden Path 与 policy 的 digest 必须 pinned。缺 `agentRef` 的 PathRun 会被 admission 直接拒绝，报错干净明确，这在 kind 里验证过。引用授权检查是同一层的设计语义：admission 不只是校验字段格式，它是“引用即授权”的执法点。

**第三问：离开 API Server 的实际操作，能不能做？**配置回滚最终要去改一个 Git 仓库，这个动作不在 Kubernetes 里，RBAC 管不着。这一层我用 Cedar，在 Gate / Tool Adapter 处本地求值。Cedar 的模型是 Principal + Action + Resource + Context，表达力足够，又克制：它就是一个策略语言和求值器，不是一套要养的 IAM 平台。演示的策略全文不长，我完整贴出来，因为它就是数据面授权的全部：

```cedar
// Data-plane authorization for operations leaving the Kubernetes API server.
// Control-plane authorization remains Kubernetes RBAC; Cedar only evaluates
// Principal + Action + Resource + Context for the residual runtime operation.

forbid (
    principal,
    action == Action::"apply",
    resource
) when {
    context.touchesSecrets == true
};

permit (
    principal == Agent::"payment-prod/sre-agent",
    action == Action::"apply",
    resource == GitRepository::"payment-api-config"
) when {
    context.touchesSecrets == false &&
    context.proposalComplete == true &&
    context.filesChanged <= 10 &&
    (
        context.environment != "prod" ||
        context.risk == "Low" ||
        context.risk == "Medium" ||
        context.approved == true
    )
};
```

读这段策略能看到几个刻意的决定。第一，碰 secrets 是无条件 `forbid`，没有任何 permit 能覆盖，审批也不行——这是平台基线，Project 只能收紧、不能放宽。第二，permit 把主体、动作、资源都钉死到具体对象，不写泛化的“Agent 可以 apply”。第三，prod + 高风险时，`approved == true` 是 permit 成立的必要条件：也就是说审批不是流程装饰，它是数据面授权的一个输入，没有批准，执行层在策略上就通不过。第四，`filesChanged <= 10` 把爆炸半径写进策略，提案改动面过大直接不 permit。

还有一条贯穿三层的原则：**Agent 永远不直接拿到 secrets。**需要凭证时，由 Executor 通过 broker 拿短时、限定范围的凭证，范围由 PathRun、ToolGrant、目标和过期时间共同限定。模型上下文里出现长期凭证，是我见过的最不该发生的事故形态之一，因为你无法保证概率系统不会把上下文里的东西说出去、写进日志、带进下一次调用。把 secrets 挡在 Agent 之外，不是信任问题，是结构问题。

三分法的本质，是拒绝用一种机制回答三种不同的问题。RBAC 回答“谁能动控制面”，admission 回答“引用是否合法”，Cedar 回答“这次具体操作能不能执行”。每一层都用现成、成熟、可审计的机制，内核不养自己的授权帝国。

## 四、Hybrid Golden Path：概率步 + 确定性 Gate

有了 Project 和授权，Agent 具体怎么干活？答案是 Golden Path。

Golden Path 是一条版本化、可检查的路线，用来在 Project 内完成一类工作。它是 Hybrid 的：概率步和确定性步交替。概率步是 Agent 的提案——理解问题、生成结构化的变更提案；确定性步是 Gate、Approval、Tool 执行、Verify、Compensate。演示里 config-rollback 这条路径的步骤定义是：

```json
"steps": [
  { "name": "propose",    "type": "Agent" },
  { "name": "gate",       "type": "Gate" },
  { "name": "approve",    "type": "Approval" },
  { "name": "apply",      "type": "Tool", "ref": "git-config-rollback" },
  { "name": "verify",     "type": "Verify" },
  { "name": "compensate", "type": "Compensate" }
]
```

几个设计决定值得展开。

**Golden Path 的作者权是联邦制的。**应用和 SRE 团队写自己领域的路径，因为只有他们懂业务语义；平台拥有内核、Gate、策略模型和安全边界。平台团队中央集权地写所有路径，是平台工程的经典死法：平台变成瓶颈，团队绕开平台。反过来，完全放任团队自创执行方式，安全边界又守不住。联邦制是中间线：路径内容联邦，执行语义与门禁集中。Golden Path 用受限的声明式 DSL 表达，由 Temporal 解释执行——不许每条路径写一份 bespoke 的 workflow 代码，否则路径就变成不可审查、不可版本化语义的程序，Gate 也无从插入。

**Agent 的契约是结构化提案，不是自由文本，更不是直接执行。**Agent 步的输出必须是一个结构化 proposal：改哪些文件、改成什么、依据是什么。解析失败、字段不全，不是“让模型再想想”就完了，而是变成 Gate 的反馈。这一点在接真模型时验证过：本地 Qwen2.5-7B 通过 OpenAI 兼容端点给出 JSON 提案，解析与校验失败会被转成 gate feedback，而不是让流程崩掉或带着脏数据往下走。

**Gate 只有四个决策。**`Allow`、`Deny`、`RejectWithFeedback`、`RequireApproval`。不许模型输出自由形式的门禁结论，也不许 Gate 返回一个含糊的分数让下游猜。四个决策对应四种完全不同的后续：放行、终局拒绝、退回修正、等待人类批准。演示里确定性 Gate 的判定逻辑很直白：碰 secrets 直接 `Deny`；提案不完整或改动文件超过上限，`RejectWithFeedback` 并说明原因；prod 且高风险，`RequireApproval`；其余 `Allow`。数据面再叠加 Cedar 求值，两层判定共同决定走向。

这里最重要的一条：**风险是确定性判定的，模型不能自降。**风险等级来自 Golden Path 定义、ResourceBinding 声明、目标环境这些平台侧事实，不来自模型自述。模型可以提供证据，但不能给自己定级。原因很简单：如果风险由模型声明，概率系统只要“觉得”这次不危险，门禁就形同虚设；更糟的是，你无法区分它是真的判断对了，还是输出分布的一次偶然。让模型参与风险判断的正确方式，是让它产出结构化证据，由确定性规则消费证据做判定。概率归概率，确定性归确定性，这条线不能糊。

**`RejectWithFeedback` 是 Hybrid 的精髓。**纯确定性流水线遇到不合格输入只能失败；纯 Agent 循环又可能无限自我修正、越修越偏。RejectWithFeedback 把两者接起来：Gate 用确定性规则指出提案哪里不合格（不完整、爆炸半径过大），Agent 在有界的循环里修正，再过 Gate。修正是有方向的，因为反馈是结构化的；循环是有界的，因为次数和条件由路径定义，不由模型心情决定。失败处理的总原则也是这个取向：优先补偿和升级，而不是无界的 Agent 自我修复。验证失败先 compensate（回滚已做的变更），结果不确定就升级给人，而不是让 Agent 在生产环境里“再试几次看看”。

**工具必须是注册过的 Tool Adapter。**不许在 Golden Path 里随手塞 CLI 命令或临时的 MCP 工具。每个 Tool Adapter 要声明 schema、风险、幂等性、dry-run、验证和补偿契约。这条看起来保守，但它是证据和门禁成立的前提：一个没有幂等契约的工具，崩溃恢复时你根本不敢重试；一个没有验证契约的工具，执行完你不知道成没成。工具的自由度，换来的是整个执行语义的不可靠，这笔交易不划算。

**PathRun 是 Golden Path 的一次执行实例，语义被 digest 钉住。**创建 PathRun 时，Golden Path 定义和 policy 的 digest 被 pinned 进 spec。运行途中定义改版，不影响正在跑的这次执行——否则审计时你连“当时按哪版规则执行的”都说不清。启动一次回滚，就是往 `payment-prod` 里 apply 一个 PathRun：

```bash
kubectl apply -f config/samples/payment-prod.yaml
kubectl -n payment-prod get pathruns,approvals,evidencebundles
```

PathRun 的状态机是 Pending → Running → WaitingApproval → Succeeded / Failed / Cancelled / Superseded。高风险 prod 变更走到 Gate 后进入 WaitingApproval，Controller 创建 Approval 资源；人批准的动作，就是 patch 这个 Approval 的 decision：

```bash
kubectl -n payment-prod patch approval <approval-name> --type=merge \
  -p '{"spec":{"decision":"Approved","decidedBy":"<approver>"}}'
```

批准绑定的是具体的 proposal digest——人批准的是“这一份提案”，不是“这个 Agent 以后看着办”。提案变了，批准失效。这一条把人类审批从橡皮图章变成了真正的授权输入，和前面 Cedar 策略里的 `approved == true` 正好扣上。

## 五、持久执行：Controller 管收敛，Temporal 管过程

Agent 执行的真实世界是会崩的。进程被 kill、机器重启、审批等了三天、工具调用超时——这些不是异常情况，是常态。如果执行状态只活在某个进程的内存里，一次崩溃就意味着：不知道执行到哪了、不知道副作用发生了没有、恢复后不敢重试也不敢放弃。高风险动作的执行语义，必须从设计上就是 durable 的。

这里我做了一个分工，也是很多系统容易混淆的地方：**Kubernetes Controller 管收敛，Temporal 管过程。**

Controller 的世界观是电平触发的：期望状态 vs 实际状态，不一致就 reconcile。它擅长回答“现在应该是什么样”，不擅长回答“这一串有顺序、有等待、有分支的步骤走到哪了”。硬把长流程塞进 reconcile 循环，要么状态机写到爆炸，要么靠 status 字段硬编码流程进度，两种都难维护。Temporal 的世界观正相反：它管过程——步骤顺序、等待信号、超时、重试、崩溃后从历史事件重放恢复。它不擅长做资源收敛，也不需要。

所以分工是：PathRun 资源是控制面的事实，Controller reconcile 时为它启动 Temporal workflow（workflow ID 是 `pathrun-<uid>`，用 reject-duplicate 语义防重复启动），Approval CRD 的决策被转发为 workflow signal，workflow 状态再投影回 PathRun 的 status。人在 kubectl 里看到的始终是资源状态；过程的耐久性由 Temporal 保证。审批等待期间 worker 死了，没关系，workflow 历史在 Temporal 里，worker 起来后继续等信号。

与分工配套的是 **truth split（真相分工）**，四份真相各归其位，不许互相冒充：

- **Git 是定义真相**：Golden Path 定义、policy、skill/prompt 引用都版本化在 Git 里，PathRun 用 digest 钉住版本。
- **Kubernetes 是运行时资源真相**：Project、PathRun、Approval、EvidenceBundle 这些资源的当前状态以 API Server 为准。
- **Temporal 是执行过程真相**：步骤走到哪、等过什么信号、重试过几次，以 workflow 历史为准。
- **Evidence 是审计真相**：一次执行最终封存的证据包，是事后还原的依据。

很多系统出问题，就是因为一份真相想兼任四份：用 Git 存运行时状态、用数据库存定义、用日志当审计。分开之后，每一层可以用最适合它的机制，也可以在出问题时交叉对账。

持久执行还要回答副作用的幂等问题：崩溃恢复后重放，会不会把回滚 commit 提交两次？我的做法是给每次执行一个确定的 operation ID——由 PathRun ID 和 proposal digest 组成——并把它写进 Git commit message：

```text
envkernel: config rollback <pathrun-id>

envkernel-operation: <pathrun-id>:<proposal-digest>
proposal-digest: <proposal-digest>
```

执行 activity 先查仓库历史里有没有带这个 operation ID 的 commit，有就直接返回那个 commit，标记为 duplicate，不再重复提交；没有才真正执行。验证步也查同一件事：带该 operation ID 的 commit 数量必须恰好为 1，同时校验文件内容符合预期。这样，Temporal 的 at-least-once 重试语义和 Git 的副作用之间，就有了一个确定的幂等边界。注意幂等不是靠“小心重试”实现的，是靠 operation ID 这个确定性标识加执行前检查实现的——恢复路径和正常路径走的是同一段代码，不存在“恢复模式”这种特殊分支。

上下文供给也是执行语义的一部分。Agent 拿到的不是 Project 的原始数据，更不是 secrets，而是一个受控的 Context Bundle：为这一次 PathRun 组装的引用、摘要和证据。给什么、不给什么，是平台的决定，不是 Agent 自己去翻的。这一条和授权三分是同一件事的两面：权限边界决定它能做什么，上下文边界决定它能看见什么。

## 六、Evidence：审计不是日志，是封存的证据链

每次 PathRun 结束，内核封存一个 `EvidenceBundle`：输入、上下文引用、提案、Gate 决策、审批记录、执行结果、验证结果，被链接成一条链，状态里带 URI 和 digest，标记 sealed。

为什么强调“封存”而不是“记日志”？日志是过程的副产品，格式随意、可以轮转、事后拼凑；证据是为审计设计的产物，结构确定、内容完整、带完整性校验。出了事要回答“当时发生了什么”，靠翻日志拼图和靠打开一个封存的证据包，是两种完全不同的确定性。Evidence 同时服务两个目的：审计（这次执行是否合规）和改进（Gate 经常退回哪类提案、哪条路径的修正循环最长）。但离线 eval 是独立的，不和在线 Gate 混在一起——在线 Gate 做确定性判定，离线 eval 做概率质量评估，两者的节奏和标准都不同，混在一起会互相污染。

内核的观测面也刻意克制：只有 PathRun status、events、evidence、基础指标和 trace 引用。不做完整的观测平台。平台内核如果顺手把观测也做了，边界就又糊了。

## 七、五幕演示：判断要落到可验证的事实上

上面讲的是设计。设计不值钱，能跑通的切片才值钱。2026 年 12 月 17 日，我在自己的 5070 机器的 WSL 环境里，用 kind 集群加 Temporal dev server，把五幕演示全部验证了一遍。先说清环境：kind 里的 Namespace、CRD、RBAC、admission 都是真的 Kubernetes 语义；Temporal 是本地 dev server；配置仓库是本地 Git 仓库；模型是本地跑的 Qwen2.5-7B，走 OpenAI 兼容端点（`http://<model-endpoint>/v1`，端点地址不重要，重要的是它是可替换的）。这是模拟的生产配置回滚，没有碰任何真实生产系统。

**第一幕，正常回滚。**apply PathRun 后，Controller 启动 Temporal workflow，Agent 给出结构化提案，Gate 判定为高风险 prod 变更、要求审批，PathRun 进入 WaitingApproval，Approval 资源被创建。我用 kubectl patch 批准后，决策以 signal 进入 workflow，Cedar 以 `approved=true` 重新求值通过，Executor 执行 Git 回滚并提交 commit，验证步确认内容匹配且 operation commit 恰好一个，PathRun 到达 Succeeded，EvidenceBundle 封存并带上 digest。整条链：提案 → 门禁 → 审批 → 数据面授权 → 执行 → 验证 → 证据，一步不缺。

**第二幕，越权提案被拒。**构造一个触碰 secrets 路径的提案。Cedar 的 `forbid` 无条件命中，Gate 给出 Deny，执行根本没有发生，仓库 HEAD 纹丝不动。这一幕验证的是基线策略的硬度：不是“模型被提醒不要碰 secrets”，是策略层在结构上不允许，审批也绕不过去。

**第三幕，Gate 退回修正。**构造一个不完整的提案。Gate 返回 RejectWithFeedback 并给出原因，Agent 修正提案后重新过 Gate，最终成功。这一幕验证 Hybrid 循环：确定性规则负责指出问题，概率步负责修正，循环有界且有方向。

**第四幕，worker 被 kill -9 后恢复。**在等待审批期间直接 kill -9 掉 Temporal worker，再发审批信号、重启 worker。Workflow 从历史恢复，继续执行，最终 operation commit 数量仍然是 1，没有重复提交。这一幕验证的是持久执行加幂等 operation ID 的组合：崩溃不是灾难，是可恢复的常态；恢复不会产生重复副作用。

**第五幕，换掉 Agent 本体，Golden Path 不变。**把提案来源从 mock agent 切换到本地 Qwen2.5-7B：Agent 选择写在 `AgentDefinition.spec.provider/modelEndpoint/model` 上，也可以按 PathRun 用 `spec.inputs` 覆盖。同一条 config-rollback Golden Path，真模型给出结构化 JSON 提案，跑完整个链路，Succeeded、EvidenceSealed、单个回滚 commit；再切回 mock，又跑一遍，同样成功。这一幕是我最看重的，因为它直接验证了开头的判断：本体是可替换的零件，环境供给才是平台。换模型不需要改路径、不需要改门禁、不需要改授权——这正是“差异化在环境供给”这句话的实证形态。

五幕之外，M1 阶段在 kind 里还验证过授权语义本身：八个 CRD 全部 Established；SRE Agent 的 ServiceAccount 能 run GoldenPath、能 create PathRun，但不能 update Approval、不能 get Secret；缺 `agentRef` 的 PathRun 被 admission 拒绝并给出干净的报错；PathRun 的 status 子资源 patch 到 WaitingApproval 正常。这些听起来琐碎，但授权模型如果不在真实 API Server 上验证过，就只是文档里的愿望。

## 八、诚实边界：这个 POC 还没有证明什么

写平台文章最容易犯的毛病，是把 POC 写成产品。我把边界一条条写清楚。

第一，**真模型上的修正循环没有被触发过。**第五幕里 Qwen2.5-7B 一次就给出了合格的 JSON 提案，RejectWithFeedback 的修正循环只在单元测试和 mock 场景里验证过。解析失败转 gate feedback 的代码路径在，但“真模型被退回后能修正到合格”这件事，我没有实证。模型越弱、提案越复杂，这条循环的真实表现越需要单独验证，不能拿 mock 的结果冒充。

第二，**Controller 和 worker 还是裸进程。**它们跑在 WSL 里，用 kind 的 kubeconfig 连集群，没有做 in-cluster 部署，ServiceAccount 的权限收敛也没有做到生产形态。也就是说，授权模型在资源层面验证过，但控制面组件自身的部署形态和最小权限，还没经过生产标准的打磨。

第三，**API-server-only 的剥离没有做。**我的设计意图是只用 Kubernetes 的 API Server 语义（etcd + apiserver + CRD + RBAC + admission），不依赖容器调度。kind 里跑的是完整集群；把调度等组件剥掉、只留 API 层单独运行，这一步还没验证。语义上我认为成立，但没跑过就是没跑过。

第四，**演示是模拟的。**payment 配置回滚作用于本地 Git 仓库，没有碰真实生产系统，没有真实的流量、真实的变更窗口、真实的组织审批流程。五幕证明的是语义闭环：所有权、授权、门禁、持久执行、幂等、证据、模型可替换，在一条窄切片上能同时成立。它不证明规模、不证明性能、不证明在真实组织里推得动。文中也没有任何规模或性能数字，因为我没有测过，编数字是最不该做的事。

第五，**很多东西刻意没做。**没有 Web UI，没有通用 Agent 框架，没有通用 MCP 网关，没有多集群联邦，没有容器调度或 sandbox runtime，没有复杂的 ontology/知识图谱，没有 skill 市场，没有多租户计费，没有完整的观测平台，更没有“用 meta-agent 自动生成 Golden Path”这种听起来很酷但语义不清的东西。v1 的不做清单和做清单一样长，这是刻意的：内核的边界感，来自于它明确拒绝的东西。

## 九、下一步，以及我想留下的判断

如果继续往下做，我的顺序是：先把 in-cluster 部署和 ServiceAccount 收敛做完，让控制面组件自身先符合它宣称的授权模型；再验证 API-server-only 剥离，确认这套语义真的不依赖调度层；然后用更弱的模型、更脏的提案去压修正循环，把 RejectWithFeedback 在真模型上的表现测出来；最后才考虑第二条垂直切片，看这套内核语义换个领域还成不成立。第二条切片比第一条更重要——第一条证明能跑，第二条才证明是内核而不是为回滚写死的一次性代码。

最后回到开头的判断。Agent 本体趋同，这不是悲观结论，反而是把平台工程师的价值说清楚了：模型厂商和框架会把推理循环越做越好，而所有权模型、授权边界、确定性门禁、持久执行、证据链——这些让概率系统能在企业里被信任地行动的东西，没有人会替你做好，因为它们长在你的组织、你的系统、你的风险结构里。

给 Agent 一台空白机器和宽泛凭证，是把平台的责任推给概率。给它一个供给充分的环境——知道自己代表谁、能碰什么、风险由谁判定、崩了怎么恢复、事后如何审计——才是平台工程在这个时代该做的事。本体是零件，环境是产品。这个 POC 是我为这句话做的一次可运行的注脚。
