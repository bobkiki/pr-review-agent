(function () {
  "use strict";

  const EVENT_TYPES = [
    "thinking",
    "tool_call",
    "tool_result",
    "final_review",
    "token_usage",
    "error",
    "status",
    "done",
  ];
  const MAX_CACHE_EVENTS = 1000;

  const $ = (id) => document.getElementById(id);

  const state = {
    selectedId: null,
    eventSource: null,
    events: [],
    seenIds: new Set(),
    detail: null,
    tasks: [],
  };

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function fmtNumber(n) {
    return Number(n || 0).toLocaleString("zh-CN");
  }

  function fmtCost(n) {
    return "¥" + Number(n || 0).toFixed(4);
  }

  function fmtDuration(ms) {
    const v = Number(ms || 0);
    if (v <= 0) return "-";
    if (v < 1000) return v + "ms";
    return (v / 1000).toFixed(2) + "s";
  }

  function fmtTime(value) {
    if (!value) return "-";
    const d = new Date(value);
    if (Number.isNaN(d.getTime())) return "-";
    return d.toLocaleString("zh-CN", { hour12: false });
  }

  function shortSHA(sha) {
    if (!sha) return "-";
    return sha.length > 12 ? sha.slice(0, 12) : sha;
  }

  async function api(path, opts) {
    const res = await fetch(path, opts);
    let data = {};
    try {
      data = await res.json();
    } catch (_) {
      data = {};
    }
    if (!res.ok) {
      throw new Error(data.error || `请求失败（HTTP ${res.status}）`);
    }
    return data;
  }

  // ---------- 统计卡片 ----------
  async function loadStats() {
    try {
      const s = await api("/api/v1/stats");
      renderStats(s);
    } catch (err) {
      $("global-status").textContent = "统计加载失败：" + err.message;
    }
  }

  function renderStats(s) {
    $("stat-total").textContent = fmtNumber(s.total_tasks);
    $("stat-breakdown").textContent =
      `完成 ${s.completed} · 失败 ${s.failed} · 运行 ${s.running} · 排队 ${s.pending + s.pending_approval}`;

    const todayTotal = Number(s.today_input_tokens || 0) + Number(s.today_output_tokens || 0);
    $("stat-today-tokens").textContent = fmtNumber(todayTotal);
    $("stat-today-tokens-sub").textContent =
      `输入 ${fmtNumber(s.today_input_tokens)} / 输出 ${fmtNumber(s.today_output_tokens)}`;

    const cap = Number(s.daily_budget_cny || 0);
    const spent = Number(s.budget_spent_cny || 0);
    $("stat-today-cost").textContent = fmtCost(spent);
    const fill = $("budget-fill");
    const pct = cap > 0 ? Math.min(100, (spent / cap) * 100) : 0;
    fill.style.width = pct.toFixed(1) + "%";
    fill.classList.toggle("over", !s.budget_allowed || (cap > 0 && spent >= cap));
    $("stat-budget-sub").textContent = s.budget_allowed
      ? `预算 ${fmtCost(cap)} · 剩余 ${fmtCost(Math.max(0, cap - spent))}`
      : `已达硬顶 ${fmtCost(cap)}，已熔断`;

    $("stat-total-cost").textContent = fmtCost(s.total_cost_cny);
    $("stat-total-tokens").textContent =
      `累计 Token ${fmtNumber(Number(s.total_input_tokens || 0) + Number(s.total_output_tokens || 0))}`;
  }

  // ---------- 任务列表 ----------
  async function loadTasks() {
    try {
      const data = await api("/api/v1/tasks?limit=50");
      state.tasks = data.tasks || [];
      renderTaskList();
      $("tasks-updated").textContent = "更新于 " + new Date().toLocaleTimeString("zh-CN", { hour12: false });
      $("global-status").textContent = "已连接网关";

      if (!state.selectedId) {
        const fromHash = parseHashTask();
        const target =
          (fromHash && state.tasks.find((t) => String(t.id) === String(fromHash))) ||
          state.tasks[0];
        if (target) selectTask(target.id);
      }
    } catch (err) {
      $("global-status").textContent = "任务加载失败：" + err.message;
    }
  }

  function parseHashTask() {
    const m = /(?:^|[#&])task=([^&]+)/.exec(window.location.hash || "");
    return m ? decodeURIComponent(m[1]) : null;
  }

  function renderTaskList() {
    const list = $("task-list");
    list.replaceChildren();
    if (!state.tasks.length) {
      list.appendChild(el("li", "empty", "暂无任务"));
      return;
    }
    for (const t of state.tasks) {
      const li = el("li", "task-item" + (String(t.id) === String(state.selectedId) ? " active" : ""));
      const top = el("div", "task-item-top");
      top.appendChild(el("span", "task-repo", `${t.repo_full_name} #${t.pr_number}`));
      top.appendChild(el("span", "badge " + t.status, t.status));
      li.appendChild(top);

      const sub = el("div", "task-item-sub");
      sub.appendChild(el("span", "", fmtTime(t.created_at)));
      const tokens = Number(t.input_tokens || 0) + Number(t.output_tokens || 0);
      sub.appendChild(el("span", "", `${fmtNumber(tokens)} tok`));
      li.appendChild(sub);

      li.addEventListener("click", () => selectTask(t.id));
      list.appendChild(li);
    }
  }

  // ---------- 任务详情 ----------
  function selectTask(id) {
    const sid = String(id);
    if (String(state.selectedId) === sid && state.eventSource) {
      return;
    }
    state.selectedId = sid;
    state.detail = null;
    if (!window.location.hash.includes("task=" + sid)) {
      window.history.replaceState(null, "", "#task=" + encodeURIComponent(sid));
    }
    renderTaskList();
    $("empty-detail").classList.add("hidden");
    $("task-detail").classList.remove("hidden");
    connectSSE(sid);
    loadDetail(sid);
  }

  async function loadDetail(id) {
    try {
      const data = await api(`/api/v1/tasks/${id}`);
      if (String(state.selectedId) !== String(id)) return;
      state.detail = data.task;
      renderDetail(data.task);
      renderFindings(data.task.findings || []);
    } catch (err) {
      if (String(state.selectedId) === String(id)) {
        $("detail-error").textContent = "加载任务详情失败：" + err.message;
        $("detail-error").classList.remove("hidden");
      }
    }
  }

  function renderDetail(t) {
    $("detail-title").textContent = `${t.repo_full_name} #${t.pr_number}`;
    $("detail-meta").textContent =
      `${t.task_no} · commit ${shortSHA(t.head_sha)} · 事件 ${t.event_type} · 模型 ${t.model || "-"} · 创建于 ${fmtTime(t.created_at)}`;

    const badge = $("detail-status");
    badge.className = "badge " + t.status;
    badge.textContent = t.status;

    $("detail-summary").textContent = t.summary || "";
    const errBox = $("detail-error");
    if (t.error_message) {
      errBox.textContent = t.error_message;
      errBox.classList.remove("hidden");
    } else {
      errBox.textContent = "";
      errBox.classList.add("hidden");
    }

    renderTokenChips({
      input_tokens: t.input_tokens,
      output_tokens: t.output_tokens,
      cost_cny: t.cost_cny,
      duration_ms: t.duration_ms,
      model: t.model,
    });
  }

  function renderTokenChips(u) {
    const row = $("detail-tokens");
    row.replaceChildren();
    const chips = [
      ["输入 Token", fmtNumber(u.input_tokens)],
      ["输出 Token", fmtNumber(u.output_tokens)],
      ["成本", fmtCost(u.cost_cny)],
      ["耗时", fmtDuration(u.duration_ms)],
    ];
    if (u.model) chips.push(["模型", u.model]);
    for (const [label, value] of chips) {
      const chip = el("span", "token-chip");
      chip.appendChild(document.createTextNode(label + " "));
      chip.appendChild(el("strong", "", value));
      row.appendChild(chip);
    }
  }

  // ---------- SSE ----------
  const LAST_KEY = (id) => `pr_review:last_event:${id}`;
  const EVENTS_KEY = (id) => `pr_review:events:${id}`;

  function loadCachedEvents(id) {
    try {
      const raw = sessionStorage.getItem(EVENTS_KEY(id));
      const arr = raw ? JSON.parse(raw) : [];
      return Array.isArray(arr) ? arr : [];
    } catch (_) {
      return [];
    }
  }

  function saveCachedEvents(id, events) {
    try {
      sessionStorage.setItem(EVENTS_KEY(id), JSON.stringify(events));
    } catch (_) {
      // 存储空间不足时忽略缓存，不影响实时展示
    }
  }

  function setSSEStatus(kind, text) {
    const node = $("sse-status");
    node.className = "sse-status" + (kind ? " " + kind : "");
    node.textContent = text;
  }

  function connectSSE(id) {
    if (state.eventSource) {
      state.eventSource.close();
      state.eventSource = null;
    }
    state.seenIds = new Set();
    state.events = loadCachedEvents(id);
    renderTimeline();

    const lastId = sessionStorage.getItem(LAST_KEY(id)) || "";
    const url =
      `/api/v1/tasks/${encodeURIComponent(id)}/events` +
      (lastId ? `?last_event_id=${encodeURIComponent(lastId)}` : "");

    const es = new EventSource(url);
    state.eventSource = es;
    setSSEStatus("", "连接中…");

    es.onopen = () => {
      if (String(state.selectedId) === String(id) && state.eventSource === es) {
        setSSEStatus("live", "实时连接中");
      }
    };
    es.onerror = () => {
      if (String(state.selectedId) !== String(id) || state.eventSource !== es) return;
      if (es.readyState === EventSource.CLOSED) {
        setSSEStatus("error", "连接已关闭");
      } else {
        setSSEStatus("error", "连接中断，自动重连中…");
      }
    };

    for (const type of EVENT_TYPES) {
      es.addEventListener(type, (ev) => {
        if (String(state.selectedId) !== String(id)) return;
        // 区分服务端推送的 `event: error`（MessageEvent，ev.data 为字符串）与浏览器原生断连 Event（ev.data 为 undefined）
        if (type === "error" && typeof ev.data !== "string") return;
        let data = {};
        try {
          data = JSON.parse(ev.data || "{}");
        } catch (_) {
          data = { raw: ev.data };
        }
        const evId = ev.lastEventId || "";

        if (evId) {
          if (state.seenIds.has(evId)) return;
          state.seenIds.add(evId);
          sessionStorage.setItem(LAST_KEY(id), evId);
        } else if (type === "done") {
          const last = state.events[state.events.length - 1];
          if (last && last.type === "done") {
            es.close();
            state.eventSource = null;
            setSSEStatus("", "回放结束");
            return;
          }
        }

        const item = { id: evId, type: type, data: data };
        state.events.push(item);
        if (state.events.length > MAX_CACHE_EVENTS) {
          state.events = state.events.slice(-MAX_CACHE_EVENTS);
        }
        saveCachedEvents(id, state.events);
        appendTimelineEvent(item);
        applyEventSideEffects(id, type, data);

        if (type === "done") {
          es.close();
          state.eventSource = null;
          setSSEStatus("", "任务结束");
          loadDetail(id);
          loadStats();
          loadTasks();
        }
      });
    }
  }

  function renderTimeline() {
    const box = $("timeline");
    box.replaceChildren();
    if (!state.events.length) {
      box.appendChild(el("div", "finding-empty", "暂无事件，等待 Agent 输出…"));
    } else {
      for (const ev of state.events) {
        box.appendChild(buildEventNode(ev));
      }
    }
    updateEventCount();
    box.scrollTop = box.scrollHeight;
  }

  function appendTimelineEvent(ev) {
    const box = $("timeline");
    const empty = box.querySelector(".finding-empty");
    if (empty) empty.remove();
    box.appendChild(buildEventNode(ev));
    updateEventCount();
    box.scrollTop = box.scrollHeight;
  }

  function updateEventCount() {
    $("event-count").textContent = `${state.events.length} 条事件`;
  }

  const EVENT_LABELS = {
    thinking: "思考",
    tool_call: "工具调用",
    tool_result: "工具结果",
    final_review: "最终审查结论",
    token_usage: "Token 用量",
    error: "错误",
    status: "状态变更",
    done: "任务结束",
  };

  function prettyJSON(text) {
    if (text === undefined || text === null || text === "") return "";
    if (typeof text === "object") {
      try {
        return JSON.stringify(text, null, 2);
      } catch (_) {
        return String(text);
      }
    }
    const s = String(text);
    try {
      return JSON.stringify(JSON.parse(s), null, 2);
    } catch (_) {
      return s;
    }
  }

  function truncate(text, max) {
    const s = String(text || "");
    if (s.length <= max) return s;
    return s.slice(0, max) + "\n…（已截断）";
  }

  function buildEventNode(ev) {
    const type = ev.type || "status";
    const d = ev.data || {};
    const node = el("div", "event " + type);
    const head = el("div", "event-head");
    head.appendChild(el("span", "event-type", EVENT_LABELS[type] || type));
    if (ev.id) head.appendChild(el("span", "event-id", "#" + ev.id));
    node.appendChild(head);

    const body = el("div", "event-body");

    switch (type) {
      case "thinking": {
        if (d.stage) body.appendChild(el("div", "event-stage", "阶段：" + d.stage));
        body.appendChild(document.createTextNode(d.content || ""));
        break;
      }
      case "tool_call": {
        body.appendChild(el("div", "event-stage", "工具：" + (d.tool_name || "-")));
        const args = prettyJSON(d.arguments_json);
        if (args) {
          const pre = el("pre", "", truncate(args, 2000));
          body.appendChild(pre);
        }
        break;
      }
      case "tool_result": {
        body.appendChild(
          el("div", "event-stage", "工具：" + (d.tool_name || "-") + (d.is_error ? "（失败）" : ""))
        );
        const result = prettyJSON(d.result_json);
        if (result) body.appendChild(el("pre", "", truncate(result, 2000)));
        break;
      }
      case "final_review": {
        const summary = d.summary || (d.lgtm ? "LGTM" : "审查完成");
        body.appendChild(document.createTextNode(summary));
        const findings = Array.isArray(d.findings) ? d.findings : [];
        if (findings.length) {
          const pre = el(
            "pre",
            "",
            findings
              .map((f) => `[${f.severity || "INFO"}] ${f.file_path}:${f.line} ${f.title || ""}`)
              .join("\n")
          );
          body.appendChild(pre);
        }
        break;
      }
      case "token_usage": {
        body.appendChild(
          document.createTextNode(
            `输入 ${fmtNumber(d.input_tokens)} · 输出 ${fmtNumber(d.output_tokens)} · 成本 ${fmtCost(
              d.cost_cny
            )} · 模型 ${d.model || "-"}`
          )
        );
        break;
      }
      case "status": {
        body.appendChild(document.createTextNode("状态：" + (d.status || "-")));
        if (d.error) body.appendChild(el("pre", "", d.error));
        break;
      }
      case "error": {
        body.appendChild(
          document.createTextNode(`[${d.code || "ERROR"}] ${d.message || "未知错误"}`)
        );
        break;
      }
      case "done": {
        body.appendChild(document.createTextNode("任务结束：" + (d.status || "-")));
        break;
      }
      default: {
        body.appendChild(el("pre", "", truncate(prettyJSON(d), 2000)));
      }
    }
    node.appendChild(body);
    return node;
  }

  function applyEventSideEffects(id, type, data) {
    if (type === "final_review") {
      if (data.summary) $("detail-summary").textContent = data.summary;
      if (Array.isArray(data.findings)) renderFindings(data.findings);
    } else if (type === "token_usage") {
      renderTokenChips(data);
    } else if (type === "status") {
      if (data.status) {
        const badge = $("detail-status");
        badge.className = "badge " + data.status;
        badge.textContent = data.status;
      }
      if (data.error) {
        const errBox = $("detail-error");
        errBox.textContent = data.error;
        errBox.classList.remove("hidden");
      }
    } else if (type === "error") {
      const errBox = $("detail-error");
      errBox.textContent = `[${data.code || "ERROR"}] ${data.message || "未知错误"}`;
      errBox.classList.remove("hidden");
    } else if (type === "done") {
      loadDetail(id);
    }
  }

  // ---------- 缺陷列表 ----------
  function renderFindings(findings) {
    const box = $("findings");
    box.replaceChildren();
    const list = Array.isArray(findings) ? findings : [];
    $("finding-count").textContent = `${list.length} 条`;
    if (!list.length) {
      box.appendChild(el("div", "finding-empty", "未发现高置信度缺陷"));
      return;
    }
    for (const f of list) {
      const sev = String(f.severity || "INFO").toUpperCase();
      const card = el("div", "finding " + sev);
      const top = el("div", "finding-top");
      top.appendChild(el("span", "finding-title", f.title || "未命名问题"));
      top.appendChild(el("span", "badge " + sev, sev));
      card.appendChild(top);

      const loc = `${f.file_path || "-"}:${f.line || 0}` + (f.side ? ` (${f.side})` : "");
      card.appendChild(el("div", "finding-loc", loc + (f.category ? ` · ${f.category}` : "")));
      card.appendChild(el("div", "finding-msg", f.message || ""));

      if (f.suggestion) {
        const details = el("details", "finding-suggestion");
        details.appendChild(el("summary", "", "查看修复建议"));
        details.appendChild(el("pre", "", f.suggestion));
        card.appendChild(details);
      }
      box.appendChild(card);
    }
  }

  // ---------- 手动触发 ----------
  function bindTriggerForm() {
    const form = $("trigger-form");
    const msg = $("trigger-msg");
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const fd = new FormData(form);
      const body = {
        repo_full_name: String(fd.get("repo_full_name") || "").trim(),
        pr_number: Number(fd.get("pr_number") || 0),
        head_sha: String(fd.get("head_sha") || "").trim(),
        model: String(fd.get("model") || "").trim(),
        admin_token: String(fd.get("admin_token") || "").trim(),
        byok_api_key: String(fd.get("byok_api_key") || "").trim(),
        byok_base_url: String(fd.get("byok_base_url") || "").trim(),
      };
      msg.className = "form-msg";
      msg.textContent = "提交中…";

      // 凭证字段提交后立即清空，绝不持久化到任何浏览器存储
      form.querySelector('[name="admin_token"]').value = "";
      form.querySelector('[name="byok_api_key"]').value = "";

      try {
        const res = await api("/api/v1/review", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body),
        });
        msg.className = "form-msg ok";
        msg.textContent = `任务已创建：${res.task_no}（${res.byok_used ? "BYOK" : "管理员凭证"}）`;
        form.querySelector('[name="byok_base_url"]').value = "";
        await loadStats();
        await loadTasks();
        selectTask(res.task_id);
      } catch (err) {
        msg.className = "form-msg error";
        msg.textContent = err.message;
      }
    });
  }

  // ---------- 初始化 ----------
  function init() {
    bindTriggerForm();
    $("refresh-btn").addEventListener("click", () => {
      loadStats();
      loadTasks();
      if (state.selectedId) loadDetail(state.selectedId);
    });
    window.addEventListener("hashchange", () => {
      const id = parseHashTask();
      if (id && String(id) !== String(state.selectedId)) selectTask(id);
    });

    loadStats();
    loadTasks();
    setInterval(loadStats, 10000);
    setInterval(() => {
      if (!document.hidden) loadTasks();
    }, 5000);
  }

  document.addEventListener("DOMContentLoaded", init);
})();
