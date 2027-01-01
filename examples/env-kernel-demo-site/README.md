# env-kernel-demo-site — 访客版静态前端（兼阶段 3 Live 前端骨架）

零依赖静态站（纯 HTML/CSS/JS，无 npm、无 CDN、无外部字体/图片），回放
`examples/env-kernel-service-binding` 阶段 1 产出的因果证据包，让访客看清：
Agent 住在哪、边界归谁、手里句柄是什么、Gate 为何放行/拦截、配置收紧后
Agent 行为如何变、证据落在哪。页面所有数字实时取自 bundle，不硬编码剧本裁决。

## 页面结构（从上到下）

1. **顶部诚实边界常驻条**：直接绑定 `bundle.honesty` 与 `bundle.source`（展示 `mode`、`cluster`、`commit`、`generatedAt`、HS256 demo 签名、`Ed25519: not-yet`、`risk-check` 模拟、`syncAuth`、`snapshotFreshness`、`NetworkPolicy`），缺失字段显示「未提供」。
2. **首屏主张 + 全链路时间轴总图（时间视图：六站执行总线）**：紧接顶部诚实边界条与首屏核心主张之下、环境环抱图之上，按「`意图进 → 提案 → Gate 判定 → 审批 → 执行 → Evidence 出`」横向箭头串联六站，并将 4 个剧本标注在对应站位上（`#1 正常调用` = 全线走通；`#2 收紧拦截` = Gate 策略站；`#3 controller 失联 503` = Gate 新鲜度站；`#4 撤销 403` = 句柄 / Gate 活性站）。点击任一剧本标注直接复用剧本 tab 切换逻辑并联动高亮当前剧本；窄屏（`375px`）自动转为纵向流水栈，页面零横向溢出。
3. **实测总览 + Run Delta 变化卡 + 六问对照**：JS 按契约第 5 节剥离瞬态字段后实时对比 `evidence-bundle.json` 与 `baseline-bundle.json`，输出「0 语义回归」或逐条列出 drift。
4. **环境环抱图（空间视图）**：与上方六站时间视图互补——时间视图看一次动作在哪一站放行或截停，空间视图看同一时刻哪些环境实体围住中心 Agent、权责归谁管；切换剧本时自动高亮 `changeInScript` 发生变化的抽象实体。
5. **4 剧本因果时间轴（`Observe → Decide → Act → Verdict`）**：与六站总线共用 `selectScript` 切换状态，逐事件展示配置变更、状态跃迁、Gate 确定性裁决、Agent 外部行为变化与双边隔离证据引用。
6. **辅助安全探针与原始报文检视抽屉**：展示 `securityProbes` 并支持按剧本/单事件/全量检视原始 JSON。
7. **8 个核心资源（CRD）职责与诚实边界表**：严格对齐仓库根 `README.md` 现文（含双阶段 `spec.suspended` 急停、`ResourceBinding.status.bound` 强校验及 `PathRun.spec.dedupeKey` B1-lite 去重与竞态/单活跃边界），未实现项原样标注。

## 本地构建与预览

```bash
./scripts/build-demo-site.sh          # 组装 dist/demo-site/（含机密标记校验）
python3 -m http.server 8000 -d dist/demo-site
# 打开 http://127.0.0.1:8000/（不能用 file://，fetch 会被浏览器拦截）
python3 examples/env-kernel-demo-site/check-fields.py  # 字段路径校验
```

## 数据来源

- `data/evidence-bundle.json` / `data/baseline-bundle.json`：构建时从
  `examples/env-kernel-service-binding/evidence/` 拷贝；契约见该目录
  `README.md`（含第 5 节 Run Delta 归一化规则，页面 JS 按此真算）。
- CI（`.github/workflows/demo-site.yaml`，**未在 GitHub 实跑，push 后首跑
  验证**）在真 k3d 集群上重跑 `run.sh --cluster --bundle-out ...` 生成新
  bundle 后再组装发布到 GitHub Pages（预测 URL：`https://kevinz.github.io/env-kernel/`）；
  本地构建则用仓库内已有 bundle。

## 诚实边界与阶段 3 Live 分模式复用

- **访客版静态回放、零写接口**：在 GitHub Pages 或任意纯静态文件服务下，`app.js` 启动时单次静默探测 `GET ./api/pulse` 收到 `404`/非 Live 响应即立即停止（零重试），`#live-console-slot` 保持 `hidden`（`aria-hidden="true"`），`#honesty-subtitle` 与 `#footer-mode-note` 保持静态零写接口文案不变，访客不能改集群、不能触发运行、不能当审批人。
- **阶段 3 Tailnet Live 模式复用**：当挂载在 `examples/env-kernel-demo-live` loopback 服务后方且 `GET ./api/pulse` 返回 `live === true` 时，`#live-console-slot` 自动展开集群实时脉搏与白名单三动作按钮，`applyLiveModeHonestyCopy()` 同步切换副标题与页脚模式说明；重跑完成后自动刷新六站时间轴总图、环境环抱图、Run Delta 与 4 剧本事件流。
- **机密零容忍构建门禁**：`build-demo-site.sh` 校验两份 bundle 不含机密值（JWT 头 `eyJhbGci`、demo secret 原文、`OBO_SIGNING_KEY`/`SYNC_TOKEN` 赋值形态），命中即拒绝发布。
