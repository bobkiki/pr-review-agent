# PR Review Agent · GitHub PR 智能审查与自动排障 Agent

一个面向真实工程场景的 **Go 网关 + Python Agent 双栈** 项目：接收 GitHub Webhook 后异步调度审查任务，通过 MCP 工具跨文件探索上下文、本地脱敏、Draft + Critic 反思降噪，将高置信度问题以行级 Review / Suggested Change 回写 PR；同时提供 SSE 实时思考流、Token 限流与预算熔断、Docker 隔离沙箱排障、离线 Eval 评测、Langfuse 可观测 Trace 与生产级内网收敛部署。

> 核心目标：把「能跑通的 LLM Demo」做成「敢挂公网、成本可控、可观测、可量化评估」的工程系统。

## 架构图

```mermaid
flowchart LR
    subgraph Client["外部入口（仅 443）"]
        GH["GitHub Webhook / PR API"]
        Browser["Web 观测控制台<br/>游客只读 / 管理员 & BYOK 触发"]
    end

    subgraph Edge["edge 网络"]
        Caddy["Caddy<br/>HTTPS 终止 + SSE 透传"]
    end

    subgraph Gateway["Go 网关 gateway-go"]
        API["HTTP API<br/>Webhook 验签 / 幂等 / 限流 / SSE / 控制台"]
        Pool["Worker Pool<br/>抢占取消 + 租约续期"]
        Sandbox["Docker 沙箱执行器<br/>network=none / 1C 512M 64PIDs"]
        Preempt["进程内取消注册表<br/>同 PR 新 Commit 抢占旧任务"]
    end

    subgraph Data["internal 私有网络（无外网出口）"]
        PG[("PostgreSQL 16<br/>任务 / 缺陷 / Checkpoint")]
        Redis[("Redis 7<br/>任务队列 Stream / 事件流 / 限流 / 预算")]
    end

    subgraph Agent["Python Agent agent-py"]
        GRPC["gRPC Server Streaming"]
        Graph["LangGraph 状态图<br/>Preprocess → Explorer → Draft → Critic"]
        Tools["MCP 只读工具<br/>read_file_range / search_symbol / symbol_definition / git_history"]
        DLP["本地 Secret Redactor<br/>正则 + 熵检测 + 脱敏"]
        Eval["离线 Eval 流水线<br/>49 条真实历史 Bug 修复样本"]
    end

    LLM["LLM API / 内网 vLLM"]
    LF["Langfuse Trace"]
    GhAPI["GitHub Review API"]

    GH -->|"Webhook"| Caddy --> API
    Browser -->|"HTTPS / SSE (Last-Event-ID)"| Caddy --> API
    API -->|"幂等 / 限流 Lua / 预算熔断"| Redis
    API -->|"落库"| PG
    API -->|"入队 review:tasks"| Redis
    Redis --> Pool
    Pool --> Preempt
    Pool -->|"gRPC 流式事件"| GRPC
    Pool -->|"写入带 TTL 的事件流"| Redis
    Pool -->|"可选：沙箱单测失败报告"| Sandbox
    Pool -->|"行级 Review / 降级摘要"| GhAPI
    GRPC --> Graph
    Graph --> DLP
    Graph --> Tools
    Graph -->|"OpenAI 兼容协议"| LLM
    Graph -.->|"Trace"| LF
    Graph --> PG
    Eval -.-> Graph
```

## 核心特性

| 模块 | 能力 |
| --- | --- |
| **M1 网关与调度** | HMAC-SHA256 Webhook 验签、Delivery 幂等、PostgreSQL 任务状态机、Redis Stream 消费组 + `XAutoClaim`、同 PR 新 Commit 抢占取消（先落 `SUPERSEDED` 再取消 gRPC 流）、租约 TTL + Reaper 防僵死、结构化 JSON 日志 + 全局脱敏 |
| **M2 Python Agent** | 临时只读 Git 工作区「阅后即焚」、Diff 三级裁剪与行号映射、本地 Secret Redactor（正则 + Shannon 熵）、4 个 MCP 只读代码工具、LangGraph 四节点（Preprocess / ContextExplorer / DraftReviewer / CriticFilter）、Postgres Checkpoint、LLM 重试/JSON 修复/Fallback、行号校验与 Suggested Change 回写 |
| **M3 工程亮点** | SSE 实时思考流 + `Last-Event-ID` 断线补发、Redis + Lua 令牌桶限流（仓库/用户维度）、每日成本硬熔断、Docker 隔离沙箱（断网 / 只读挂载 / 1C 512M 64PIDs / 60s 强杀 / 零密钥环境变量）与测试失败回喂 Agent、极简 Web 观测控制台（游客只读、管理员凭证 / BYOK 内存透传不落库） |
| **M4 可观测与交付** | 49 条真实历史 Bug 修复离线评测集 + Baseline/Full Agent Eval 流水线、Langfuse 推理调用链 Trace（可选 No-op）、Go 网关压测工具与实测报告、生产级 `docker-compose.prod.yml`（仅暴露 443，Postgres/Redis 置于 `internal: true` 私有网络） |

## 技术栈

- **Go**：Gin、GORM + PostgreSQL、go-redis/v9、gRPC、Docker Engine SDK、slog
- **Python**：FastAPI 生态之外的轻量 gRPC（`grpcio`）、LangGraph + Postgres Checkpointer、MCP、Pydantic、OpenAI 兼容客户端、tree-sitter、Langfuse SDK
- **基础设施**：PostgreSQL 16、Redis 7（Stream / Lua）、Caddy 2、Docker Compose、gitleaks 提交前扫描

## 目录结构

```text
pr-review-agent/
├── gateway-go/                 # Go 网关与调度面
│   ├── cmd/{gateway,migrate,hello-client,loadtest}/
│   ├── internal/{api,byok,config,events,github,lease,logging,model,preempt,queue,ratelimit,review,sandbox,service,store,worker}/
│   └── Dockerfile
├── agent-py/                   # Python Agent 推理与评测面
│   ├── app/{graph,llm,workspace,diff_parser,secret_redactor,code_tools,tracing}.py
│   ├── eval/                   # 离线评测数据集、构建脚本、指标与 Runner
│   ├── tests/                  # 44 个单元/集成测试
│   ├── server.py / mcp_server.py
│   └── Dockerfile
├── proto/reviewer/v1/          # gRPC 跨语言契约
├── web/                        # 极简 Web 观测控制台（纯静态单页）
├── deploy/                     # 开发/生产 Compose、Caddyfile、部署说明
├── docs/                       # 需求分析、任务清单、压测报告、简历、面试复盘、演示脚本
├── scripts/                    # proto 生成、M0.3 验收、网关压测脚本
└── .githooks/                  # pre-commit gitleaks、post-commit 自动推送
```

## 快速开始（本地开发）

### 1. 环境要求

- Go 1.27+、Python 3.12+（推荐 `uv`）、Docker Desktop、`protoc`（仅修改 proto 时需要）、`gitleaks`、`ripgrep`

### 2. 启动基础设施

```bash
docker compose -f deploy/docker-compose.dev.yml up -d
cd gateway-go && go run ./cmd/migrate
```

### 3. 安装 Python 依赖

```bash
cd agent-py
uv venv --python 3.12 .venv
uv pip install --python .venv/bin/python -r requirements.txt
# 国内网络可追加：-i https://mirrors.aliyun.com/pypi/simple/
```

### 4. 启动 Python Agent 与 Go 网关

```bash
# 终端 A：Python Agent（无 LLM_API_KEY 或 PR_REVIEW_MOCK=1 时走模拟流）
cd agent-py
PYTHONPATH=gen .venv/bin/python server.py --port 50051
# 真实 LLM：export LLM_API_KEY=... LLM_BASE_URL=... LLM_MODEL=...

# 终端 B：Go 网关（HTTP + Redis Stream Worker 池）
cd gateway-go
GITHUB_WEBHOOK_SECRET=change-me WORKER_COUNT=4 go run ./cmd/gateway
```

打开 Web 观测台：`http://localhost:8080/`（默认 `HTTP_ADDR=:8080`）。

## 网关接口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| `POST` | `/api/v1/webhooks/github` | GitHub Webhook：HMAC-SHA256 验签、Delivery 幂等、`/review` 审批命令、Fork 外部 PR 待审批 |
| `GET` | `/api/v1/tasks?limit=50` | 任务列表（游客只读） |
| `GET` | `/api/v1/tasks/:id` | 任务详情 + 缺陷列表（支持数字 ID 或 `task_no`） |
| `GET` | `/api/v1/tasks/:id/events` | SSE 实时思考流；支持 `Last-Event-ID` 请求头或 `last_event_id` 查询参数断线补发 |
| `GET` | `/api/v1/stats` | 任务数、Token 消耗、成本与当日预算熔断状态 |
| `POST` | `/api/v1/review` | 手动触发新审查：需 `X-Admin-Token` 管理员凭证或临时 BYOK（内存透传，不落库/日志） |
| `GET` | `/`、`/static/*` | Web 观测控制台静态资源 |
| `GET` | `/healthz` | 健康检查 |

## 关键配置

完整模板见 [`.env.example`](.env.example) 与 [`deploy/.env.prod.example`](deploy/.env.prod.example)。

| 分类 | 变量 |
| --- | --- |
| 网关基础 | `HTTP_ADDR`、`POSTGRES_DSN`、`REDIS_ADDR`、`AGENT_GRPC_ADDR`、`WORKER_COUNT`、`LOG_LEVEL`、`WEB_DIR` |
| GitHub | `GITHUB_WEBHOOK_SECRET`、`GITHUB_TOKEN`、`GITHUB_API_BASE`、`GIT_REPO_BASE_URL` |
| 控制台鉴权 | `ADMIN_TOKEN` |
| LLM | `LLM_API_KEY`、`LLM_BASE_URL`、`LLM_MODEL`、`LLM_FALLBACK_MODEL`、`PR_REVIEW_MOCK` |
| 限流/预算 | `RATE_LIMIT_CAPACITY`、`RATE_LIMIT_REFILL_PER_SEC`、`TASK_TOKEN_COST`、`DAILY_BUDGET_CNY`、`INPUT_PRICE_PER_MILLION`、`OUTPUT_PRICE_PER_MILLION` |
| 沙箱 | `SANDBOX_ENABLED`、`SANDBOX_GO_IMAGE`、`SANDBOX_PY_IMAGE`、`SANDBOX_GO_CMD`、`SANDBOX_PY_CMD`、`SANDBOX_TIMEOUT_SECONDS` |
| 可观测 | `LANGFUSE_PUBLIC_KEY`、`LANGFUSE_SECRET_KEY`、`LANGFUSE_HOST`、`LANGFUSE_ENVIRONMENT` |

## 测试与验收

```bash
# Python 单测（44 个，含真实 PG Checkpoint、Eval、Tracing）
cd agent-py && .venv/bin/python -m unittest discover -s tests

# Go 编译 / 静态检查 / 全量测试（含真实 PG/Redis 与 Docker 沙箱集成测试）
cd gateway-go && go build ./... && go vet ./... && go test ./...

# M0.3 双栈流式链路 + 跨语言取消验收
./scripts/verify_m03.sh

# M4.2 网关压测（Webhook 洪峰 + 百级 SSE + 内存采样）
./scripts/bench_gateway.sh
```

## 离线 Eval 评测

数据集：`agent-py/eval/dataset/samples.jsonl`，从 5 个开源仓库（click / requests / werkzeug / itsdangerous / markupsafe）的 **49 条真实历史 Bug 修复 Commit** 构造；对修复 Diff 做反向得到「引入 Bug 的 PR Diff」，Ground Truth 为修复涉及文件与修复前含 Bug 行号（±3 行容差）+ 真实 Commit Message 根因。

```bash
cd agent-py
export LLM_API_KEY=... LLM_BASE_URL=... LLM_MODEL=...
.venv/bin/python eval/run_eval.py --tag full
```

对比实验：**Baseline（单次裸塞 Diff）** vs **Full Agent（脱敏 + 跨文件 MCP 工具 + Draft + Critic 反思）**，输出 Recall、Precision、平均耗时、平均 Token 与单次成本，自动生成 Markdown/JSON 报告到 `eval/results/`。

### 真实 LLM 全量评测结果（49 条）

数据集：`agent-py/eval/dataset/samples.jsonl`，来自 click / requests / werkzeug / itsdangerous / markupsafe 共 5 个仓库的 49 条真实历史 Bug 修复 Commit；使用官方 DeepSeek API（`deepseek-chat`，`https://api.deepseek.com/v1`，失败不重试、单样本硬超时 120s）跑全量 `both` 模式：

| 指标 | Baseline（单次裸塞 Diff） | Full Agent（跨文件工具 + Critic） | 变化 |
| --- | --- | --- | --- |
| 样本数 | 49 | 49 | — |
| 检出率 Recall（命中样本 / 总样本） | **81.6%**（40/49） | **75.5%**（37/49） | -6.1pp |
| 有效率 Precision（命中预测 / 总预测） | **95.8%**（68/71） | **92.8%**（64/69） | -3.0pp |
| 命中样本数 | 40 | 37 | -3 |
| 平均耗时（秒） | 1.67 | 5.25 | +213.5% |
| 平均输入 Tokens | 576 | 5,968 | +936.7% |
| 平均输出 Tokens | 350 | 764 | +118.0% |
| 单次平均成本（¥，估算） | ¥0.00395 | ¥0.01805 | +356.4% |
| 错误数 | 0 | 0 | — |

**结果分析**：本次全量 49 条样本 **0 错误**。Full Agent 平均执行约 2.04 轮跨文件工具调用；Critic 诊断显示 72 条候选中仅 3 条被 Critic 明确丢弃（其余 69 条保留），因此召回略低于 Baseline 的主要原因不是 Critic 误杀，而是 **10 条样本 Draft 阶段本身输出 0 条候选**；同时 Full Agent 有 5 条误报导致 Precision 略低。Baseline 在这类单文件小 Bug 样本上已很强且单次成本仅约 ¥0.004、耗时约 1.7s；Full Agent 的跨文件探索与反思在复杂 PR 上更有价值，但当前在这批样本上成本约为 Baseline 的 4.6 倍、耗时约 3.1 倍。后续优化重点：提升 Draft 阶段召回、降低误报，并针对复杂多文件 PR 扩充评测集。结果文件：`agent-py/eval/results/eval-20261229-014307-full-49-real.{md,json}`（已 gitignore）。

> 说明：评测流水线、数据集与报告生成已就绪，Fake LLM 下的端到端流水线由单测覆盖。

## 压测结果（实测）

完整报告见 [`docs/benchmark.md`](docs/benchmark.md)，原始数据在 `docs/benchmark-results/`。

| 场景 | 结果 |
| --- | --- |
| Webhook 洪峰（500 请求 / 50 并发） | **2,213 RPS**，全部 202，P50 16.7ms / P95 69.3ms / P99 80.0ms |
| SSE 历史回放（100 并发，100 事件） | 100/100 成功，首帧 P95 36.6ms，完整回放 P95 40.5ms |
| SSE 长连接（200 并发保持 5s） | 200/200 成功，首帧 P95 36.5ms |
| 网关进程 RSS | 基线 29.8MB → 峰值 **61.8MB** |

> 环境：Apple M3 本地单进程网关 + mock Agent + 本地 Docker PG/Redis；压测发现并修复了百级 SSE 下的 PostgreSQL 连接风暴（连接池上限）、终态回放白等 1s、轮询压力三个问题。

## 可观测性

- **SSE 事件总线**：Worker 将 gRPC 事件写入带 TTL 的 Redis Stream，Web 端实时展示思考 / 工具调用 / 最终结论 / Token 用量，支持 F5 刷新后按 `Last-Event-ID` 无缝续传。
- **Langfuse Trace**：可选开启（未配置 Key 自动 No-op），记录根 Trace → 图节点 Span → LLM Generation / MCP Tool Span，包含 Token、耗时、错误状态与 `findings_count` score，上报前统一脱敏。
- **结构化日志**：Go `slog` JSON + 全局脱敏 Handler，密钥与敏感字段掩码。

## 生产部署（内网收敛）

见 [`deploy/README.md`](deploy/README.md)。核心安全设计：

- 仅 Caddy 暴露 **443**（HTTPS + SSE 透传 + 安全响应头），其余服务无宿主机端口
- PostgreSQL / Redis 仅位于 `internal: true` 私有网络，无外网出口
- Agent 主网络为 `internal`，仅通过 `egress` 网络出站调用 LLM（纯内网可移除并指向内网模型）
- 零硬编码密钥：`.env.prod` 已 gitignore，提交前由 `gitleaks` 扫描
- 已实测完整生产栈启动：仅 Caddy 发布 443，全部服务 healthy，HTTPS 访问 `/healthz`、`/api/v1/stats`、Web 控制台、手动 BYOK 触发任务与 SSE 全链路通过

## 安全与成本防线

1. **Webhook 验签 + 幂等**：非法签名毫秒级拒绝；Delivery 幂等防重放。
2. **只读演示 + BYOK**：游客仅可查看历史回放与实时轨迹；触发新任务需管理员凭证或临时 BYOK（进程内存一次性取出，不落库、不写日志、响应不回显）。
3. **令牌桶 + 预算硬熔断**：Redis Lua 原子扣减（仓库/用户维度）；每日成本触及硬顶自动熔断，Worker 调用 LLM 前二次拦截。
4. **代码隐私**：外发前本地正则 + 高熵检测脱敏为 `[REDACTED_SECRET]`；临时工作区任务结束强制清理；PostgreSQL 仅存问题行号与文字建议。
5. **沙箱隔离**：`--network=none`、只读源码挂载、只读根文件系统、`1 CPU / 512MB / 64 PIDs`、CapDrop ALL、无宿主机环境变量、超时强杀。

## 文档索引

- [需求分析](docs/requirements_analysis.md)
- [任务清单](docs/task_list.md)
- [离线评测说明](agent-py/eval/README.md)
- [网关压测报告](docs/benchmark.md)
- [生产部署说明](deploy/README.md)
- [演示脚本与截图清单](docs/demo_script.md)
- [简历项目经历（后端 / AI 应用双版本）](docs/resume.md)
- [面试高频追问与八股复盘](docs/interview_qa.md)

## 已知限制与后续方向

- 离线 Eval 的真实 LLM 全量对比数据尚未生成（需配置 API Key 后运行）；截图/GIF 需按演示脚本在真实 PR 上录制。
- 多实例部署下 BYOK 进程内存储要求任务路由到创建它的网关实例，可扩展为共享加密临时存储。
- 沙箱默认关闭，生产启用需挂载 Docker socket 或独立沙箱节点，建议进一步使用 gVisor / Firecracker 强化隔离。
- 同 PR 抢占依赖进程内取消注册表，多实例场景可接入 Redis Pub/Sub 广播取消信号。
