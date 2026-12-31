/* env-kernel Stage 2 Visitor Static Console + Stage 3 Optional Live Console (app.js)
 * Zero external dependencies. All causal evidence numbers come directly from
 * data/evidence-bundle.json and data/baseline-bundle.json; when served behind
 * the Stage 3 loopback wrapper (examples/env-kernel-demo-live), `/api/pulse`
 * drives the top Live Cluster Pulse strip and whitelisted serialized triggers.
 *
 * Visitor static edition guarantee:
 * - On page load, a single bounded `GET ./api/pulse` probe is attempted (unless
 *   `window.__DEMO_LIVE__ === false`).
 * - When `/api/pulse` returns 404 / non-200 / network error (GitHub Pages or
 *   any static file server), `#live-console-slot` stays `hidden`
 *   (`aria-hidden="true"`), `#honesty-subtitle` and `#footer-mode-note` keep
 *   their original static zero-write wording untouched, zero retries are
 *   scheduled, and the visitor DOM remains identical to Stage 2.
 */
(function () {
  "use strict";

  var EVIDENCE_URL = "./data/evidence-bundle.json";
  var BASELINE_URL = "./data/baseline-bundle.json";
  var MISSING_TEXT = "未提供";

  // Canonical bundle field paths consumed by this UI (verified by check-fields.py).
  var BUNDLE_FIELD_PATHS = [
    "schemaVersion",
    "generatedAt",
    "commit",
    "source.mode",
    "source.clusterName",
    "honesty.hs256DemoSigning",
    "honesty.ed25519",
    "honesty.riskCheckSimulated",
    "honesty.syncAuth",
    "honesty.snapshotFreshnessSeconds",
    "honesty.networkPolicy",
    "environmentEnvelope.agentHome.kind",
    "environmentEnvelope.agentHome.namespace",
    "environmentEnvelope.agentHome.name",
    "environmentEnvelope.agentPathContract.kind",
    "environmentEnvelope.agentPathContract.namespace",
    "environmentEnvelope.agentPathContract.name",
    "environmentEnvelope.boundaryOwners[].boundary",
    "environmentEnvelope.boundaryOwners[].owner",
    "environmentEnvelope.boundaryOwners[].entities[]",
    "environmentEnvelope.executionHandle",
    "environmentEnvelope.gateMechanisms[]",
    "environmentEnvelope.evidenceLocations[]",
    "securityProbes.antiSelfApprovalBlocked",
    "securityProbes.syncNoTokenHttpStatus",
    "securityProbes.syncWrongTokenHttpStatus",
    "securityProbes.networkPolicyRogueBlocked",
    "securityProbes.networkPolicyRogueDnsResolved",
    "scripts[].id",
    "scripts[].title",
    "scripts[].executionOrder",
    "scripts[].passed",
    "scripts[].claim",
    "scripts[].entities[].kind",
    "scripts[].entities[].namespace",
    "scripts[].entities[].name",
    "scripts[].entities[].role",
    "scripts[].entities[].changeInScript",
    "scripts[].events[].index",
    "scripts[].events[].timestamp",
    "scripts[].events[].phase",
    "scripts[].events[].actor",
    "scripts[].events[].summary",
    "scripts[].events[].entity.kind",
    "scripts[].events[].entity.namespace",
    "scripts[].events[].entity.name",
    "scripts[].events[].resourceRef",
    "scripts[].events[].resourceVersion",
    "scripts[].events[].configChange.field",
    "scripts[].events[].configChange.before",
    "scripts[].events[].configChange.after",
    "scripts[].events[].configChange.note?",
    "scripts[].events[].statusChange.field",
    "scripts[].events[].statusChange.before",
    "scripts[].events[].statusChange.after",
    "scripts[].events[].statusChange.resourceVersion",
    "scripts[].events[].statusChange.note?",
    "scripts[].events[].httpStatus",
    "scripts[].events[].reasonCode",
    "scripts[].events[].gate.httpStatus",
    "scripts[].events[].gate.decision",
    "scripts[].events[].gate.reasonCode",
    "scripts[].events[].gate.ruleBasis",
    "scripts[].events[].gate.policyDigest",
    "scripts[].events[].gate.snapshotAgeSeconds",
    "scripts[].events[].correlationId",
    "scripts[].events[].agentBehavior",
    "scripts[].events[].evidenceRef.consumer",
    "scripts[].events[].evidenceRef.provider",
    "scripts[].events[].evidenceRef.providerEvidenceDigest",
    "scripts[].events[].evidenceRef.credentialRef",
    "scripts[].events[].evidenceRef.correlationId",
    "verdict.passed",
    "verdict.totalScripts",
    "verdict.passedScripts",
    "verdict.totalEvents",
    "verdict.summary"
  ];

  // Term glossary: one-phrase plain explanation on first mention.
  var ENTITY_PLAIN_HINTS = {
    AgentDefinition: "声明 Project 内 Agent 身份与可替换模型配置的控制面资源",
    GoldenPath: "平台预定义的版本化变更/调用路径契约",
    ToolGrant: "授予特定 Agent 在风险上限内操作目标资源的窄权限许可",
    ToolAdapter: "平台托管的工具路由、能力声明与短时凭据需求契约",
    ResourceBinding: "将外部目标或跨项共享服务纳入归属与风险模型的资源绑定",
    ServiceExport: "Provider Project 声明导出接口、配额上限与本地策略基线的扩展资源",
    ServiceBindingApproval: "Provider 名字空间内防自批的独立跨项审批与紧急撤权资源",
    ServiceBinding: "Consumer Project 对远端导出服务的版本/操作子集/配额绑定契约",
    ProviderGate: "Provider 侧按新鲜度、OBO、绑定活性、Cedar 与配额顺序求值的确定性门禁",
    CredentialBroker: "进程内按活跃绑定签发短时 OBO 委托令牌的凭据经纪扩展点",
    NetworkPolicy: "Kubernetes L3/L4 网络策略，仅放行已授权命名空间入站访问",
    Deployment: "Kubernetes 工作负载控制器，此处承载每 2s 推送带鉴权快照的同步桥"
  };

  var state = {
    bundle: null,
    baseline: null,
    scripts: [],
    selectedScriptIndex: 0
  };

  function byId(id) {
    return document.getElementById(id);
  }

  function isMissing(v) {
    return v === null || v === undefined || v === "";
  }

  function fmtMissing(v) {
    return isMissing(v) ? MISSING_TEXT : String(v);
  }

  function fmtValue(v) {
    if (v === undefined) {
      return MISSING_TEXT;
    }
    if (v === null) {
      return "null（未提供/无前值）";
    }
    if (typeof v === "string") {
      return v === "" ? '""' : v;
    }
    return JSON.stringify(v);
  }

  function shortDigest(d) {
    if (isMissing(d)) {
      return MISSING_TEXT;
    }
    var s = String(d);
    if (s.length <= 24) {
      return s;
    }
    return s.slice(0, 19) + "…" + s.slice(-6);
  }

  function escapeHtml(raw) {
    return String(raw)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;")
      .replace(/'/g, "&#39;");
  }

  function deepEqual(a, b) {
    return JSON.stringify(a) === JSON.stringify(b);
  }

  // ---------------------------------------------------------------------------
  // 1. Top Persistent Honesty Banner
  // ---------------------------------------------------------------------------
  function renderHonestyBar(bundle) {
    var source = (bundle && bundle.source) || {};
    var honesty = (bundle && bundle.honesty) || {};

    byId("hb-mode").textContent = fmtMissing(source.mode);
    byId("hb-cluster").textContent = fmtMissing(source.clusterName);
    byId("hb-commit").textContent = fmtMissing(bundle && bundle.commit);
    byId("hb-generated").textContent = fmtMissing(bundle && bundle.generatedAt);

    if (isMissing(honesty.hs256DemoSigning)) {
      byId("hb-hs256").textContent = MISSING_TEXT;
    } else {
      byId("hb-hs256").textContent = honesty.hs256DemoSigning ? "HS256 demo (true)" : "false";
    }

    byId("hb-ed25519").textContent = fmtMissing(honesty.ed25519);

    if (isMissing(honesty.riskCheckSimulated)) {
      byId("hb-risk-sim").textContent = MISSING_TEXT;
    } else {
      byId("hb-risk-sim").textContent = honesty.riskCheckSimulated ? "模拟打分 (true)" : "false";
    }

    byId("hb-sync-auth").textContent = fmtMissing(honesty.syncAuth);

    if (isMissing(honesty.snapshotFreshnessSeconds)) {
      byId("hb-freshness").textContent = MISSING_TEXT;
    } else {
      byId("hb-freshness").textContent = String(honesty.snapshotFreshnessSeconds) + "s";
    }

    byId("hb-netpol").textContent = fmtMissing(honesty.networkPolicy);
  }

  // ---------------------------------------------------------------------------
  // 2. Hero Verdict + Six Governance Questions + Real Run Delta Calculation
  // ---------------------------------------------------------------------------
  function renderVerdictAndQuestions(bundle) {
    var verdict = (bundle && bundle.verdict) || {};
    var source = (bundle && bundle.source) || {};
    var envelope = (bundle && bundle.environmentEnvelope) || {};
    var agentHome = envelope.agentHome || {};
    var pathContract = envelope.agentPathContract || {};
    var owners = Array.isArray(envelope.boundaryOwners) ? envelope.boundaryOwners : [];
    var gates = Array.isArray(envelope.gateMechanisms) ? envelope.gateMechanisms : [];
    var evLocs = Array.isArray(envelope.evidenceLocations) ? envelope.evidenceLocations : [];

    var badge = byId("verdict-badge");
    if (isMissing(verdict.passed)) {
      badge.textContent = MISSING_TEXT;
      badge.className = "badge";
    } else if (verdict.passed) {
      badge.textContent = "ALL PASSED";
      badge.className = "badge badge--ok";
    } else {
      badge.textContent = "FAILED";
      badge.className = "badge badge--deny";
    }

    byId("verdict-summary").textContent = fmtMissing(verdict.summary);
    byId("stat-scripts").textContent =
      !isMissing(verdict.passedScripts) && !isMissing(verdict.totalScripts)
        ? String(verdict.passedScripts) + " / " + String(verdict.totalScripts)
        : MISSING_TEXT;
    byId("stat-events").textContent = fmtMissing(verdict.totalEvents);
    byId("stat-schema").textContent = fmtMissing(bundle && bundle.schemaVersion);
    byId("stat-mode").textContent = isMissing(source.mode)
      ? MISSING_TEXT
      : source.mode + (isMissing(source.clusterName) ? "" : " (" + source.clusterName + ")");

    var ownerSummary = owners.length
      ? owners
          .map(function (ownerItem) {
            return fmtMissing(ownerItem.boundary) + " → " + fmtMissing(ownerItem.owner);
          })
          .join("；")
      : MISSING_TEXT;

    var homeRef = !isMissing(agentHome.kind)
      ? agentHome.kind + ":" + fmtMissing(agentHome.namespace) + "/" + fmtMissing(agentHome.name)
      : MISSING_TEXT;
    var pathRef = !isMissing(pathContract.kind)
      ? pathContract.kind + ":" + fmtMissing(pathContract.namespace) + "/" + fmtMissing(pathContract.name)
      : MISSING_TEXT;

    var scriptBehaviorBrief = state.scripts.length
      ? state.scripts
          .map(function (script) {
            var verdicts = (script.events || []).filter(function (ev) {
              return ev.phase === "Act" || ev.phase === "Verdict";
            });
            var codes = [];
            verdicts.forEach(function (ev) {
              var tag = (ev.httpStatus !== null && ev.httpStatus !== undefined ? String(ev.httpStatus) + " " : "") + fmtMissing(ev.reasonCode);
              if (codes.indexOf(tag) === -1) {
                codes.push(tag);
              }
            });
            return "#" + fmtMissing(script.executionOrder) + " " + codes.join(" → ");
          })
          .join(" ｜ ")
      : MISSING_TEXT;

    var questions = [
      {
        num: "Q1 · AGENT HOME",
        q: "Agent 住在哪？",
        a: "住在受控 Project（命名空间）内：" + homeRef + "，且只能沿版本化契约 " + pathRef + " 提交动作。"
      },
      {
        num: "Q2 · BOUNDARY OWNERS",
        q: "边界归谁管？",
        a: ownerSummary
      },
      {
        num: "Q3 · EXECUTION HANDLE",
        q: "手里句柄是什么？",
        a: fmtMissing(envelope.executionHandle)
      },
      {
        num: "Q4 · DETERMINISTIC GATE",
        q: "Gate 为何放行或拦截？",
        a: gates.length ? "共 " + String(gates.length) + " 层确定性检查（无 AI 判 AI）：" + gates.join("；") : MISSING_TEXT
      },
      {
        num: "Q5 · BEHAVIOR SHAPING",
        q: "配置收紧/失联/撤销后 Agent 行为如何变？",
        a: "Agent 本体零改动，外部实测行为随护栏确定性切换：" + scriptBehaviorBrief
      },
      {
        num: "Q6 · EVIDENCE ISOLATION",
        q: "证据落在哪？",
        a: evLocs.length ? evLocs.join("；") : MISSING_TEXT
      }
    ];

    byId("six-questions-grid").innerHTML = questions
      .map(function (item) {
        return (
          '<div class="q-item">' +
          '<span class="q-item__num">' + escapeHtml(item.num) + "</span>" +
          "<h3>" + escapeHtml(item.q) + "</h3>" +
          "<p>" + escapeHtml(item.a) + "</p>" +
          "</div>"
        );
      })
      .join("");
  }

  function extractStaleAges(bundle) {
    var ages = [];
    var scripts = (bundle && Array.isArray(bundle.scripts)) ? bundle.scripts : [];
    scripts.forEach(function (script) {
      (script.events || []).forEach(function (ev) {
        var gate = ev.gate || {};
        if (ev.reasonCode === "SnapshotStale" && gate.snapshotAgeSeconds !== null && gate.snapshotAgeSeconds !== undefined) {
          ages.push(gate.snapshotAgeSeconds);
        }
      });
    });
    return ages;
  }

  function normalizeEventForDelta(ev, freshnessCeiling) {
    var evEntity = ev.entity || {};
    var cfg = ev.configChange || {};
    var gate = ev.gate || {};
    var age = gate.snapshotAgeSeconds;
    var staleValid =
      ev.reasonCode === "SnapshotStale"
        ? typeof age === "number" && typeof freshnessCeiling === "number" && age > freshnessCeiling
        : true;
    return {
      index: ev.index,
      phase: ev.phase,
      entity: {
        kind: evEntity.kind,
        namespace: evEntity.namespace,
        name: evEntity.name
      },
      resourceRef: ev.resourceRef,
      configChange: {
        field: cfg.field,
        before: cfg.before,
        after: cfg.after
      },
      httpStatus: ev.httpStatus,
      reasonCode: ev.reasonCode,
      gateHttpStatus: gate.httpStatus,
      gateDecision: gate.decision,
      gateReasonCode: gate.reasonCode,
      policyDigest: gate.policyDigest,
      hasValidStaleAge: staleValid
    };
  }

  /**
   * Computes normalized Run Delta following evidence/README.md Section 5:
   * strips ephemeral fields (timestamps, commit, resourceVersions, correlationIds,
   * file/digest/credential refs, raw float snapshotAgeSeconds) and compares every
   * script & event invariant plus top-level honesty/securityProbes/mode changes.
   */
  function computeRunDelta(baseBundle, currBundle) {
    var drifts = [];
    var envNotes = [];
    var scriptResults = [];

    var baseSource = (baseBundle && baseBundle.source) || {};
    var currSource = (currBundle && currBundle.source) || {};
    var baseHonesty = (baseBundle && baseBundle.honesty) || {};
    var currHonesty = (currBundle && currBundle.honesty) || {};
    var baseProbes = (baseBundle && baseBundle.securityProbes) || {};
    var currProbes = (currBundle && currBundle.securityProbes) || {};
    var baseVerdict = (baseBundle && baseBundle.verdict) || {};
    var currVerdict = (currBundle && currBundle.verdict) || {};

    if (baseBundle.schemaVersion !== currBundle.schemaVersion) {
      drifts.push("schemaVersion 漂移: " + fmtValue(baseBundle.schemaVersion) + " -> " + fmtValue(currBundle.schemaVersion));
    }
    if (baseVerdict.passed !== currVerdict.passed || !currVerdict.passed) {
      drifts.push("verdict.passed 变化: " + fmtValue(baseVerdict.passed) + " -> " + fmtValue(currVerdict.passed));
    }

    // Mode-independent honesty invariants
    ["hs256DemoSigning", "ed25519", "riskCheckSimulated", "syncAuth", "snapshotFreshnessSeconds"].forEach(function (k) {
      if (!deepEqual(baseHonesty[k], currHonesty[k])) {
        drifts.push("honesty." + k + " 漂移: " + fmtValue(baseHonesty[k]) + " -> " + fmtValue(currHonesty[k]));
      }
    });

    // Mode-independent security probe invariants
    ["antiSelfApprovalBlocked", "syncNoTokenHttpStatus", "syncWrongTokenHttpStatus"].forEach(function (k) {
      if (!deepEqual(baseProbes[k], currProbes[k])) {
        drifts.push("securityProbes." + k + " 漂移: " + fmtValue(baseProbes[k]) + " -> " + fmtValue(currProbes[k]));
      }
    });

    // Mode-coupled top-level fields (local -> cluster upgrade vs downgrade regression)
    var modeUpgrade = baseSource.mode === "local" && currSource.mode === "cluster";
    if (baseSource.mode !== currSource.mode || baseSource.clusterName !== currSource.clusterName) {
      envNotes.push(
        "运行源切换: " +
          fmtMissing(baseSource.mode) + " (cluster=" + fmtMissing(baseSource.clusterName) + ") → " +
          fmtMissing(currSource.mode) + " (cluster=" + fmtMissing(currSource.clusterName) + ")"
      );
    }
    if (baseHonesty.networkPolicy !== currHonesty.networkPolicy) {
      if (modeUpgrade) {
        envNotes.push("NetworkPolicy 随集群模式实装激活: " + fmtMissing(baseHonesty.networkPolicy) + " → " + fmtMissing(currHonesty.networkPolicy));
      } else {
        drifts.push("honesty.networkPolicy 变化: " + fmtMissing(baseHonesty.networkPolicy) + " -> " + fmtMissing(currHonesty.networkPolicy));
      }
    }
    ["networkPolicyRogueBlocked", "networkPolicyRogueDnsResolved"].forEach(function (k) {
      if (!deepEqual(baseProbes[k], currProbes[k])) {
        if (modeUpgrade && baseProbes[k] === null && currProbes[k] === true) {
          envNotes.push("securityProbes." + k + " 集群探针补齐实证: null → true");
        } else {
          drifts.push("securityProbes." + k + " 退化/漂移: " + fmtValue(baseProbes[k]) + " -> " + fmtValue(currProbes[k]));
        }
      }
    });

    var baseScripts = Array.isArray(baseBundle.scripts) ? baseBundle.scripts : [];
    var currScripts = Array.isArray(currBundle.scripts) ? currBundle.scripts : [];
    var baseMap = {};
    baseScripts.forEach(function (baseScript) {
      baseMap[baseScript.id] = baseScript;
    });

    if (baseScripts.length !== currScripts.length) {
      drifts.push("scripts 数量不一致: baseline=" + baseScripts.length + ", current=" + currScripts.length);
    }

    currScripts.forEach(function (currScript) {
      var baseScript = baseMap[currScript.id];
      var scriptDrifts = [];
      if (!baseScript) {
        var msg = "新增或未匹配基线的剧本: " + currScript.id;
        drifts.push(msg);
        scriptDrifts.push(msg);
        scriptResults.push({ id: currScript.id, executionOrder: currScript.executionOrder, clean: false, eventCount: (currScript.events || []).length });
        return;
      }

      if (baseScript.passed !== currScript.passed || !currScript.passed) {
        scriptDrifts.push(currScript.id + ".passed: " + fmtValue(baseScript.passed) + " -> " + fmtValue(currScript.passed));
      }
      if (baseScript.executionOrder !== currScript.executionOrder) {
        scriptDrifts.push(currScript.id + ".executionOrder: " + baseScript.executionOrder + " -> " + currScript.executionOrder);
      }
      if (baseScript.claim !== currScript.claim) {
        scriptDrifts.push(currScript.id + ".claim 文案变更");
      }

      var baseEntities = (baseScript.entities || []).map(function (baseEntityRole) {
        return baseEntityRole.kind + ":" + baseEntityRole.namespace + "/" + baseEntityRole.name;
      });
      var currEntities = (currScript.entities || []).map(function (currEntityRole) {
        return currEntityRole.kind + ":" + currEntityRole.namespace + "/" + currEntityRole.name;
      });
      if (!deepEqual(baseEntities, currEntities)) {
        scriptDrifts.push(currScript.id + ".entities 列表变化");
      }

      var baseEvents = baseScript.events || [];
      var currEvents = currScript.events || [];
      if (baseEvents.length !== currEvents.length) {
        scriptDrifts.push(currScript.id + " 事件数变化: " + baseEvents.length + " -> " + currEvents.length);
      } else {
        for (var i = 0; i < currEvents.length; i++) {
          var baseEv = baseEvents[i];
          var currEv = currEvents[i];
          var nb = normalizeEventForDelta(baseEv, baseHonesty.snapshotFreshnessSeconds);
          var nc = normalizeEventForDelta(currEv, currHonesty.snapshotFreshnessSeconds);
          var prefix = currScript.id + "#ev" + currEv.index + "(" + currEv.phase + ")";
          if (nb.phase !== nc.phase || !deepEqual(nb.entity, nc.entity) || nb.resourceRef !== nc.resourceRef) {
            scriptDrifts.push(prefix + " 阶段或主角实体变化");
          }
          if (!deepEqual(nb.configChange, nc.configChange)) {
            scriptDrifts.push(prefix + " configChange 漂移: " + JSON.stringify(nb.configChange) + " -> " + JSON.stringify(nc.configChange));
          }
          if (nb.httpStatus !== nc.httpStatus || nb.reasonCode !== nc.reasonCode) {
            scriptDrifts.push(prefix + " httpStatus/reasonCode 漂移: " + nb.httpStatus + "/" + nb.reasonCode + " -> " + nc.httpStatus + "/" + nc.reasonCode);
          }
          if (nb.gateHttpStatus !== nc.gateHttpStatus || nb.gateDecision !== nc.gateDecision || nb.gateReasonCode !== nc.gateReasonCode) {
            scriptDrifts.push(prefix + " Gate 裁决漂移: " + nb.gateDecision + "(" + nb.gateReasonCode + ") -> " + nc.gateDecision + "(" + nc.gateReasonCode + ")");
          }
          if (nb.policyDigest !== nc.policyDigest) {
            scriptDrifts.push(prefix + " policyDigest 不一致: " + shortDigest(nb.policyDigest) + " -> " + shortDigest(nc.policyDigest));
          }
          if (!nc.hasValidStaleAge) {
            var currGate = currEv.gate || {};
            scriptDrifts.push(prefix + " SnapshotStale 实测年龄未超过阈值: " + fmtValue(currGate.snapshotAgeSeconds));
          }
        }
      }

      scriptDrifts.forEach(function (d) {
        drifts.push(d);
      });
      scriptResults.push({
        id: currScript.id,
        executionOrder: currScript.executionOrder,
        clean: scriptDrifts.length === 0,
        eventCount: currEvents.length
      });
    });

    return {
      clean: drifts.length === 0,
      drifts: drifts,
      envNotes: envNotes,
      scriptResults: scriptResults,
      baseStaleAges: extractStaleAges(baseBundle),
      currStaleAges: extractStaleAges(currBundle),
      freshnessSeconds: currHonesty.snapshotFreshnessSeconds
    };
  }

  function renderRunDelta(baseBundle, currBundle) {
    var badge = byId("delta-badge");
    var headline = byId("delta-headline");
    var baseSource = (baseBundle && baseBundle.source) || {};
    var currSource = (currBundle && currBundle.source) || {};

    byId("dm-time").textContent = fmtMissing(baseBundle && baseBundle.generatedAt) + " → " + fmtMissing(currBundle && currBundle.generatedAt);
    byId("dm-commit").textContent =
      fmtMissing(baseBundle && baseBundle.commit) +
      " → " +
      fmtMissing(currBundle && currBundle.commit) +
      (baseBundle && currBundle && baseBundle.commit === currBundle.commit ? " (同提交)" : "");
    byId("dm-mode").textContent =
      fmtMissing(baseSource.mode) +
      (isMissing(baseSource.clusterName) ? "" : ":" + baseSource.clusterName) +
      " → " +
      fmtMissing(currSource.mode) +
      (isMissing(currSource.clusterName) ? "" : ":" + currSource.clusterName);

    if (!baseBundle) {
      badge.textContent = "基线未提供";
      badge.className = "badge badge--warn";
      headline.textContent = "未能加载 data/baseline-bundle.json，仅展示当前 evidence-bundle.json 实测数据。";
      byId("dm-stale-age").textContent = MISSING_TEXT;
      return;
    }

    var delta = computeRunDelta(baseBundle, currBundle);
    var baseAgeText = delta.baseStaleAges.length ? delta.baseStaleAges[0] + "s" : MISSING_TEXT;
    var currAgeText = delta.currStaleAges.length ? delta.currStaleAges[0] + "s" : MISSING_TEXT;
    byId("dm-stale-age").textContent =
      baseAgeText + " → " + currAgeText + " (阈值 > " + fmtMissing(delta.freshnessSeconds) + "s)";

    if (delta.clean) {
      badge.textContent = "0 语义回归";
      badge.className = "badge badge--ok";
      headline.textContent =
        "按契约第 5 节剥离时间戳、resourceVersion、correlationId、credentialRef 等瞬态字段后实算：" +
        delta.scriptResults.length + " 个剧本全部因果不变量、Gate 裁决与 policyDigest 保持 0 语义回归。";
    } else {
      badge.textContent = "检测到 " + delta.drifts.length + " 项漂移";
      badge.className = "badge badge--deny";
      headline.textContent = "归一化对比发现 " + delta.drifts.length + " 项语义漂移或状态退化（详见下方逐条清单）：";
    }

    byId("delta-script-table-wrap").innerHTML =
      '<div class="delta-script-list">' +
      delta.scriptResults
        .map(function (sr) {
          return (
            '<div class="delta-script-item">' +
            "<span>#" + escapeHtml(sr.executionOrder) + " " + escapeHtml(sr.id) + " (" + escapeHtml(sr.eventCount) + " ev)</span>" +
            '<span class="badge ' + (sr.clean ? "badge--ok" : "badge--deny") + '">' +
            (sr.clean ? "一致" : "漂移") +
            "</span>" +
            "</div>"
          );
        })
        .join("") +
      "</div>";

    var notesEl = byId("delta-env-notes");
    if (delta.envNotes.length > 0) {
      notesEl.hidden = false;
      notesEl.innerHTML =
        "<strong>运行环境演进差异（非剧本因果回归，如实披露）：</strong><ul>" +
        delta.envNotes
          .map(function (n) {
            return "<li>" + escapeHtml(n) + "</li>";
          })
          .join("") +
        "</ul>";
    } else {
      notesEl.hidden = true;
    }

    var driftsEl = byId("delta-drift-list");
    if (delta.drifts.length > 0) {
      driftsEl.hidden = false;
      driftsEl.innerHTML =
        "<strong>语义漂移清单（Drift List）：</strong><ul>" +
        delta.drifts
          .map(function (d) {
            return "<li>" + escapeHtml(d) + "</li>";
          })
          .join("") +
        "</ul>";
    } else {
      driftsEl.hidden = true;
    }
  }

  // ---------------------------------------------------------------------------
  // 2b. Six-Station Execution Timeline Bus (Time View + 4 Script Markers)
  // ---------------------------------------------------------------------------
  var PIPELINE_STATIONS = [
    {
      num: "01",
      key: "intent",
      name: "意图进",
      actor: "人类提交者 / 调用方",
      desc: "沿受控契约（GoldenPath / ServiceBinding）发起调用意图"
    },
    {
      num: "02",
      key: "proposal",
      name: "提案",
      actor: "Agent（零密钥）",
      desc: "在 Project 边界内产出结构化动作提案，不接触生产 Secret"
    },
    {
      num: "03",
      key: "gate",
      name: "Gate 判定",
      actor: "确定性 Gate（无 AI 判 AI）",
      desc: "顺序核验：① 快照新鲜度(≤10s) → ② 句柄/绑定活性 → ③ Cedar 纯 forbid 策略"
    },
    {
      num: "04",
      key: "approval",
      name: "审批",
      actor: "人类审批人（防自批 CEL）",
      desc: "职责分离批准高风险/跨项绑定；紧急置 Revoked 即刻进入不可逆终态"
    },
    {
      num: "05",
      key: "exec",
      name: "执行",
      actor: "无 Token Executor",
      desc: "进程内领短时 OBO 受限句柄(TTL≤5m)代为调用（可扩展指标门核验）"
    },
    {
      num: "06",
      key: "evidence",
      name: "Evidence 出",
      actor: "双边隔离审计",
      desc: "封存 URI、SHA-256 摘要与非机密 credentialRef，放行与拦截均留痕"
    }
  ];

  function findScriptByIdOrOrder(scriptId, fallbackOrder) {
    for (var i = 0; i < state.scripts.length; i++) {
      if (state.scripts[i] && state.scripts[i].id === scriptId) {
        return { script: state.scripts[i], idx: i };
      }
    }
    for (var j = 0; j < state.scripts.length; j++) {
      if (state.scripts[j] && state.scripts[j].executionOrder === fallbackOrder) {
        return { script: state.scripts[j], idx: j };
      }
    }
    return { script: null, idx: -1 };
  }

  function summarizeMeasuredMarker(script, freshnessCeiling) {
    if (!script) {
      return { codeTag: MISSING_TEXT, detail: MISSING_TEXT, passLabel: MISSING_TEXT, passCls: "badge" };
    }
    var events = Array.isArray(script.events) ? script.events : [];
    var denyEv = null;
    var allowEv = null;
    var staleAge = null;

    events.forEach(function (ev) {
      var g = ev.gate || {};
      if (ev.reasonCode === "SnapshotStale" && g.snapshotAgeSeconds !== null && g.snapshotAgeSeconds !== undefined && staleAge === null) {
        staleAge = g.snapshotAgeSeconds;
      }
      if (ev.httpStatus !== null && ev.httpStatus !== undefined) {
        if (g.decision === "Deny" && !denyEv) {
          denyEv = ev;
        } else if (g.decision === "Allow") {
          allowEv = ev;
        }
      }
    });

    var codeTag = MISSING_TEXT;
    var detail = "";
    if (denyEv && allowEv && script.id === "act6-controller-outage") {
      codeTag = "HTTP " + String(denyEv.httpStatus) + " " + fmtMissing(denyEv.reasonCode);
      detail =
        (staleAge !== null ? "实测快照年龄 " + String(staleAge) + "s > " + fmtMissing(freshnessCeiling) + "s 熔断；" : "") +
        "心跳恢复后回 HTTP " + String(allowEv.httpStatus) + " " + fmtMissing(allowEv.reasonCode);
    } else if (denyEv && allowEv) {
      codeTag = "HTTP " + String(denyEv.httpStatus) + " " + fmtMissing(denyEv.reasonCode);
      detail = "高危操作在 Gate 截停；同绑定允许操作仍 HTTP " + String(allowEv.httpStatus) + " " + fmtMissing(allowEv.reasonCode);
    } else if (denyEv) {
      codeTag = "HTTP " + String(denyEv.httpStatus) + " " + fmtMissing(denyEv.reasonCode);
      detail = "撤销前未过期旧句柄重放仍被实时截停，数据面零放行";
    } else if (allowEv) {
      codeTag = "HTTP " + String(allowEv.httpStatus) + " " + fmtMissing(allowEv.reasonCode);
      detail = "双边审批投影 bound=true → 短时 OBO 句柄走通六站并封存双边证据";
    } else {
      detail = fmtMissing(script.title);
    }

    return {
      codeTag: codeTag,
      detail: detail,
      passLabel: script.passed ? "PASS" : "FAIL",
      passCls: script.passed ? "badge--ok" : "badge--deny"
    };
  }

  function stationStatesForScript(scriptId) {
    if (scriptId === "act1-normal-invocation") {
      return {
        intent: { mod: "pass", tag: "已进入" },
        proposal: { mod: "pass", tag: "结构化提案" },
        gate: { mod: "pass", tag: "Gate 放行 200" },
        approval: { mod: "pass", tag: "Approved 投影" },
        exec: { mod: "pass", tag: "Executor 执行" },
        evidence: { mod: "pass", tag: "双边封存 ★" }
      };
    }
    if (scriptId === "act3-policy-tightening") {
      return {
        intent: { mod: "entered", tag: "已进入" },
        proposal: { mod: "entered", tag: "请求高危操作" },
        gate: { mod: "intercept", tag: "在此截停 · Cedar 403 ★" },
        approval: { mod: "steady", tag: "原绑定 Active" },
        exec: { mod: "blocked", tag: "高危操作未放行" },
        evidence: { mod: "sealed", tag: "拦截审计落盘" }
      };
    }
    if (scriptId === "act6-controller-outage") {
      return {
        intent: { mod: "entered", tag: "已进入" },
        proposal: { mod: "entered", tag: "发起调用" },
        gate: { mod: "intercept", tag: "新鲜度熔断 · 503 ★" },
        approval: { mod: "steady", tag: "原审批未变" },
        exec: { mod: "blocked", tag: "失联停手 / 恢复放行" },
        evidence: { mod: "sealed", tag: "快照年龄落盘" }
      };
    }
    if (scriptId === "act4-emergency-revocation") {
      return {
        intent: { mod: "entered", tag: "重放调用企图" },
        proposal: { mod: "entered", tag: "持撤销前旧令牌" },
        gate: { mod: "intercept", tag: "活性门拒放 · 403 ★" },
        approval: { mod: "revoked", tag: "紧急置 Revoked ★" },
        exec: { mod: "revoked", tag: "句柄失活拒签 ★" },
        evidence: { mod: "sealed", tag: "撤权审计落盘" }
      };
    }
    return {};
  }

  function renderPipelineBus(bundle, activeScript) {
    var container = byId("pipeline-bus");
    if (!container) {
      return;
    }
    var honesty = (bundle && bundle.honesty) || {};
    var freshness = honesty.snapshotFreshnessSeconds;
    var activeId = activeScript ? activeScript.id : "";
    var stMap = stationStatesForScript(activeId);

    var mNormal = findScriptByIdOrOrder("act1-normal-invocation", 1);
    var mTighten = findScriptByIdOrOrder("act3-policy-tightening", 2);
    var mOutage = findScriptByIdOrOrder("act6-controller-outage", 3);
    var mRevoke = findScriptByIdOrOrder("act4-emergency-revocation", 4);

    function buildMarkerButton(entry, shortName, stationAnchorLabel, extraCls) {
      var sc = entry.script;
      var idx = entry.idx;
      var isSelected = Boolean(sc && sc.id === activeId);
      var sum = summarizeMeasuredMarker(sc, freshness);
      var orderPrefix = sc ? "#" + fmtMissing(sc.executionOrder) + " " : "";
      var idAttr = sc ? ' id="bus-marker-' + escapeHtml(sc.id) + '" data-script-id="' + escapeHtml(sc.id) + '"' : "";
      return (
        '<button type="button" class="bus-marker ' + extraCls + (isSelected ? " bus-marker--active" : "") + '"' +
        idAttr +
        ' data-script-idx="' + String(idx) + '"' +
        ' aria-pressed="' + (isSelected ? "true" : "false") + '"' +
        (idx < 0 ? " disabled" : "") + ">" +
        '<span class="bus-marker__anchor">' + escapeHtml(stationAnchorLabel) + "</span>" +
        '<span class="bus-marker__head">' +
        '<span class="bus-marker__title">' + escapeHtml(orderPrefix + shortName) + "</span>" +
        '<span class="bus-marker__badges">' +
        '<span class="badge ' + (isSelected ? "badge--cyan" : "badge--ctrl") + '">' + escapeHtml(sum.codeTag) + "</span>" +
        '<span class="badge ' + sum.passCls + '">' + escapeHtml(sum.passLabel) + "</span>" +
        "</span>" +
        "</span>" +
        '<span class="bus-marker__desc">' + escapeHtml(sum.detail) + "</span>" +
        "</button>"
      );
    }

    var stationsHtml = PIPELINE_STATIONS.map(function (st, idx) {
      var stState = stMap[st.key] || { mod: "steady", tag: "待选剧本" };
      var pinHtml = "";
      if (st.key === "gate") {
        pinHtml =
          '<div class="bus-step__pins" aria-hidden="true">' +
          '<span class="bus-pin' + (activeId === "act6-controller-outage" ? " bus-pin--active" : "") + '">新鲜度站: #3 失联 503</span>' +
          '<span class="bus-pin' + (activeId === "act3-policy-tightening" ? " bus-pin--active" : "") + '">Gate 站: #2 收紧 403</span>' +
          '<span class="bus-pin' + (activeId === "act4-emergency-revocation" ? " bus-pin--active" : "") + '">活性站: #4 撤销 403</span>' +
          "</div>";
      } else if (st.key === "exec") {
        pinHtml =
          '<div class="bus-step__pins" aria-hidden="true">' +
          '<span class="bus-pin' + (activeId === "act4-emergency-revocation" ? " bus-pin--active" : "") + '">句柄站: #4 撤权拒签</span>' +
          "</div>";
      } else if (st.key === "evidence") {
        pinHtml =
          '<div class="bus-step__pins" aria-hidden="true">' +
          '<span class="bus-pin' + (activeId === "act1-normal-invocation" ? " bus-pin--active-ok" : "") + '">终点站: #1 全线走通</span>' +
          "</div>";
      }

      var arrowHtml =
        idx < PIPELINE_STATIONS.length - 1
          ? '<span class="bus-arrow' + (activeId === "act1-normal-invocation" ? " bus-arrow--pass" : "") + '" aria-hidden="true">→</span>'
          : "";

      return (
        '<li class="bus-step bus-step--' + stState.mod + '">' +
        '<div class="bus-step__card">' +
        '<div class="bus-step__top">' +
        '<span class="bus-step__num">站 ' + escapeHtml(st.num) + "</span>" +
        '<span class="bus-step__status">' + escapeHtml(stState.tag) + "</span>" +
        "</div>" +
        '<h3 class="bus-step__title">' + escapeHtml(st.name) + "</h3>" +
        '<div class="bus-step__actor">' + escapeHtml(st.actor) + "</div>" +
        '<p class="bus-step__desc">' + escapeHtml(st.desc) + "</p>" +
        pinHtml +
        "</div>" +
        arrowHtml +
        "</li>"
      );
    }).join("");

    container.innerHTML =
      '<div class="bus-full-rail" role="group" aria-label="全线走通剧本标注">' +
      buildMarkerButton(
        mNormal,
        "正常调用（全线走通）",
        "══► 全线走通挂点：站 01 意图进 → 站 02 提案 → 站 03 Gate 判定 → 站 04 审批 → 站 05 执行 → 站 06 Evidence 出",
        "bus-marker--full"
      ) +
      "</div>" +
      '<ol class="bus-track" aria-label="六站执行流水线">' +
      stationsHtml +
      "</ol>" +
      '<div class="bus-callouts" role="group" aria-label="线上拦截站位剧本标注">' +
      buildMarkerButton(
        mOutage,
        "controller 失联 503",
        "▲ 挂点：站 03 Gate 新鲜度站（快照超限 fail-closed）",
        "bus-marker--callout"
      ) +
      buildMarkerButton(
        mTighten,
        "收紧拦截",
        "▲ 挂点：站 03 Gate 站（Cedar 策略门局部 forbid）",
        "bus-marker--callout"
      ) +
      buildMarkerButton(
        mRevoke,
        "撤销 403",
        "▲ 挂点：站 05/03 句柄 / Gate 站（句柄失活 + 旧令牌重放拦截）",
        "bus-marker--callout"
      ) +
      "</div>";

    var markerBtns = container.querySelectorAll(".bus-marker[data-script-idx]");
    var orderedBtns = Array.prototype.slice.call(markerBtns).filter(function (b) {
      return !b.disabled;
    });
    orderedBtns.forEach(function (btn, bIdx) {
      btn.addEventListener("click", function () {
        var idx = Number(btn.getAttribute("data-script-idx"));
        var scId = btn.getAttribute("data-script-id") || "";
        if (idx >= 0) {
          selectScript(idx, false, scId);
        }
      });
      btn.addEventListener("keydown", function (e) {
        if (!orderedBtns.length) {
          return;
        }
        var targetBtn = null;
        if (e.key === "ArrowRight" || e.key === "ArrowDown") {
          targetBtn = orderedBtns[(bIdx + 1) % orderedBtns.length];
        } else if (e.key === "ArrowLeft" || e.key === "ArrowUp") {
          targetBtn = orderedBtns[(bIdx - 1 + orderedBtns.length) % orderedBtns.length];
        }
        if (targetBtn) {
          e.preventDefault();
          var nextIdx = Number(targetBtn.getAttribute("data-script-idx"));
          var nextScId = targetBtn.getAttribute("data-script-id") || "";
          if (nextIdx >= 0) {
            selectScript(nextIdx, false, nextScId);
          }
        }
      });
    });
  }

  // ---------------------------------------------------------------------------
  // 3. Environment Envelope Ring Diagram + Script Entity Highlighting
  // ---------------------------------------------------------------------------
  function isPassiveChange(changeText) {
    if (isMissing(changeText)) {
      return true;
    }
    var s = String(changeText);
    return s.indexOf("不变") !== -1 || s.indexOf("零改动") !== -1 || s.indexOf("仍为 Active") !== -1;
  }

  function renderEnvironmentEnvelope(bundle, activeScript) {
    var envelope = (bundle && bundle.environmentEnvelope) || {};
    var agentHome = envelope.agentHome || {};
    var pathContract = envelope.agentPathContract || {};
    var owners = Array.isArray(envelope.boundaryOwners) ? envelope.boundaryOwners : [];
    var gates = Array.isArray(envelope.gateMechanisms) ? envelope.gateMechanisms : [];
    var evLocs = Array.isArray(envelope.evidenceLocations) ? envelope.evidenceLocations : [];

    // Build lookup of entities active/changed in the currently selected script
    var activeEntityMap = {};
    var activeRoles = (activeScript && Array.isArray(activeScript.entities)) ? activeScript.entities : [];
    activeRoles.forEach(function (entityRole) {
      var shortKey = entityRole.kind + "/" + entityRole.name;
      activeEntityMap[shortKey] = entityRole;
    });

    // Center Agent Core
    var homeShort = fmtMissing(agentHome.kind) + "/" + fmtMissing(agentHome.name);
    var agentActive = Boolean(activeEntityMap[homeShort]);
    byId("env-agent-core").innerHTML =
      '<div class="env-card__kicker">CENTER · 被环境环抱的智能体</div>' +
      "<h3>Agent 核心居所与路径契约</h3>" +
      '<div class="agent-core-box">' +
      '<div><span class="kv-key">agentHome：</span><code>' +
      escapeHtml(fmtMissing(agentHome.kind) + ":" + fmtMissing(agentHome.namespace) + "/" + fmtMissing(agentHome.name)) +
      "</code></div>" +
      '<div><span class="kv-key">agentPathContract：</span><code>' +
      escapeHtml(fmtMissing(pathContract.kind) + ":" + fmtMissing(pathContract.namespace) + "/" + fmtMissing(pathContract.name)) +
      "</code></div>" +
      "</div>" +
      '<p class="env-card__sub" style="margin-top:10px;margin-bottom:0">' +
      "硬约束：Agent 自身零 Secret 读权限、零自审批权限、零直连生产句柄；所有跨边界动作必须穿过外环有形护栏。" +
      (agentActive ? " <span class=\"badge badge--cyan\">当前剧本在场</span>" : "") +
      "</p>";

    // 3 Boundary Owners (mapped into slots 0, 1, 2)
    [0, 1, 2].forEach(function (idx) {
      var slot = byId("env-owner-" + idx);
      if (!slot) {
        return;
      }
      var ownerItem = owners[idx];
      if (!ownerItem) {
        slot.className = "env-card env-card--owner";
        slot.innerHTML = '<div class="env-card__kicker">BOUNDARY OWNER</div><p>' + MISSING_TEXT + "</p>";
        return;
      }
      var entList = Array.isArray(ownerItem.entities) ? ownerItem.entities : [];
      var hasMutatedEntity = false;
      var chipsHtml = entList
        .map(function (entStr) {
          var matched = activeEntityMap[entStr];
          var mutated = matched && !isPassiveChange(matched.changeInScript);
          if (mutated) {
            hasMutatedEntity = true;
          }
          var cls = "entity-chip" + (matched ? " entity-chip--active" : "");
          var titleAttr = matched ? ' title="' + escapeHtml(matched.changeInScript) + '"' : "";
          return '<li class="' + cls + '"' + titleAttr + ">" + escapeHtml(entStr) + (mutated ? " ★" : "") + "</li>";
        })
        .join("");

      slot.className = "env-card env-card--owner" + (hasMutatedEntity ? " env-card--highlighted" : "");
      slot.innerHTML =
        '<div class="env-card__kicker">BOUNDARY OWNER · 边界归属</div>' +
        "<h3>" + escapeHtml(fmtMissing(ownerItem.boundary)) + "</h3>" +
        '<div class="env-card__sub">责任主体：<strong>' + escapeHtml(fmtMissing(ownerItem.owner)) + "</strong></div>" +
        '<ul class="entity-chip-list">' + chipsHtml + "</ul>";
    });

    // Execution Handle (Left Guardrail)
    byId("env-handle").innerHTML =
      '<div class="env-card__kicker">EXECUTION HANDLE · 受控执行句柄</div>' +
      "<h3>无 K8s Token Executor + 短时 OBO 委托</h3>" +
      "<p style=\"margin-bottom:0\">" + escapeHtml(fmtMissing(envelope.executionHandle)) + "</p>";

    // Gate Mechanisms (Right Guardrail)
    byId("env-gates").innerHTML =
      '<div class="env-card__kicker">DETERMINISTIC GATES · 确定性边界门禁</div>' +
      "<h3>Provider Gate 五步顺序裁决</h3>" +
      "<ol>" +
      (gates.length
        ? gates
            .map(function (g) {
              return "<li>" + escapeHtml(g) + "</li>";
            })
            .join("")
        : "<li>" + MISSING_TEXT + "</li>") +
      "</ol>";

    // Evidence Locations (Bottom Guardrail)
    byId("env-evidence").innerHTML =
      '<div class="env-card__kicker">BILATERAL EVIDENCE · 双边隔离证据落点</div>' +
      "<h3>物理隔离存储 + 非机密摘要交叉核验</h3>" +
      "<ul>" +
      (evLocs.length
        ? evLocs
            .map(function (loc) {
              return "<li>" + escapeHtml(loc) + "</li>";
            })
            .join("")
        : "<li>" + MISSING_TEXT + "</li>") +
      "</ul>";

    // Active Script Entity Changes Strip
    byId("active-script-tag").textContent = activeScript
      ? "#" + fmtMissing(activeScript.executionOrder) + " " + fmtMissing(activeScript.id)
      : MISSING_TEXT;

    byId("active-entities-list").innerHTML = activeRoles.length
      ? activeRoles
          .map(function (entityRole) {
            var passive = isPassiveChange(entityRole.changeInScript);
            var hint = ENTITY_PLAIN_HINTS[entityRole.kind] || "";
            return (
              '<div class="entity-role-item' + (passive ? " entity-role-item--passive" : "") + '">' +
              '<div class="entity-role-item__head">' +
              '<span class="entity-role-item__name">' +
              escapeHtml(fmtMissing(entityRole.kind) + ":" + fmtMissing(entityRole.namespace) + "/" + fmtMissing(entityRole.name)) +
              "</span>" +
              '<span class="badge ' + (passive ? "badge--cyan" : "badge--warn") + '">' +
              (passive ? "配置未改 / 行为受控" : "本剧本发生变更 ★") +
              "</span>" +
              "</div>" +
              '<div class="entity-role-item__role">' +
              escapeHtml(fmtMissing(entityRole.role)) +
              (hint ? "（" + escapeHtml(hint) + "）" : "") +
              "</div>" +
              '<p class="entity-role-item__change"><strong>剧本内变化：</strong>' +
              escapeHtml(fmtMissing(entityRole.changeInScript)) +
              "</p>" +
              "</div>"
            );
          })
          .join("")
      : "<p>" + MISSING_TEXT + "</p>";
  }

  // ---------------------------------------------------------------------------
  // 4. 4-Script Causal Timeline (Keyboard-Accessible Tabs + Event Chain)
  // ---------------------------------------------------------------------------
  function renderScriptTabs() {
    var tablist = byId("script-tablist");
    tablist.innerHTML = state.scripts
      .map(function (script, idx) {
        var selected = idx === state.selectedScriptIndex;
        var tabId = "script-tab-" + idx;
        return (
          '<button type="button" role="tab" class="script-tab" id="' + tabId + '"' +
          ' aria-controls="timeline-panel"' +
          ' aria-selected="' + (selected ? "true" : "false") + '"' +
          ' tabindex="' + (selected ? "0" : "-1") + '"' +
          ' data-script-idx="' + idx + '">' +
          '<span class="script-tab__top">' +
          '<span class="script-tab__id">#' + escapeHtml(fmtMissing(script.executionOrder)) + " · " + escapeHtml(fmtMissing(script.id)) + "</span>" +
          '<span class="badge ' + (script.passed ? "badge--ok" : "badge--deny") + '">' + (script.passed ? "PASS" : "FAIL") + "</span>" +
          "</span>" +
          '<span class="script-tab__title">' + escapeHtml(fmtMissing(script.title)) + "</span>" +
          "</button>"
        );
      })
      .join("");

    var buttons = tablist.querySelectorAll('[role="tab"]');
    buttons.forEach(function (btn) {
      btn.addEventListener("click", function () {
        var idx = Number(btn.getAttribute("data-script-idx"));
        selectScript(idx, false);
      });
      btn.addEventListener("keydown", function (e) {
        var total = state.scripts.length;
        if (!total) {
          return;
        }
        var curr = state.selectedScriptIndex;
        var next = null;
        if (e.key === "ArrowRight" || e.key === "ArrowDown") {
          next = (curr + 1) % total;
        } else if (e.key === "ArrowLeft" || e.key === "ArrowUp") {
          next = (curr - 1 + total) % total;
        } else if (e.key === "Home") {
          next = 0;
        } else if (e.key === "End") {
          next = total - 1;
        }
        if (next !== null) {
          e.preventDefault();
          selectScript(next, true);
        }
      });
    });
  }

  function gateBadgeClass(decision) {
    if (decision === "Allow") {
      return "badge--ok";
    }
    if (decision === "Deny") {
      return "badge--deny";
    }
    return "badge--ctrl";
  }

  function eventCardModifier(decision) {
    if (decision === "Allow") {
      return "event-card--allow";
    }
    if (decision === "Deny") {
      return "event-card--deny";
    }
    return "event-card--ctrl";
  }

  function renderTimeline(script) {
    var panel = byId("timeline-panel");
    panel.setAttribute("aria-labelledby", "script-tab-" + state.selectedScriptIndex);

    if (!script) {
      byId("script-title-text").textContent = MISSING_TEXT;
      byId("script-claim-text").textContent = MISSING_TEXT;
      byId("causal-events-list").innerHTML = "";
      return;
    }

    byId("script-order-badge").textContent = "执行序号 #" + fmtMissing(script.executionOrder) + " · " + fmtMissing(script.id);
    var passBadge = byId("script-pass-badge");
    passBadge.textContent = script.passed ? "PASSED" : "FAILED";
    passBadge.className = "badge " + (script.passed ? "badge--ok" : "badge--deny");
    byId("script-title-text").textContent = fmtMissing(script.title);
    byId("script-claim-text").textContent = fmtMissing(script.claim);

    var honesty = (state.bundle && state.bundle.honesty) || {};
    var events = Array.isArray(script.events) ? script.events : [];

    byId("causal-events-list").innerHTML = events
      .map(function (ev, evIdx) {
        var evEntity = ev.entity || {};
        var cfg = ev.configChange || {};
        var st = ev.statusChange || {};
        var gate = ev.gate || {};
        var evRef = ev.evidenceRef || {};

        var httpText =
          ev.httpStatus !== null && ev.httpStatus !== undefined
            ? "HTTP " + String(ev.httpStatus)
            : "控制面阶段（无数据面 HTTP）";
        var gateHttpText =
          gate.httpStatus !== null && gate.httpStatus !== undefined
            ? "HTTP " + String(gate.httpStatus)
            : "控制面判定";
        var rvText = isMissing(ev.resourceVersion) ? MISSING_TEXT : String(ev.resourceVersion);
        var stRvText = isMissing(st.resourceVersion) ? MISSING_TEXT : String(st.resourceVersion);
        var staleHtml = "";
        if (gate.snapshotAgeSeconds !== null && gate.snapshotAgeSeconds !== undefined) {
          staleHtml =
            '<div class="kv-line"><span class="kv-key">snapshotAgeSeconds：</span>' +
            '<span class="badge badge--deny">' +
            escapeHtml(String(gate.snapshotAgeSeconds) + "s > " + fmtMissing(honesty.snapshotFreshnessSeconds) + "s 阈值") +
            "</span></div>";
        }

        return (
          '<li class="event-card ' + eventCardModifier(gate.decision) + '">' +
          '<div class="event-head">' +
          '<div class="event-head__left">' +
          '<span class="phase-tag phase-tag--' + escapeHtml(fmtMissing(ev.phase)) + '">' +
          "#" + escapeHtml(fmtMissing(ev.index)) + " " + escapeHtml(fmtMissing(ev.phase)) +
          "</span>" +
          '<span class="badge ' + gateBadgeClass(gate.decision) + '">' +
          escapeHtml(fmtMissing(gate.decision)) + " · " + escapeHtml(httpText) + " · " + escapeHtml(fmtMissing(ev.reasonCode)) +
          "</span>" +
          '<span class="event-meta-text">actor: ' + escapeHtml(fmtMissing(ev.actor)) + "</span>" +
          "</div>" +
          '<div class="event-head__left">' +
          '<span class="event-meta-text">' + escapeHtml(fmtMissing(ev.timestamp)) + "</span>" +
          '<button type="button" class="btn-inline js-inspect-event" data-ev-idx="' + evIdx + '">检视事件 JSON</button>' +
          "</div>" +
          "</div>" +

          '<div class="event-summary">' + escapeHtml(fmtMissing(ev.summary)) + "</div>" +

          '<div class="causal-chain-grid">' +
          // Col 1: Entity + Config Change + Status Change
          '<div class="chain-step">' +
          '<div class="chain-step__label">1. 抽象实体配置与状态跃迁</div>' +
          '<div class="kv-line"><span class="kv-key">主角实体：</span><code>' +
          escapeHtml(fmtMissing(evEntity.kind) + ":" + fmtMissing(evEntity.namespace) + "/" + fmtMissing(evEntity.name)) +
          "</code></div>" +
          '<div class="kv-line"><span class="kv-key">resourceRef / rv：</span><code>' +
          escapeHtml(fmtMissing(ev.resourceRef)) + "</code> <span class=\"small-tag\">(rv: " + escapeHtml(rvText) + ")</span></div>" +
          '<div class="kv-line"><span class="kv-key">configChange (<code>' + escapeHtml(fmtMissing(cfg.field)) + "</code>)：</span><br>" +
          "<code>" + escapeHtml(fmtValue(cfg.before)) + '</code><span class="diff-arrow">→</span><code>' + escapeHtml(fmtValue(cfg.after)) + "</code>" +
          (!isMissing(cfg.note) ? '<div class="note-line">注：' + escapeHtml(cfg.note) + "</div>" : "") +
          "</div>" +
          '<div class="kv-line"><span class="kv-key">statusChange (<code>' + escapeHtml(fmtMissing(st.field)) + "</code> @ rv=" + escapeHtml(stRvText) + ")：</span><br>" +
          "<code>" + escapeHtml(fmtValue(st.before)) + '</code><span class="diff-arrow">→</span><code>' + escapeHtml(fmtValue(st.after)) + "</code>" +
          (!isMissing(st.note) ? '<div class="note-line">注：' + escapeHtml(st.note) + "</div>" : "") +
          "</div>" +
          "</div>" +

          // Col 2: Deterministic Gate Verdict
          '<div class="chain-step">' +
          '<div class="chain-step__label">2. Gate 确定性门禁裁决</div>' +
          '<div class="kv-line"><span class="kv-key">裁决结果：</span>' +
          '<span class="badge ' + gateBadgeClass(gate.decision) + '">' +
          escapeHtml(fmtMissing(gate.decision)) + " / " + escapeHtml(gateHttpText) + " / " + escapeHtml(fmtMissing(gate.reasonCode)) +
          "</span></div>" +
          staleHtml +
          '<div class="kv-line"><span class="kv-key">命中规则依据 (ruleBasis)：</span><br>' +
          escapeHtml(fmtMissing(gate.ruleBasis)) +
          "</div>" +
          '<div class="kv-line"><span class="kv-key">策略摘要 (policyDigest)：</span><br>' +
          '<code title="' + escapeHtml(fmtMissing(gate.policyDigest)) + '">' + escapeHtml(fmtMissing(gate.policyDigest)) + "</code>" +
          "</div>" +
          "</div>" +

          // Col 3: Agent External Behavior & Bilateral Evidence Ref
          '<div class="chain-step">' +
          '<div class="chain-step__label">3. Agent 外部行为与双边证据</div>' +
          '<div class="behavior-box"><strong>Agent 实测行为：</strong>' + escapeHtml(fmtMissing(ev.agentBehavior)) + "</div>" +
          '<div class="kv-line"><span class="kv-key">correlationId：</span><code>' + escapeHtml(fmtMissing(ev.correlationId || evRef.correlationId)) + "</code></div>" +
          '<div class="kv-line"><span class="kv-key">非机密句柄 (credentialRef)：</span><code>' + escapeHtml(fmtMissing(evRef.credentialRef)) + "</code></div>" +
          '<div class="kv-line"><span class="kv-key">Consumer 证据：</span><code>' + escapeHtml(fmtMissing(evRef.consumer)) + "</code></div>" +
          '<div class="kv-line"><span class="kv-key">Provider 审计：</span><code>' + escapeHtml(fmtMissing(evRef.provider)) + "</code></div>" +
          '<div class="kv-line"><span class="kv-key">providerEvidenceDigest：</span><code title="' +
          escapeHtml(fmtMissing(evRef.providerEvidenceDigest)) + '">' +
          escapeHtml(shortDigest(evRef.providerEvidenceDigest)) +
          "</code></div>" +
          "</div>" +
          "</div>" +
          "</li>"
        );
      })
      .join("");

    var inspectBtns = byId("causal-events-list").querySelectorAll(".js-inspect-event");
    inspectBtns.forEach(function (btn) {
      btn.addEventListener("click", function () {
        var evIdx = Number(btn.getAttribute("data-ev-idx"));
        openRawDrawerFor("event:" + evIdx);
      });
    });
  }

  // ---------------------------------------------------------------------------
  // 5. Security Probes & Raw JSON Inspector Drawer
  // ---------------------------------------------------------------------------
  function renderSecurityProbes(bundle) {
    var probes = (bundle && bundle.securityProbes) || {};
    var items = [
      {
        label: "防自批 Admission CEL (antiSelfApprovalBlocked)",
        val: isMissing(probes.antiSelfApprovalBlocked) ? MISSING_TEXT : (probes.antiSelfApprovalBlocked ? "true (已拦截)" : "false"),
        cls: probes.antiSelfApprovalBlocked === true ? "badge--ok" : "badge--warn"
      },
      {
        label: "无 Token 调 /internal/sync (syncNoTokenHttpStatus)",
        val: isMissing(probes.syncNoTokenHttpStatus) ? MISSING_TEXT : "HTTP " + String(probes.syncNoTokenHttpStatus),
        cls: probes.syncNoTokenHttpStatus === 401 ? "badge--ok" : "badge--warn"
      },
      {
        label: "错 Token 调 /internal/sync (syncWrongTokenHttpStatus)",
        val: isMissing(probes.syncWrongTokenHttpStatus) ? MISSING_TEXT : "HTTP " + String(probes.syncWrongTokenHttpStatus),
        cls: probes.syncWrongTokenHttpStatus === 401 ? "badge--ok" : "badge--warn"
      },
      {
        label: "rogue-prod 入站阻断 (networkPolicyRogueBlocked)",
        val: isMissing(probes.networkPolicyRogueBlocked)
          ? MISSING_TEXT + " (local 未演练)"
          : (probes.networkPolicyRogueBlocked ? "true (L3/L4 丢包阻断)" : "false"),
        cls: probes.networkPolicyRogueBlocked === true ? "badge--ok" : "badge--warn"
      },
      {
        label: "rogue-prod DNS 解析正常 (networkPolicyRogueDnsResolved)",
        val: isMissing(probes.networkPolicyRogueDnsResolved)
          ? MISSING_TEXT + " (local 未演练)"
          : (probes.networkPolicyRogueDnsResolved ? "true (排除 DNS 故障)" : "false"),
        cls: probes.networkPolicyRogueDnsResolved === true ? "badge--ok" : "badge--warn"
      }
    ];

    byId("security-probes-grid").innerHTML = items
      .map(function (it) {
        return (
          '<div class="probe-item">' +
          "<dt>" + escapeHtml(it.label) + "</dt>" +
          '<dd><span class="badge ' + it.cls + '">' + escapeHtml(it.val) + "</span></dd>" +
          "</div>"
        );
      })
      .join("");
  }

  function populateRawScopeOptions(script, selectedValue) {
    var sel = byId("raw-scope-select");
    var opts = [];
    if (script) {
      opts.push({
        value: "script",
        label: "当前剧本完整 JSON (" + fmtMissing(script.id) + ")"
      });
      (script.events || []).forEach(function (ev, idx) {
        opts.push({
          value: "event:" + idx,
          label: "事件 #" + fmtMissing(ev.index) + " [" + fmtMissing(ev.phase) + "] " + fmtMissing(ev.reasonCode)
        });
      });
    }
    opts.push({ value: "probes", label: "securityProbes + honesty + source" });
    opts.push({ value: "bundle", label: "完整 evidence-bundle.json" });

    sel.innerHTML = opts
      .map(function (o) {
        return '<option value="' + escapeHtml(o.value) + '">' + escapeHtml(o.label) + "</option>";
      })
      .join("");

    sel.value = selectedValue || "script";
    updateRawJsonView();
  }

  function updateRawJsonView() {
    var sel = byId("raw-scope-select");
    var val = sel.value || "script";
    var script = state.scripts[state.selectedScriptIndex] || null;
    var bundle = state.bundle || {};
    var payload = {};
    var badgeText = "当前剧本 JSON";

    if (val === "script" && script) {
      payload = script;
      badgeText = script.id + " JSON";
    } else if (val.indexOf("event:") === 0 && script) {
      var idx = Number(val.split(":")[1]);
      var ev = (script.events || [])[idx] || {};
      payload = ev;
      badgeText = script.id + " #ev" + fmtMissing(ev.index) + " JSON";
    } else if (val === "probes") {
      payload = {
        source: bundle.source,
        honesty: bundle.honesty,
        securityProbes: bundle.securityProbes
      };
      badgeText = "securityProbes & honesty JSON";
    } else {
      payload = bundle;
      badgeText = "完整 evidence-bundle.json";
    }

    byId("raw-drawer-current-label").textContent = badgeText;
    byId("raw-json-code").textContent = JSON.stringify(payload, null, 2);
  }

  function openRawDrawerFor(scopeValue) {
    var script = state.scripts[state.selectedScriptIndex] || null;
    populateRawScopeOptions(script, scopeValue);
    var drawer = byId("raw-json-drawer");
    drawer.open = true;
    drawer.scrollIntoView({ behavior: "smooth", block: "nearest" });
  }

  function selectScript(index, focusTab, focusBusScriptId) {
    if (index < 0 || index >= state.scripts.length) {
      return;
    }
    state.selectedScriptIndex = index;
    var tablist = byId("script-tablist");
    var tabs = tablist.querySelectorAll('[role="tab"]');
    tabs.forEach(function (tab, idx) {
      var active = idx === index;
      tab.setAttribute("aria-selected", active ? "true" : "false");
      tab.setAttribute("tabindex", active ? "0" : "-1");
      if (active && focusTab) {
        tab.focus();
      }
    });

    var script = state.scripts[index];
    renderPipelineBus(state.bundle, script);
    if (focusBusScriptId) {
      var busBtn = byId("bus-marker-" + focusBusScriptId);
      if (busBtn && typeof busBtn.focus === "function") {
        busBtn.focus({ preventScroll: true });
      }
    }
    renderEnvironmentEnvelope(state.bundle, script);
    renderTimeline(script);
    populateRawScopeOptions(script, "script");
  }

  // ---------------------------------------------------------------------------
  // 8. Stage 3 Live Pulse & Controlled Trigger Console (Hidden in Visitor Mode)
  // ---------------------------------------------------------------------------
  var CORE_CRD_KEYS = [
    "agentdefinitions",
    "approvals",
    "evidencebundles",
    "goldenpaths",
    "pathruns",
    "resourcebindings",
    "tooladapters",
    "toolgrants",
    "triggers"
  ];
  var EXT_CRD_KEYS = ["servicebindings", "servicebindingapprovals"];

  var liveRuntime = {
    active: false,
    mounted: false,
    pulseUrl: "./api/pulse",
    pollTimer: null,
    consecutiveFailures: 0,
    postInFlight: false,
    reloadInFlight: false,
    prevActionState: "idle",
    prevActionName: null
  };

  function resolvePulseUrl() {
    var liveFlag = window.__DEMO_LIVE__;
    if (liveFlag && typeof liveFlag === "object" && liveFlag.pulseUrl) {
      return String(liveFlag.pulseUrl);
    }
    return "./api/pulse";
  }

  function resolveActionUrl(actionName) {
    var pUrl = liveRuntime.pulseUrl;
    if (pUrl.indexOf("/api/pulse") !== -1) {
      return pUrl.replace(/\/api\/pulse$/, "/api/actions/" + actionName);
    }
    return "./api/actions/" + actionName;
  }

  function fetchPulseOnce(url, timeoutMs) {
    var abortCtrl = typeof AbortController !== "undefined" ? new AbortController() : null;
    var timer = abortCtrl
      ? setTimeout(function () {
          abortCtrl.abort();
        }, timeoutMs || 2500)
      : null;

    return fetch(url, {
      method: "GET",
      cache: "no-store",
      headers: { Accept: "application/json" },
      signal: abortCtrl ? abortCtrl.signal : undefined
    })
      .then(function (resp) {
        if (timer) {
          clearTimeout(timer);
        }
        if (!resp.ok) {
          return null;
        }
        var ctype = resp.headers.get("Content-Type") || "";
        if (ctype.indexOf("json") === -1) {
          return null;
        }
        return resp.json();
      })
      .then(function (pulseDoc) {
        if (!pulseDoc || pulseDoc.live !== true) {
          return null;
        }
        return pulseDoc;
      })
      .catch(function () {
        if (timer) {
          clearTimeout(timer);
        }
        return null;
      });
  }

  function fmtNullableNum(val, suffix, digits) {
    if (val === null || val === undefined || typeof val !== "number" || isNaN(val)) {
      return "null";
    }
    var numStr = typeof digits === "number" ? val.toFixed(digits) : String(val);
    return numStr + (suffix || "");
  }

  function fmtNullableStr(val) {
    if (val === null || val === undefined || val === "") {
      return "null";
    }
    return String(val);
  }

  function applyLiveModeHonestyCopy() {
    var subtitleEl = byId("honesty-subtitle");
    if (subtitleEl) {
      subtitleEl.innerHTML =
        "Live 台（仅 tailnet）：脉搏实时取自集群，写接口仅白名单三动作（证据包取自 <code>data/evidence-bundle.json</code>）";
    }
    var footerNoteEl = byId("footer-mode-note");
    if (footerNoteEl) {
      footerNoteEl.innerHTML =
        "说明：<strong>Live 台（仅 tailnet）：实时集群脉搏 + 白名单三写动作</strong>（<code>GET /api/pulse</code> 实时采集集群状态，证据包实时读盘 <code>data/evidence-bundle.json</code>，写接口仅限单锁串行的白名单三动作；公网访客版保持 CI 真 k3d 证据回放，零写接口）。";
    }
  }

  function mountLiveConsoleSkeleton() {
    if (liveRuntime.mounted) {
      return;
    }
    applyLiveModeHonestyCopy();
    var slot = byId("live-console-slot");
    if (!slot) {
      return;
    }

    slot.innerHTML =
      '<div class="live-bar__inner">' +
      '<div class="live-bar__head">' +
      '<div class="live-bar__title">' +
      '<span class="badge badge--cyan"><span id="live-dot" class="live-dot" aria-hidden="true"></span>LIVE · 集群实时脉搏</span>' +
      '<span class="honesty-bar__subtitle">仅 Tailscale tailnet → loopback (<code>127.0.0.1</code>) 可达</span>' +
      "</div>" +
      '<div class="live-bar__meta">' +
      '<span id="live-poll-state">轮询 3s</span>' +
      '<span aria-hidden="true">·</span>' +
      '<span>checkedAt: <code id="live-checked-at">—</code></span>' +
      '<button type="button" id="btn-live-reconnect" class="btn-inline" hidden>重连脉搏</button>' +
      "</div>" +
      "</div>" +

      '<dl class="live-pulse-grid" aria-live="polite">' +
      '<div class="live-metric" id="live-card-readyz">' +
      "<dt>Provider Gate 快照 (/readyz)</dt>" +
      '<dd id="live-val-readyz">—</dd>' +
      "</div>" +
      '<div class="live-metric" id="live-card-ctrl">' +
      "<dt>同步桥副本 (binding-controller)</dt>" +
      '<dd id="live-val-ctrl">—</dd>' +
      "</div>" +
      '<div class="live-metric">' +
      "<dt>活跃 CR 摘要 (9 核心 + 2 扩展)</dt>" +
      '<dd id="live-val-crs">—</dd>' +
      "</div>" +
      '<div class="live-metric">' +
      "<dt>当前磁盘 Bundle Verdict</dt>" +
      '<dd id="live-val-verdict">—</dd>' +
      "</div>" +
      '<div class="live-metric">' +
      "<dt>Bundle generatedAt</dt>" +
      '<dd id="live-val-gen">—</dd>' +
      "</div>" +
      "</dl>" +

      '<details class="live-cr-details" id="live-cr-details">' +
      '<summary id="live-cr-summary">展开查看 9 核心 (.envkernel.io) + 2 扩展 (.collab.envkernel.io) CR 逐项实时计数</summary>' +
      '<div class="live-cr-chips" id="live-cr-chips"></div>' +
      "</details>" +

      '<details class="live-errors" id="live-errors-box" hidden>' +
      '<summary id="live-errors-summary">脉搏采集缺失项说明（null 字段原因）</summary>' +
      '<ul id="live-errors-list"></ul>' +
      "</details>" +

      '<div class="live-trigger-row">' +
      '<div class="live-btn-group" role="group" aria-label="受控集群演练触发按钮">' +
      '<button type="button" id="btn-live-rerun" class="btn-live">整轮重跑 4 剧本</button>' +
      '<button type="button" id="btn-live-stop" class="btn-live btn-live--warn">停 controller 看熔断</button>' +
      '<button type="button" id="btn-live-start" class="btn-live btn-live--ok">恢复 controller</button>' +
      "</div>" +
      '<p class="live-honest-note">' +
      "如实标注：一键重跑为<strong>整轮重跑</strong> <code>run.sh --cluster</code>（act1→act3→act6→act4，结束后恢复 controller=1） · " +
      "剧本 4 <strong>撤销（Revoked）为不可逆终态</strong>，单剧本不可任意重入 · " +
      "写接口固定参数白名单，<strong>仅 tailnet 内可达</strong>。" +
      "</p>" +
      "</div>" +

      '<div class="live-action-box" id="live-action-box" aria-live="polite">' +
      '<div class="live-action-head">' +
      '<div class="live-action-meta">' +
      '<span>动作状态：</span><span id="live-act-badge" class="badge">idle</span>' +
      '<span id="live-act-detail">当前无运行中动作</span>' +
      "</div>" +
      '<span id="live-feedback" class="live-feedback"></span>' +
      "</div>" +
      '<details class="live-log-drawer" id="live-log-drawer" hidden>' +
      '<summary id="live-log-summary">展开 / 收起动作实时日志尾部（上限 8 KiB）</summary>' +
      '<pre class="live-log-pre" id="live-log-pre"></pre>' +
      "</details>" +
      "</div>" +
      "</div>";

    slot.hidden = false;
    slot.removeAttribute("aria-hidden");
    liveRuntime.mounted = true;

    byId("btn-live-rerun").addEventListener("click", function () {
      triggerLiveAction("rerun");
    });
    byId("btn-live-stop").addEventListener("click", function () {
      triggerLiveAction("controller-stop");
    });
    byId("btn-live-start").addEventListener("click", function () {
      triggerLiveAction("controller-start");
    });
    byId("btn-live-reconnect").addEventListener("click", function () {
      liveRuntime.consecutiveFailures = 0;
      byId("btn-live-reconnect").hidden = true;
      pollLiveCycle();
    });
  }

  function setTriggerButtonsDisabled(disabled) {
    ["btn-live-rerun", "btn-live-stop", "btn-live-start"].forEach(function (btnId) {
      var el = byId(btnId);
      if (el) {
        el.disabled = Boolean(disabled);
      }
    });
    var actBox = byId("live-action-box");
    if (actBox) {
      actBox.setAttribute("aria-busy", disabled ? "true" : "false");
    }
  }

  function renderLiveActionState(pAct) {
    if (!liveRuntime.mounted || !pAct) {
      return;
    }
    var actState = pAct.state || "idle";
    var actName = pAct.action || null;
    var isRunning = actState === "running" || liveRuntime.postInFlight;
    setTriggerButtonsDisabled(isRunning);

    var badge = byId("live-act-badge");
    badge.textContent = actName ? actState + " · " + actName : actState;
    if (actState === "running") {
      badge.className = "badge badge--warn";
    } else if (actState === "done") {
      badge.className = "badge badge--ok";
    } else if (actState === "failed") {
      badge.className = "badge badge--deny";
    } else {
      badge.className = "badge";
    }

    var parts = [];
    if (pAct.startedAt) {
      parts.push("startedAt=" + pAct.startedAt);
    }
    if (pAct.finishedAt) {
      parts.push("finishedAt=" + pAct.finishedAt);
    }
    if (pAct.exitCode !== null && pAct.exitCode !== undefined) {
      parts.push("exitCode=" + String(pAct.exitCode));
    }
    byId("live-act-detail").textContent = parts.length ? parts.join(" · ") : "空闲（单锁串行就绪）";

    var logDrawer = byId("live-log-drawer");
    var logPre = byId("live-log-pre");
    var logText = pAct.logTail || "";
    if (logText || actState === "running" || actState === "failed") {
      logDrawer.hidden = false;
      logPre.textContent = logText || "（等待子进程输出…）";
      if (actState === "running" && liveRuntime.prevActionState !== "running") {
        logDrawer.open = true;
      }
      if (actState === "failed" && liveRuntime.prevActionState === "running") {
        logDrawer.open = true;
      }
      if (actState === "running") {
        logPre.scrollTop = logPre.scrollHeight;
      }
    } else {
      logDrawer.hidden = true;
      logPre.textContent = "";
    }

    var rerunJustCompleted =
      liveRuntime.prevActionState === "running" &&
      actState === "done" &&
      (actName === "rerun" || liveRuntime.prevActionName === "rerun") &&
      pAct.exitCode === 0;

    liveRuntime.prevActionState = actState;
    liveRuntime.prevActionName = actName;

    if (rerunJustCompleted) {
      refreshBundlesAfterRerun("整轮重跑完成，正在自动重新拉取 evidence-bundle.json 刷新 Run Delta 与剧本区…");
    }
  }

  function renderLivePulse(pulseDoc) {
    mountLiveConsoleSkeleton();
    window.__DEMO_LIVE_STATE__ = pulseDoc;

    byId("live-checked-at").textContent = fmtNullableStr(pulseDoc.checkedAt);

    var dot = byId("live-dot");
    var readyCard = byId("live-card-readyz");
    var readyVal = byId("live-val-readyz");
    var ageText = fmtNullableNum(pulseDoc.snapshotAgeSeconds, "s", 2);
    var ceilingText =
      pulseDoc.maxSyncStalenessSeconds !== null && pulseDoc.maxSyncStalenessSeconds !== undefined
        ? String(pulseDoc.maxSyncStalenessSeconds) + "s"
        : "10s";

    if (pulseDoc.ready === true) {
      dot.className = "live-dot";
      readyCard.className = "live-metric live-metric--ok";
      readyVal.innerHTML =
        '<span class="badge badge--ok">READY · ' + escapeHtml(fmtNullableStr(pulseDoc.reason)) + "</span> " +
        escapeHtml(ageText) +
        '<span class="live-metric__sub">新鲜度上限 ' + escapeHtml(ceilingText) +
        (pulseDoc.lastSequence !== null && pulseDoc.lastSequence !== undefined
          ? " · seq=" + escapeHtml(String(pulseDoc.lastSequence))
          : "") +
        "</span>";
    } else if (pulseDoc.ready === false) {
      dot.className = "live-dot live-dot--stale";
      readyCard.className = "live-metric live-metric--stale";
      readyVal.innerHTML =
        '<span class="badge badge--deny">503 · ' + escapeHtml(fmtNullableStr(pulseDoc.reason)) + "</span> " +
        escapeHtml(ageText) +
        '<span class="live-metric__sub">超过 ' + escapeHtml(ceilingText) + " → Gate fail-closed 熔断拦截中</span>";
    } else {
      dot.className = "live-dot live-dot--warn";
      readyCard.className = "live-metric";
      readyVal.innerHTML =
        '<span class="badge badge--warn">null</span> age=' + escapeHtml(ageText) +
        '<span class="live-metric__sub">reason=' + escapeHtml(fmtNullableStr(pulseDoc.reason)) + "（详见告警）</span>";
    }

    // Controller replicas
    var pCtrl = pulseDoc.controller;
    var ctrlCard = byId("live-card-ctrl");
    var ctrlVal = byId("live-val-ctrl");
    if (!pCtrl) {
      ctrlCard.className = "live-metric";
      ctrlVal.innerHTML = '<span class="badge badge--warn">null</span><span class="live-metric__sub">Deployment 暂不可读</span>';
    } else {
      var healthyCtrl = pCtrl.desired > 0 && pCtrl.ready === pCtrl.desired;
      var stoppedCtrl = pCtrl.desired === 0;
      ctrlCard.className = "live-metric " + (healthyCtrl ? "live-metric--ok" : (stoppedCtrl ? "live-metric--stale" : ""));
      var ctrlBadgeCls = healthyCtrl ? "badge--ok" : (stoppedCtrl ? "badge--deny" : "badge--warn");
      ctrlVal.innerHTML =
        '<span class="badge ' + ctrlBadgeCls + '">' +
        escapeHtml(String(pCtrl.ready) + " / " + String(pCtrl.desired) + " Ready") +
        "</span>" +
        '<span class="live-metric__sub">' +
        escapeHtml(fmtNullableStr(pCtrl.namespace) + "/" + fmtNullableStr(pCtrl.name)) +
        (stoppedCtrl ? "（replicas=0 停机演练中）" : "") +
        "</span>";
    }

    // 9 Core + 2 Extension CR active counts
    var pRes = pulseDoc.resources || {};
    var coreTotal = 0;
    var coreValid = 0;
    CORE_CRD_KEYS.forEach(function (k) {
      if (typeof pRes[k] === "number") {
        coreTotal += pRes[k];
        coreValid += 1;
      }
    });
    var extTotal = 0;
    var extValid = 0;
    EXT_CRD_KEYS.forEach(function (k) {
      if (typeof pRes[k] === "number") {
        extTotal += pRes[k];
        extValid += 1;
      }
    });
    var sbCount = typeof pRes.servicebindings === "number" ? String(pRes.servicebindings) : "null";
    var sbaCount = typeof pRes.servicebindingapprovals === "number" ? String(pRes.servicebindingapprovals) : "null";
    byId("live-val-crs").innerHTML =
      "核心 " + (coreValid > 0 ? escapeHtml(String(coreTotal)) : "null") +
      " · 扩展 " + (extValid > 0 ? escapeHtml(String(extTotal)) : "null") +
      '<span class="live-metric__sub">9 核心(' + escapeHtml(String(coreValid)) + "/9 可读) · SB=" +
      escapeHtml(sbCount) + " SBA=" + escapeHtml(sbaCount) + "</span>";

    var allKeys = CORE_CRD_KEYS.concat(EXT_CRD_KEYS);
    byId("live-cr-chips").innerHTML = allKeys
      .map(function (k) {
        var v = pRes[k];
        var isNull = v === null || v === undefined;
        var groupTag = EXT_CRD_KEYS.indexOf(k) !== -1 ? ".collab" : ".kernel";
        return (
          '<span class="live-cr-chip' + (isNull ? " live-cr-chip--null" : "") + '">' +
          escapeHtml(k) + " (" + groupTag + "): <strong>" + escapeHtml(isNull ? "null" : String(v)) + "</strong></span>"
        );
      })
      .join("");

    // Bundle summary
    var pBun = pulseDoc.bundle;
    if (!pBun) {
      byId("live-val-verdict").innerHTML = '<span class="badge badge--warn">null</span><span class="live-metric__sub">bundle 文件不可读</span>';
      byId("live-val-gen").innerHTML = 'null<span class="live-metric__sub">commit: null</span>';
    } else {
      var passText = pBun.passed === true ? "PASSED" : (pBun.passed === false ? "FAILED" : "null");
      var passCls = pBun.passed === true ? "badge--ok" : (pBun.passed === false ? "badge--deny" : "badge--warn");
      var ratio =
        pBun.passedScripts !== null && pBun.passedScripts !== undefined &&
        pBun.totalScripts !== null && pBun.totalScripts !== undefined
          ? String(pBun.passedScripts) + "/" + String(pBun.totalScripts)
          : "null";
      byId("live-val-verdict").innerHTML =
        '<span class="badge ' + passCls + '">' + escapeHtml(ratio + " " + passText) + "</span>" +
        '<span class="live-metric__sub">events=' +
        escapeHtml(pBun.totalEvents !== null && pBun.totalEvents !== undefined ? String(pBun.totalEvents) : "null") +
        " · mode=" + escapeHtml(fmtNullableStr(pBun.mode)) + "</span>";
      byId("live-val-gen").innerHTML =
        escapeHtml(fmtNullableStr(pBun.generatedAt)) +
        '<span class="live-metric__sub">commit: ' + escapeHtml(fmtNullableStr(pBun.commit)) + "</span>";
    }

    // Errors list (honest null explanations)
    var errArr = Array.isArray(pulseDoc.errors) ? pulseDoc.errors : [];
    var errBox = byId("live-errors-box");
    if (errArr.length > 0) {
      errBox.hidden = false;
      byId("live-errors-summary").textContent = "脉搏采集告警（" + String(errArr.length) + " 项返回 null，不编造默认值）";
      byId("live-errors-list").innerHTML = errArr
        .map(function (msg) {
          return "<li>" + escapeHtml(String(msg)) + "</li>";
        })
        .join("");
    } else {
      errBox.hidden = true;
      byId("live-errors-list").innerHTML = "";
    }

    // Render action state & auto-refresh page bundles if on-disk generatedAt moved forward.
    renderLiveActionState(pulseDoc.action || { state: "idle" });

    var loadedGen = state.bundle && state.bundle.generatedAt;
    if (
      pBun &&
      pBun.generatedAt &&
      loadedGen &&
      pBun.generatedAt !== loadedGen &&
      (!pulseDoc.action || pulseDoc.action.state !== "running")
    ) {
      refreshBundlesAfterRerun("检测到磁盘新 Bundle (" + pBun.generatedAt + ")，已同步刷新页面…");
    }
  }

  function scheduleNextLivePoll(delayMs) {
    if (liveRuntime.pollTimer) {
      clearTimeout(liveRuntime.pollTimer);
      liveRuntime.pollTimer = null;
    }
    liveRuntime.pollTimer = setTimeout(pollLiveCycle, delayMs);
  }

  function pollLiveCycle() {
    fetchPulseOnce(liveRuntime.pulseUrl, 4500).then(function (pulseDoc) {
      if (pulseDoc) {
        liveRuntime.consecutiveFailures = 0;
        renderLivePulse(pulseDoc);
        var isRunning = pulseDoc.action && pulseDoc.action.state === "running";
        var pollLabel = byId("live-poll-state");
        if (pollLabel) {
          pollLabel.textContent = isRunning ? "动作执行中 · 1.5s 轮询" : "每 3s 轮询";
        }
        var reconnBtn = byId("btn-live-reconnect");
        if (reconnBtn) {
          reconnBtn.hidden = true;
        }
        scheduleNextLivePoll(isRunning ? 1500 : 3000);
        return;
      }

      // Subsequent poll failure after Live console was already mounted: backoff then stop.
      liveRuntime.consecutiveFailures += 1;
      var pollEl = byId("live-poll-state");
      if (liveRuntime.consecutiveFailures >= 4) {
        if (pollEl) {
          pollEl.textContent = "脉搏失联 · 已停止自动轮询";
        }
        var btn = byId("btn-live-reconnect");
        if (btn) {
          btn.hidden = false;
        }
        return;
      }
      var backoffMs = 3000 * Math.pow(2, liveRuntime.consecutiveFailures);
      if (pollEl) {
        pollEl.textContent = "脉搏暂不可达 · " + String(Math.round(backoffMs / 1000)) + "s 后降频重试";
      }
      scheduleNextLivePoll(backoffMs);
    });
  }

  function triggerLiveAction(actionName) {
    if (liveRuntime.postInFlight) {
      return;
    }
    var fb = byId("live-feedback");
    liveRuntime.postInFlight = true;
    setTriggerButtonsDisabled(true);
    if (fb) {
      fb.textContent = "正在请求 POST /api/actions/" + actionName + " …";
    }

    fetch(resolveActionUrl(actionName), {
      method: "POST",
      cache: "no-store",
      headers: { Accept: "application/json" }
    })
      .then(function (resp) {
        return resp
          .json()
          .catch(function () {
            return {};
          })
          .then(function (payload) {
            return { status: resp.status, ok: resp.ok, payload: payload };
          });
      })
      .then(function (res) {
        liveRuntime.postInFlight = false;
        if (res.status === 409) {
          if (fb) {
            fb.textContent = "HTTP 409 忙碌拒绝：已有串行动作正在运行，请等待完成后再触发";
          }
          if (res.payload && res.payload.status) {
            renderLiveActionState(res.payload.status);
          }
          scheduleNextLivePoll(1000);
          return;
        }
        if (!res.ok) {
          setTriggerButtonsDisabled(false);
          if (fb) {
            fb.textContent =
              "触发失败 (HTTP " + String(res.status) + "): " +
              (res.payload && res.payload.error ? res.payload.error : "unknown error");
          }
          return;
        }
        if (fb) {
          fb.textContent = "已启动 " + actionName + "（串行锁已占用）";
        }
        renderLiveActionState(res.payload);
        var drawer = byId("live-log-drawer");
        if (drawer) {
          drawer.hidden = false;
          drawer.open = true;
        }
        scheduleNextLivePoll(600);
      })
      .catch(function (err) {
        liveRuntime.postInFlight = false;
        setTriggerButtonsDisabled(false);
        if (fb) {
          fb.textContent = "网络异常: " + (err && err.message ? err.message : String(err));
        }
      });
  }

  function probeStage3LiveOptional() {
    if (window.__DEMO_LIVE__ === false) {
      return Promise.resolve(null);
    }
    liveRuntime.pulseUrl = resolvePulseUrl();
    return fetchPulseOnce(liveRuntime.pulseUrl, 2000).then(function (pulseDoc) {
      if (!pulseDoc) {
        // Visitor static edition: `/api/pulse` absent or non-live.
        // Keep `#live-console-slot` hidden (`aria-hidden="true"`) and stop immediately (0 retries).
        return null;
      }
      liveRuntime.active = true;
      renderLivePulse(pulseDoc);
      var isRunning = pulseDoc.action && pulseDoc.action.state === "running";
      scheduleNextLivePoll(isRunning ? 1500 : 3000);
      return pulseDoc;
    });
  }

  // ---------------------------------------------------------------------------
  // Bootstrap & Reusable Bundle Loader (Shared by Visitor Boot & Post-Rerun Refresh)
  // ---------------------------------------------------------------------------
  function initCopyAndScopeHandlers() {
    var sel = byId("raw-scope-select");
    sel.addEventListener("change", function () {
      updateRawJsonView();
    });

    var copyBtn = byId("raw-copy-btn");
    var statusEl = byId("raw-copy-status");
    copyBtn.addEventListener("click", function () {
      var text = byId("raw-json-code").textContent || "";
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(
          function () {
            statusEl.textContent = "已复制";
            setTimeout(function () {
              statusEl.textContent = "";
            }, 1800);
          },
          function () {
            statusEl.textContent = "请手动选择复制";
          }
        );
      } else {
        statusEl.textContent = "请手动选择复制";
      }
    });
  }

  function fetchJsonOrNull(url, bypassCache) {
    var opts = { headers: { Accept: "application/json" } };
    if (bypassCache) {
      opts.cache = "no-store";
    }
    return fetch(url, opts).then(function (resp) {
      if (!resp.ok) {
        throw new Error("HTTP " + resp.status + " loading " + url);
      }
      return resp.json();
    });
  }

  function loadAndRenderBundles(preserveSelection, bypassCache) {
    var prevIdx = preserveSelection ? state.selectedScriptIndex : 0;
    var pCurr = fetchJsonOrNull(EVIDENCE_URL, bypassCache);
    var pBase = fetchJsonOrNull(BASELINE_URL, bypassCache).catch(function () {
      return null;
    });

    return Promise.all([pCurr, pBase]).then(function (pair) {
      var bundle = pair[0];
      var baseBundle = pair[1];
      var errBox = byId("load-error");
      if (errBox) {
        errBox.hidden = true;
      }
      state.bundle = bundle;
      state.baseline = baseBundle;
      state.scripts = Array.isArray(bundle.scripts)
        ? bundle.scripts.slice().sort(function (a, b) {
            return (a.executionOrder || 0) - (b.executionOrder || 0);
          })
        : [];
      var targetIdx = prevIdx >= 0 && prevIdx < state.scripts.length ? prevIdx : 0;
      state.selectedScriptIndex = targetIdx;

      renderHonestyBar(bundle);
      renderVerdictAndQuestions(bundle);
      renderRunDelta(baseBundle, bundle);
      renderSecurityProbes(bundle);
      renderScriptTabs();
      selectScript(targetIdx, false);
      return bundle;
    });
  }

  function refreshBundlesAfterRerun(noticeText) {
    if (liveRuntime.reloadInFlight) {
      return;
    }
    liveRuntime.reloadInFlight = true;
    var fb = byId("live-feedback");
    if (fb && noticeText) {
      fb.textContent = noticeText;
    }
    loadAndRenderBundles(true, true)
      .then(function (bundle) {
        liveRuntime.reloadInFlight = false;
        if (fb) {
          fb.textContent = "已重拉新 Bundle (" + fmtMissing(bundle && bundle.generatedAt) + ") 并刷新 Run Delta 与 4 剧本区";
        }
      })
      .catch(function (err) {
        liveRuntime.reloadInFlight = false;
        if (fb) {
          fb.textContent = "重拉新 Bundle 失败: " + (err && err.message ? err.message : String(err));
        }
      });
  }

  function boot() {
    initCopyAndScopeHandlers();
    probeStage3LiveOptional();

    loadAndRenderBundles(false, false).catch(function (err) {
      var errBox = byId("load-error");
      errBox.hidden = false;
      errBox.textContent =
        "加载证据包失败（请先运行 ./scripts/build-demo-site.sh 并通过本地 HTTP 服务访问 dist/demo-site/）：" +
        (err && err.message ? err.message : String(err));
    });
  }

  // Export pure helpers for testing and Stage 3 extension hooks.
  window.EnvKernelDemo = {
    BUNDLE_FIELD_PATHS: BUNDLE_FIELD_PATHS,
    computeRunDelta: computeRunDelta,
    probeStage3LiveOptional: probeStage3LiveOptional
  };

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", boot);
  } else {
    boot();
  }
})();
