# 简历项目经历（双版本）

> 所有数据均来自本仓库实测或已实现能力，未虚构指标。Eval 的 Recall/Precision 数据需配置真实 `LLM_API_KEY` 运行 `agent-py/eval/run_eval.py` 后补充；下方以 `【Eval 数据待填】` 标注。

---

## 版本 A：后端开发岗（侧重高并发网关、分布式状态机与容器隔离）

**PR Review Agent · GitHub PR 智能审查与自动排障平台**（Go + Python + Redis + PostgreSQL + Docker）
*个人项目 | 2026.12*

- 设计并实现 **Go 网关 + Python Agent 双栈架构**：gRPC Server Streaming 契约解耦调度面与推理面；Go 侧基于 Gin + GORM + Redis Stream 实现 Webhook 验签、Delivery 幂等、任务状态机、Worker 池与优雅退出。
- 实现 **同 PR 新 Commit 抢占取消**：先原子落库 `SUPERSEDED` 再取消下游 gRPC 流，避免 Worker 抢写 `FAILED` 覆盖状态；结合租约 TTL + Reaper 定时扫描与 `XAutoClaim`，防止 Worker 崩溃导致任务僵死。
- 基于 **Redis Stream + 每任务带 TTL 事件流** 实现 SSE 实时思考流，支持 `Last-Event-ID` 断线补发与终态快速返回；压测发现并修复百级 SSE 并发下的 PostgreSQL 连接风暴（连接池上限 25）、终态回放白等与轮询压力。
- 基于 **Redis + Lua** 实现原子令牌桶限流（仓库/用户维度）与每日成本累加硬熔断；入口校验 + Worker 调用 LLM 前二次拦截，支持 BYOK 内存一次性透传跳过服务端预算。
- 基于 **Docker Engine SDK** 封装隔离沙箱：`--network=none`、只读源码挂载、只读根文件系统、`1 CPU / 512MB / 64 PIDs`、CapDrop ALL、零宿主机环境变量、60s 超时强杀；单测失败堆栈回喂 Agent 定位根因。
- 编写 **压测工具与脚本**（Go 标准库 HTTP 客户端 + 分位延迟统计 + 进程 RSS 采样）：本地单进程实测 Webhook 洪峰 **2,213 RPS**（500 请求/50 并发，P95 69ms，0 错误），**200 并发 SSE 长连接**（首帧 P95 36ms），网关 RSS 峰值 **61.8MB**。
- 设计 **生产内网收敛部署**：`docker-compose.prod.yml` 仅 Caddy 暴露 443（HTTPS + SSE 透传 + 安全响应头），PostgreSQL/Redis 置于 `internal: true` 私有网络，Agent 通过独立 egress 出站调用 LLM，非 root 镜像 + 零硬编码密钥；完整栈已实测启动并通过 HTTPS/SSE 全链路验证。
- 工程化：`gitleaks` pre-commit 密钥扫描、结构化日志全局脱敏、Go/Python 全量单测（Python 44 个测试 + Go 集成测试覆盖真实 PG/Redis/Docker）。

---

## 版本 B：AI 应用开发岗（侧重 Agent 编排、上下文工程、评测与可观测）

**PR Review Agent · 基于 LangGraph + MCP 的代码审查与自动排障 Agent**（Python + Go + LangGraph + MCP + Langfuse）
*个人项目 | 2026.12*

- 设计并实现 **LangGraph 四节点审查状态图**：`Preprocess（DLP 脱敏 + Diff 裁剪）→ ContextExplorer（MCP 工具跨文件探索）→ DraftReviewer（结构化候选问题）→ CriticFilter（反思降噪）`，接入 Postgres Checkpointer 支持断点恢复。
- 实现 **外发前本地 DLP**：正则规则（私钥、云 AK/SK、API Key、JWT、连接串等）+ Shannon 熵检测，命中后原地替换为 `[REDACTED_SECRET]` 并直接生成 CRITICAL 安全告警，确保真实密钥不离开服务器。
- 基于 **MCP 标准协议** 实现 4 个只读代码工具（按行读文件、符号引用检索、符号定义、Git 历史），配合工具缓存、最大轮数硬限制、结果截断，让 Agent 按需获取跨文件上下文；已实现行号合法性校验与 Suggested Change 行级回写，422 时自动降级摘要。
- 设计 **Draft + Critic 双阶段反思降噪**：结合 LLM Critic 与确定性规则（置信度阈值、丢弃风格/命名类、去重、安全告警必留），过滤吹毛求疵与无证据猜测。
- 构建 **49 条真实历史 Bug 修复离线评测集**（click / requests / werkzeug / itsdangerous / markupsafe）：反向修复 Diff 模拟引入 Bug 的 PR，Ground Truth 为真实修复文件/行号与 Commit 根因；实现 Baseline（单次裸塞 Diff）vs Full Agent 自动化 Eval 流水线，输出 Recall、Precision、耗时与单次成本。
- 完成 **49 条真实历史 Bug 修复样本的全量真实 LLM 对比评测**（官方 DeepSeek `deepseek-chat`，0 错误）：Baseline Recall 81.6% / Precision 95.8% / 单次成本 ¥0.00395，Full Agent Recall 75.5% / Precision 92.8% / 单次成本 ¥0.01805；通过 Critic 决策诊断定位到 Full Agent 10 条样本为 Draft 阶段 0 候选、Critic 仅误杀 3 条，明确了后续提升 Draft 召回与降低误报的优化方向。
- 接入 **Langfuse 可观测 Trace**：根 Trace → 图节点 Span → LLM Generation / MCP Tool Span，记录 Token、耗时、错误与 `findings_count` score；未配置 Key 自动降级 No-op，上报前统一脱敏。
- 成本与可靠性：LLM 客户端支持结构化输出校验、JSON 修复、指数退避重试与备用模型 Fallback；网关侧 Redis + Lua 令牌桶限流与每日预算硬熔断，防止 Agent 循环或异常流量导致账单失控。
- 工程闭环：Go 网关 + Docker 隔离沙箱（断网/限资源/只读挂载）执行单测并把失败堆栈回喂 Agent；SSE 实时思考流 + `Last-Event-ID` 断线补发；Web 观测台支持游客只读与 BYOK 内存透传。

---

## 面试一句话版本

- **后端岗**：做一个能挂公网的 LLM 应用后端，重点解决高并发 Webhook 调度、SSE 流式网关、Redis Stream 事件总线、Lua 限流熔断和 Docker 沙箱隔离；本地压测 2,213 RPS、200 并发 SSE、RSS 峰值 61.8MB。
- **AI 应用岗**：做一个可观测、可评测的代码审查 Agent，重点解决 LangGraph 状态编排、MCP 跨文件工具、DLP 脱敏、Critic 反思降噪、49 条真实 Bug 修复离线 Eval 与 Langfuse Trace。

## 使用建议

- 简历中只保留与目标岗位最相关的 4~5 条；Eval 数据需明确写明是 10 条子集阶段性结果，待 Full Agent 调优后替换为 49 条全量真实对比数据。
- 面试前准备 2 个能展开 5 分钟的深挖点：
  1. **后端岗**：百级 SSE 并发下 PostgreSQL 连接风暴的发现、定位与修复（连接池 + 终态快速返回 + 事件驱动状态收敛）。
  2. **AI 应用岗**：为什么只用 LLM Critic 不够、如何用确定性规则兜底降噪；以及离线 Eval 如何用真实历史修复 Commit 构造 Ground Truth、有哪些偏差与改进方向。
