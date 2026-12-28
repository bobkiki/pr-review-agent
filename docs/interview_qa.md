# 面试高频追问与核心八股复盘

> 用法：每个问题先给「项目落点」，再补「原理/取舍/坑」，最后准备可深挖的数据或代码路径。

## 一、架构与选型

### 1. 为什么采用 Go 网关 + Python Agent 双栈？
- **项目落点**：Go 负责 HTTP/Webhook、Redis Stream 调度、SSE 长连接、限流熔断、Docker 沙箱（高并发 I/O + 低内存占用）；Python 负责 LangGraph、MCP 工具、LLM 调用与离线 Eval（AI 生态成熟）。
- **取舍**：双栈引入 gRPC 契约与运维复杂度，但边界清晰：网关可独立水平扩展，Agent 可独立替换模型/升级编排；用 proto 作为跨语言唯一契约。

### 2. 为什么用 Redis Stream 而不是 List 或 Pub/Sub 做任务队列？
- **项目落点**：`internal/queue/stream.go` 使用 `review:tasks` Stream + Consumer Group `review-workers`。
- **对比**：
  - List（`LPUSH/BRPOP`）不支持消费组、ACK、多消费者负载均衡与 Pending 重投；
  - Pub/Sub 不持久化，消费者离线消息即丢；
  - Stream 支持消费组、`XACK`、`XPENDING`、`XAutoClaim`（崩溃 Worker 未 ACK 消息被其他 Worker 认领），并天然支持多实例消费。
- **追问：消息重复消费怎么办？** 任务处理以 DB 状态机为准，状态更新带 `WHERE status = RUNNING` 条件，重复消费不会覆盖终态；Webhook 侧还有 Delivery 幂等键。

### 3. 任务状态机怎么设计？同 PR 新 Commit 抢占如何避免竞态？
- **项目落点**：`PENDING / RUNNING / COMPLETED / FAILED / SUPERSEDED / PENDING_APPROVAL`。
- **关键竞态**：新 Commit 到达时，如果先 `Cancel` 再改 DB，Worker 可能收到取消后抢先写 `FAILED` 覆盖抢占状态。
- **解决**：先条件更新 DB 为 `SUPERSEDED`（`WHERE status IN (...)`），再通过进程内 `preempt.Registry` 取消对应 gRPC context；Worker 写回时使用条件更新（`WHERE id=? AND status=RUNNING`），行数为 0 即丢弃结果。
- **追问：多实例怎么办？** 当前取消注册表是进程内的，多实例需 Redis Pub/Sub 广播取消信号；DB 条件更新已保证最终状态正确。

### 4. 租约（Lease）和 Reaper 的作用？
- Worker 抢到任务后写租约 key（TTL 30s），后台每 15s 续期；Reaper 每 15s 扫描过期租约，将对应 `RUNNING` 任务标记 `FAILED` 或重新入队，避免 Worker 崩溃后任务永久卡死。与 Stream `XAutoClaim` 共同兜底消息级和任务级僵死。

## 二、Webhook、SSE 与网关

### 5. Webhook 如何保证安全与幂等？
- `SignatureMiddleware` 读取原始 body 校验 `X-Hub-Signature-256`（HMAC-SHA256，常量时间比较），非法直接 401，不触发下游。
- `X-GitHub-Delivery` 用 Redis `SETNX`（24h TTL）做幂等；若限流/预算拒绝会释放幂等键，让 GitHub 后续重试可以成功。
- 外部 Fork PR 默认进入 `PENDING_APPROVAL`，只有仓库协作者评论 `/review` 且权限校验通过后才放行，避免恶意 Fork 消耗 LLM 预算。

### 6. SSE 和 WebSocket 怎么选？为什么用 SSE？
- 审查进度是**服务端单向推送**，SSE 基于 HTTP，天然穿过反向代理/防火墙、支持自动重连和 `Last-Event-ID`，实现成本低；WebSocket 双向通信、协议升级与运维复杂度更高，本项目不需要客户端实时上行。
- **SSE 注意点**：响应头 `text/event-stream`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`、Nginx/Caddy 关闭缓冲（`flush_interval -1`）；心跳注释防代理超时断连。

### 7. `Last-Event-ID` 断线补发怎么实现？F5 刷新为什么不丢日志？
- 事件写入每任务独立的 Redis Stream `task:events:{id}`（MaxLen≈5000，TTL 2h 每次写入续期），Event ID 由 Redis 生成单调递增。
- 客户端重连时浏览器自动带 `Last-Event-ID` 请求头；页面刷新场景由前端把最后事件 ID 存 `sessionStorage`，重连用 `last_event_id` 查询参数；服务端用 `XRANGE` 排他起点 `(lastID` 只补发缺失事件。
- 前端同时缓存已渲染事件（`sessionStorage`），刷新先恢复时间线再续传增量，因此既能看到完整历史又不重复。

### 8. 百级并发 SSE 压测遇到过什么问题？怎么定位和修复的？
- **现象**：200 并发 SSE 长连接出现 HTTP 500。
- **定位**：网关日志显示 PostgreSQL `FATAL: sorry, too many clients already`。原因是每个 SSE 连接每秒轮询一次任务状态，GORM 默认连接池无上限，瞬间打满 PG `max_connections`。
- **修复**：
  1. `store.Open` 设置 `MaxOpenConns=25 / MaxIdleConns=25 / ConnMaxLifetime=30m`；
  2. 优先识别事件流里的 `status` 终态事件立即结束连接，不再等下一轮；
  3. DB 状态兜底轮询降频到每 2s（覆盖 `SUPERSEDED` 无 status 事件的场景）；
  4. 客户端断开后检查 `ctx.Err()`，避免用已取消 context 继续查询并刷错误日志。
- **结果**：200 并发全部成功，首帧 P95 36ms，网关 RSS 峰值 61.8MB。

### 9. 限流为什么用令牌桶？Lua 脚本保证什么？
- 令牌桶允许一定突发（容量），同时用恒定速率补充；相比固定窗口无临界突刺问题，相比漏桶更适合 API 网关。
- 读-改-写（读取 tokens/ts → 按时间补充 → 扣减或计算 `RetryAfter` → 写回 + 续期 TTL）必须在**单个 Lua 脚本**中原子执行，否则并发下会超发；键带 TTL 自动清理。
- 维度：仓库 `repo:{repo}` + 用户 `user:{login}`；Web 手动触发用 `web` 维度；BYOK 任务跳过服务端每日预算但仍保留令牌桶限流。

### 10. 每日预算硬熔断怎么保证不烧钱？
- Redis 按天记录 `budget:daily:{date}`，`AddCost` 用 Lua 原子累加并在达到 `DAILY_BUDGET_CNY` 时写入 `budget:breaker:{date}`（TTL 到次日）。
- 两道拦截：Webhook/手动触发入口 `CheckBudget` 拒绝新任务（503）；Worker 调用 LLM 前再次 `CheckBudget`，已熔断直接标任务 `FAILED`。
- 成本估算：优先用 Agent 上报的 `cost_cny`，为 0 时按 Token 与输入/输出单价估算；BYOK 使用用户 Key，不累计服务端预算。

## 三、Agent 编排与 AI 应用

### 11. 为什么用 LangGraph？状态图有哪些节点？
- 审查流程是多阶段、可中断、需要持久化状态的有向图；LangGraph 原生支持状态 schema、条件/顺序边、流式 updates 与 Checkpointer。
- 节点：`preprocess`（脱敏 + 裁剪 + 行号映射）→ `context_explorer`（按需调用 MCP 工具）→ `draft_reviewer`（生成候选问题）→ `critic_filter`（反思过滤）。`server.py` 用 `graph.astream(stream_mode="updates")` 把节点进度转成 gRPC 事件。

### 12. MCP 是什么？你的 4 个工具如何保证安全？
- MCP（Model Context Protocol）是标准化的工具调用协议，本项目用 stdio MCP Server 暴露只读工具：`read_file_range`、`search_symbol_references`、`get_symbol_definition`、`get_git_history`。
- 安全与成本：只读、限定在工作区目录内（防路径穿越）、`rg`/tree-sitter/git 本地执行；工具结果截断、重复调用缓存、最大轮数硬限制；Agent 不执行被审查仓库代码（执行代码只在隔离沙箱）。
- **Prompt Injection 风险**：仓库代码可能包含恶意指令；系统提示明确只把代码当数据、工具只读且无外网/无密钥；真正的执行放在 `network=none` 的沙箱里。

### 13. Secret Redactor 怎么做？为什么正则不够？
- 正则覆盖私钥头、AWS/阿里云/腾讯云 AK、`sk-*`、JWT、带凭证连接串、硬编码口令等；对疑似高熵字符串用 Shannon 熵（如 ≥4.5）二次检测，命中替换为 `[REDACTED_SECRET]`，保持行号不变并生成本地 CRITICAL 告警。
- 纯正则对自定义格式/随机 Token 容易漏报；纯熵检测误报高（哈希、Base64 常量），因此规则 + 占位符白名单 + 熵组合，并在本地直接生成安全告警保证即使 LLM 漏掉也能提示。

### 14. Diff 预处理做了哪些裁剪？行号校验怎么保证评论不 422？
- 过滤锁文件、生成代码、二进制、纯格式/空白变更；大 Diff 三级裁剪（文件数、单文件行数、总字符预算），并记录跳过原因。
- 解析 Unified Diff 构建 `valid_right_lines`（右侧合法行号集合）随 gRPC 传给 Go；Go 回写前校验 finding 行号是否合法，不合法降级进摘要；GitHub Review API 返回 422 时自动回退为 Issue Comment 摘要。

### 15. Draft + Critic 反思降噪是怎么设计的？为什么不能只靠 LLM？
- LLM Critic 逐条判断候选问题是否保留；确定性规则再兜底：置信度 < 0.75 剔除、风格/命名/格式类 category 丢弃、按 `(file,line,title)` 去重、本地 DLP 安全告警必留。
- 只用 LLM Critic 存在不稳定、可能误删安全问题；确定性规则可解释、可测试，LLM 负责语义判断，二者互补。

### 16. LLM 调用可靠性怎么保证？
- Pydantic schema 结构化校验；JSON 解析失败尝试修复；指数退避重试（429/5xx/超时）；备用模型 Fallback；Token 用量与耗时统计回传；统一 OpenAI 兼容协议，切换 `LLM_BASE_URL` 即可接内网 vLLM/Ollama。

### 17. Langfuse Trace 记录了哪些层级？如何防止 Trace 泄漏密钥？
- 根 Trace（仓库/PR/Head SHA/模型）→ 图节点 Span（preprocess/explorer/draft/critic）→ LLM Generation（schema、模型、Token、耗时、错误）与 `tool.<name>` Span；附带 `findings_count` score。
- 所有上报数据经 `sanitize` 递归脱敏（`Authorization`、`sk-*`、`ghp_*`、AKIA、LTAI）并截断；BYOK Key 不进入提示词/Trace；未配置 Key 自动 No-op。

### 18. 离线 Eval 怎么设计？有哪些偏差与改进方向？
- **构造**：选 5 个开源仓库 49 条真实 Bug 修复 Commit，取其反向 Diff 模拟「引入 Bug 的 PR」，父提交作为仓库快照；Ground Truth 为反向 Diff 新增行号（±3 行容差）+ 真实 Commit Message 根因；过滤测试/文档/typo/lint/消息文案类提交。
- **指标**：Recall（命中样本占比）、Precision（命中预测/总预测）、平均耗时、Token、单次成本；Baseline 单次裸塞 Diff vs Full Agent。
- **偏差**：反向 Diff 不是真实原始 PR；行号标注由 diff 自动生成；LLM 行号可能漂移（用容差）；数据集规模与仓库偏 Python；存在训练数据污染可能。
- **改进**：扩充多语言与更多仓库、人工抽检 Ground Truth、按缺陷类别分层统计、多次采样置信区间、加入真实历史 PR 人工标注集。

## 四、工程与运维

### 19. Docker 沙箱如何做隔离？底层原理是什么？
- 容器配置：`NetworkMode=none` + `NetworkDisabled`、只读源码 bind mount 到 `/workspace`、只读根文件系统、`/tmp` 独立 tmpfs、`NanoCPUs=1e9`、`Memory=512MB`、`PidsLimit=64`、`CapDrop=ALL`、`no-new-privileges`、非 root 用户（65534）、最小白名单环境变量（绝不透传宿主机 env）。
- 超时后 `ContainerKill(SIGKILL)` 强杀并强制删除容器；`stdcopy` 解复用 stdout/stderr，捕获退出码与 `OOMKilled`。
- 底层：Linux Namespace（PID/Mount/Network/UTS/IPC/User）做隔离视图；Cgroups 限制 CPU/内存/PIDs；Seccomp/Capabilities 收敛系统调用与权限。Docker 隔离弱于虚拟机，生产高安全场景可升级 gVisor/Kata/Firecracker。

### 20. 生产部署如何做到最小暴露面？
- 仅 Caddy 发布 443（HTTPS 终止 + 安全响应头 + SSE `flush_interval -1`）；Gateway/Agent/PostgreSQL/Redis 无宿主机端口。
- PostgreSQL/Redis 仅接入 `internal: true` 网络（无外网出口）；Agent 主网络 internal，仅通过 egress 网络出站调用 LLM；Gateway 接 edge + internal。
- 镜像非 root、多阶段构建、`.dockerignore` 排除 `.venv/.git/.env`；密钥通过 gitignore 的 `.env.prod` 注入，提交前 gitleaks 扫描。

### 21. BYOK 如何保证不落库？有什么限制？
- 前端提交后立即清空输入；网关校验后把凭证放入进程内 `byok.Store`（带 TTL），只按 `task_id` 一次性 `Pop` 取出，Worker 通过 gRPC 内存透传给 Python，不写 DB、不写 Redis、不写日志、响应不回显。
- 限制：多实例部署需保证任务路由到创建它的网关实例，否则取不到凭证；后续可扩展为加密短期共享存储或直接同步调用。

### 22. 测试策略是怎样的？
- Go：纯函数单测 + 真实 PostgreSQL/Redis 集成测试（幂等、限流、SSE 补发/实时/终态）+ Docker 沙箱集成测试（只读挂载、断网、超时、环境变量不泄漏）+ 压测脚本。
- Python：workspace/diff_parser/secret_redactor/code_tools/llm/graph（含真实 PG Checkpoint）/eval/tracing 共 44 个测试；Fake LLM 覆盖多轮工具、缓存、Critic 过滤、沙箱报告注入、异常记录。
- 端到端：M0.3 跨语言流式+取消验收、本地假 GitHub API/假 LLM 闭环、生产 Compose 实测 HTTPS+SSE。

### 23. 服务降级和容错有哪些？
- LLM 重试 + Fallback 模型；GitHub 行级评论 422 降级为摘要；沙箱不可用/镜像缺失仅告警跳过，不阻塞审查；Langfuse 未配置 No-op、初始化失败自动降级；Redis 限流检查失败记录警告不阻断主流程（可用性优先，预算入口仍有熔断）；gRPC 取消/超时清理临时工作区。

### 24. 如果让你继续优化，会做什么？
- 多实例取消广播（Redis Pub/Sub）与分布式 BYOK 短期加密存储；
- 沙箱升级 gVisor / 独立节点，支持多语言 Linter 与自动修复补丁验证；
- 离线 Eval 接入真实 LLM 全量跑分与分层统计，接入 Langfuse Dataset/Experiment 做回归；
- SSE 事件流按需分页/压缩、前端虚拟列表；网关指标接入 Prometheus + Grafana；
- 增加 RBAC/审计日志、GitHub App 安装态鉴权替代 PAT。

## 五、核心八股串讲清单

- **HTTP/HTTPS**：TLS 握手、证书、HSTS、反向代理、SSE 长连接与代理缓冲、HTTP/2。
- **Redis**：Stream vs List vs Pub/Sub、Consumer Group/ACK/XAutoClaim、Lua 原子性、TTL/过期策略、缓存穿透/击穿/雪崩。
- **PostgreSQL**：索引（repo/pr/status）、事务与隔离级别、连接池、`WHERE status=?` 乐观条件更新、N+1 与 Preload。
- **Go**：Goroutine/Channel/Select、Context 取消传播、Worker Pool、WaitGroup、优雅退出、pprof/内存分析、GC。
- **Python**：asyncio 事件循环、`to_thread` 避免阻塞、GIL、Pydantic 校验、gRPC asyncio。
- **Docker/Linux**：Namespace、Cgroups、Capabilities、Seccomp、只读文件系统、tmpfs、容器网络模式。
- **AI 应用**：Function Calling / MCP、ReAct 与状态图、结构化输出、Prompt Injection、上下文裁剪、Reflection、RAG 与 Eval、Token 成本与可观测性。
