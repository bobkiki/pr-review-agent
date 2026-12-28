# 项目全周期任务拆解清单（Task Breakdown）

> **当前进度（2026-12-28）**：M0 全部完成；M1 全部完成（含 1.5 结构化日志与全局脱敏）。M2 全部完成，MVP 闭环已跑通（真实 LangGraph 引擎 + 本地假 LLM/GitHub E2E 验证）。M3 全部完成；M4.1–M4.3 完成（离线 Eval + Langfuse Trace + 压测 + 生产级内网收敛部署并实测 HTTPS/SSE 链路）。下一步：M4.4。

关联需求文档：[requirements_analysis.md](file:///Users/korbyn/.gemini/antigravity/brain/56d65fa1-a0ce-4832-9088-b43a0ae46920/requirements_analysis.md)

## 推进路线总览

```mermaid
flowchart LR
    M0["M0: 环境与双栈骨架 (Day 1-2)"] --> M1["M1: Go 网关与并发调度 (Day 3-6)"]
    M1 --> M2["M2: Python Agent 核心闭环 (Day 7-13)"]
    M2 -->|"已达 MVP 可挂真实仓库自用"| M3["M3: SSE / 限流熔断 / 沙箱 (Day 14-20)"]
    M3 --> M4["M4: 离线 Eval / 部署 / 简历收官 (Day 21-26)"]
```

> [!TIP]
> **边做边学策略**：无需先把 Go 和 Python 的书全看完再动手。下面每个里程碑都标注了**“顺带吃透的面试考点”**，写到哪一块代码就针对性理解哪一块原理，用实战替代死背八股。

---

## Milestone 0：基础环境与双栈工程骨架初始化（预计 2 天）

### 任务列表
- [x] **0.1 本机开发环境就绪检查**
  - 确认安装并配置 `Go 1.23+`、`Python 3.12+`（推荐使用 `uv` 管理虚拟环境）、`Docker Desktop`、`protoc`（Protobuf 编译器）与 `ripgrep`。
  - 配置 `.gitignore` 与 `gitleaks` 预提交检查，建立 `.env.example` 模板（严禁真实 Key 入库）。
- [x] **0.2 Monorepo 目录规范与本地基础设施编排**
  - 初始化统一工程目录：`gateway-go/`（Go 网关与调度）、`agent-py/`（Python Agent 与评测）、`proto/`（跨语言接口契约）、`deploy/`（容器编排）、`web/`（极简观测面板）。
  - 编写本地开发 `docker-compose.dev.yml`，一键启动 `PostgreSQL 16` 与 `Redis 7`，配置健康检查与数据卷持久化。
- [x] **0.3 定义 gRPC 流式契约并跑通跨语言 Hello World**
  - 编写 `proto/reviewer/v1/reviewer.proto`：定义 `StartReview` 请求（仓库信息、Commit SHA、Diff 路径、可选 BYOK 内存凭证）与 `Server Streaming` 响应事件流（思考步骤、工具调用、最终缺陷列表、Token 用量）。
  - 生成 Go Client 与 Python Async gRPC Server 桩代码，验证**流式消息推送**以及 **Go 侧主动 `context.Cancel()` 时 Python 侧能立即感知并终止协程**。

* **🎯 阶段验收标准（DoD）**：执行启动命令后，Go 服务能通过 gRPC 调用 Python 服务，连续收到 3 条模拟流式事件，且中途取消请求时双端无协程泄漏。
* **📚 顺带吃透的面试考点**：Go Module 依赖管理、`context.Context` 取消传播机制、Protobuf 编码原理 vs JSON、gRPC 四种通信模式。

---

## Milestone 1：Go 网关接入层与异步调度底座（P0 上半场，预计 4 天）

### 任务列表
- [x] **1.1 核心数据库表结构设计与迁移**
  - 使用 GORM 定义并自动迁移核心表：`review_tasks`（任务状态机：`PENDING` / `RUNNING` / `COMPLETED` / `FAILED` / `SUPERSEDED` / `PENDING_APPROVAL`、耗时与 Token 统计）、`review_findings`（结构化缺陷记录与行号位置）。
- [x] **1.2 GitHub Webhook 安全接入网关**
  - 实现 `POST /api/v1/webhooks/github` 接口，编写 `HMAC-SHA256` 签名校验中间件（不合法直接 `401`）。
  - 基于 `X-GitHub-Delivery` 实现 Redis `SETNX`（24h TTL）防重放幂等校验。
  - 过滤非目标事件，仅放行 PR 的 `opened`、`synchronize`、`reopened`（以及评论区的 `/review` 审批指令）；公开仓库外部 Fork PR 默认落库为 `PENDING_APPROVAL`。
- [x] **1.3 Redis Stream 异步任务队列与 Worker 协程池**
  - 网关验签落库后将任务推入 `Redis Stream`，确保接口 **50ms 内返回 `202 Accepted`**。
  - 编写 Go 后台消费者组（Consumer Group）与固定大小 Worker 池，支持进程收到 `SIGINT`/`SIGTERM` 时的**优雅停机（Graceful Shutdown）**。
- [x] **1.4 同 PR 并发抢占取消与心跳租约**
  - 维护 `repo_full_name + pr_number` 的活跃任务句柄与 Redis 状态标记：当同一 PR 推送新 Commit 时，立即触发旧任务的 `CancelFunc` 中断下游 gRPC 流，将旧任务标记为 `SUPERSEDED`。
  - 实现任务执行期 Redis 心跳续约（Lease），防止进程异常崩溃留下永久 `RUNNING` 僵尸任务。
- [x] **1.5 结构化日志与全局密钥脱敏中间件**
  - 基于 Go 标准库 `log/slog` 封装统一日志组件，自动拦截并掩码 `sk-*`、`ghp_*`、`Authorization` 等敏感字符串。

* **🎯 阶段验收标准（DoD）**：用脚本连续快速发送 2 次同一 PR 不同 Commit 的模拟 Webhook 请求，第 1 个任务被精准中断并标为 `SUPERSEDED`，只有第 2 个任务完整跑完。
* **📚 顺带吃透的面试考点**：Go GMP 调度模型、Channel 并发安全与死锁排查、Redis Stream vs List/PubSub 区别、分布式幂等设计、优雅停机实现。

---

## Milestone 2：Python Agent 核心审查闭环与本地预脱敏（P0 下半场，预计 6~7 天）

### 任务列表
- [x] **2.1 临时只读 Git 工作区与“阅后即焚”管理**
  - 按目标 Commit SHA 浅克隆（`--depth`）或拉取增量代码至隔离临时目录；使用上下文管理器确保无论任务成功、报错还是被取消，退出时强制彻底清理本地源码目录。
- [x] **2.2 Diff 三级裁剪与合法行号映射解析器**
  - 剔除静态黑名单文件（`go.sum`、`*.lock`、`*.pb.go`、`vendor/`、二进制、纯删除文件）与纯空白字符格式化变更；对超大 PR 按源码权重截断前 15 个高优文件并记录跳过清单。
  - 解析 Unified Diff Hunk，生成每个文件**允许挂载 GitHub 行级评论的合法右侧行号集合**。
- [x] **2.3 外发前本地敏感信息预脱敏（Secret Redactor / DLP）**
  - 在任何代码文本进入 Prompt 前，执行本地正则（API Key、私钥头、AK/SK、连接串）+ 信息熵扫描。
  - 命中项直接生成本地 `CRITICAL` 级安全告警，并将代码原文原地替换为 `[REDACTED_SECRET]` 后再交给 Agent。
- [x] **2.4 基于 MCP 协议封装代码上下文探索工具**
  - `read_file_range`：读取工作区内指定文件的指定行区间（带单次行数上限防撑爆窗口）。
  - `search_symbol_references`：调用 `ripgrep` 毫秒级检索函数/类型在全仓库的跨文件调用点。
  - `get_symbol_definition`：基于 `tree-sitter` 提取 Go/Python 函数或结构体的完整定义代码块。
  - `get_git_history`：查看目标代码块近期提交说明，辅助理解历史修改意图。
- [x] **2.5 LangGraph 状态图编排与 Checkpoint 持久化**
  - 构建显式 `StateGraph`：`Preprocess` -> `ContextExplorer`（按需调工具，硬限制 `max_tool_rounds = 6` + 重复调用结果缓存）-> `DraftReviewer`（Pydantic 结构化输出缺陷候选集）-> `CriticFilter`（反思剔除低置信度猜测与纯命名风格废话，无实质问题输出 `LGTM`）。
  - 挂载 `PostgresSaver` 将节点状态持久化至复用库，并封装 LLM 调用指数退避重试与备用模型 Fallback。
- [x] **2.6 GitHub PR Review 精准回写与行号越界降级（Go 侧）**
  - Go 收到 Python 返回的结构化结果后，校验每条评论行号是否在合法 Diff Hunk 集合内：命中则构造行级 Inline Comment（含一键采纳 `suggestion` 代码块），未命中则自动降级归入 PR 顶部 Summary 报告，彻底规避 GitHub API `422` 整单报错。

* **🎯 阶段验收标准（DoD）**：**MVP 里程碑达成！** 通过 Cloudflare Tunnel / ngrok 挂载到你自己的真实 GitHub 测试仓库，故意提一个包含“硬编码假密钥 + 未关闭资源/空指针隐患”的 PR，系统自动完成本地脱敏告警、跨文件追踪并在 GitHub PR 具体代码行下写出高质量评论。
* **📚 顺带吃透的面试考点**：Agent ReAct vs Plan-and-Execute 范式、Function Calling / MCP 协议原理、Prompt Injection 防御、大模型幻觉抑制（Reflection + 结构化校验）。

---

## Milestone 3：硬核后端进阶——SSE、限流熔断与沙箱排障（P1 提分项，预计 6~7 天）

### 任务列表
- [x] **3.1 SSE 实时思考流网关与断线重连（Go + Redis Stream）**
  - Go 消费 gRPC 流式推理事件时同步写入带过期时间的 `Redis Stream`（生成递增 Event ID）。
  - 实现 `GET /api/v1/tasks/:id/events` SSE 接口：客户端重连携带 `Last-Event-ID` 时先补发缺失历史事件，再无缝订阅实时通道。
- [x] **3.2 Redis + Lua 精细化 Token 限流与全局预算硬熔断**
  - 编写原子 Lua 脚本实现按仓库/用户的 Token 令牌桶扣减。
  - 实现每日全局成本累加器：触及单日金额硬顶（如 ¥3）立即触发网关熔断开关，拒绝新任务并保护 API 账单。
- [x] **3.3 Docker 隔离沙箱执行器与单测排障闭环（Go + Python）**
  - 使用 `Docker Engine SDK for Go` 封装轻量容器运行器：强制 `--network=none`、零环境变量密钥、限制 `1 CPU / 512MB 内存 / 64 PIDs`、只读挂载源码 + 60 秒超时强杀。
  - 在沙箱内执行目标仓库单测 / Linter；若返回非零退出码，将报错堆栈传入 Python Agent 定位破坏测试的变更根因并生成修复建议。
- [x] **3.4 极简 Web 观测控制台（AI 辅助 1 天快速生成）**
  - 单页展示任务状态列表、实时 SSE 思考与工具调用时间线、Token 消耗统计。
  - 实现“游客默认只读看历史回放；触发新任务校验管理员凭证或支持前端输入临时 BYOK（内存透传不落库）”。

* **🎯 阶段验收标准（DoD）**：在网页端实时观看某次 PR 审查的工具调用滚动流，中途按 F5 刷新网页能无缝接续不丢日志；故意提一个导致单测失败的 PR，沙箱能在断网环境下抓出报错并由 Agent 给出修复方案。
* **📚 顺带吃透的面试考点**：SSE vs WebSocket 选型对比、Redis Lua 脚本原子性与限流算法（令牌桶 vs 漏桶 vs 滑动窗口）、Docker 容器隔离底层原理（Namespace / Cgroups）。

---

## Milestone 4：离线 Eval 评测、安全部署与简历收官（预计 5~6 天）

### 任务列表
- [x] **4.1 构建客观离线评测集与自动化 Eval 脚本**
  - 从开源或自有仓库收集 30~50 个真实历史 Bug 修复 Commit（提取修复前的 Diff 与仓库快照作为输入，以真实 Bug 所在文件/行与根因为 Ground Truth）。
  - 编写 `agent-py/eval/` 自动化评测流水线，跑出对比实验表：**单次裸塞 Diff 基线（Baseline）** vs **完整版 Agent（跨文件工具 + Critic 反思）** 的 **检出率（Recall）**、**有效率（Precision）**、**平均耗时** 与 **单次成本**。
- [x] **4.2 接入可观测 Trace 与网关并发压测**
  - 接入 Langfuse 记录完整推理调用链；使用压测工具测试 Go 网关在突发 Webhook 洪峰与百级并发 SSE 连接下的响应延迟与内存占用，固化为简历性能指标。
- [x] **4.3 生产级内网收敛部署（可选上云或本地完整演示包）**
  - 编写生产 `docker-compose.prod.yml`：配置 Caddy/Nginx 仅暴露 `443` 端口，将 Postgres、Redis、`agent-py` 全部置于 `internal: true` 私有网络。
- [ ] **4.4 交付物包装与面试高频追问复盘**
  - 编写高质量项目 `README.md`（架构图、真实 PR 抓 Bug 截图/GIF、Eval 评测对比数据表）。
  - 提炼简历项目经历描述（分别针对“后端开发岗”与“AI 应用开发岗”定制两个侧重版本）并完成核心八股串讲。

* **🎯 阶段验收标准（DoD）**：产出一份包含真实准确率提升百分比与网关性能数据的项目仓库，可直接写进简历投递实习。
