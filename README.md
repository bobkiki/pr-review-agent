# pr-review-agent

GitHub PR 智能审查与自动化排障 Agent。

- **Go 网关**（`gateway-go/`）：Webhook 验签、幂等、Redis Stream 异步队列、并发取消、SSE 流式网关、限流熔断、Docker 沙箱管控
- **Python Agent**（`agent-py/`）：LangGraph 状态图编排、MCP 代码上下文探索、Reflection 反思降噪、离线 Eval
- **Proto 契约**（`proto/`）：gRPC 跨语言接口
- **部署**（`deploy/`）：Docker Compose 编排
- **Web 观测台**（`web/`）：极简 SSE 实时追踪面板
- **可观测性**：Langfuse 推理调用链 Trace（可选）+ Go 网关压测脚本与报告

## 文档

- [需求分析](docs/requirements_analysis.md)
- [任务清单](docs/task_list.md)
- [离线评测说明](agent-py/eval/README.md)
- [网关压测报告](docs/benchmark.md)
- [生产部署说明](deploy/README.md)

## 开发环境要求

- Go 1.23+
- Python 3.12+（推荐 `uv`）
- Docker Desktop
- `protoc`
- `ripgrep`（`rg`）
- `gitleaks`（提交前密钥扫描）

## 本地基础设施

```bash
docker compose -f deploy/docker-compose.dev.yml up -d

# 执行数据库迁移（review_tasks / review_findings）
cd gateway-go && go run ./cmd/migrate
```

## 运行 Python 单元测试

```bash
cd agent-py && .venv/bin/python -m unittest discover -s tests -v
```

## 运行网关（M1）

```bash
# 终端 A：启动 Python Agent 模拟服务
cd agent-py && PYTHONPATH=gen .venv/bin/python server.py --port 50051

# 终端 B：启动 Go 网关（HTTP + Redis Stream Worker 池）
cd gateway-go && GITHUB_WEBHOOK_SECRET=change-me WORKER_COUNT=4 go run ./cmd/gateway
```

网关接口：

- `POST /api/v1/webhooks/github`：GitHub Webhook（HMAC-SHA256 验签 + Delivery 幂等）
- `GET /api/v1/tasks` / `GET /api/v1/tasks/:id`：任务列表与详情（游客只读）
- `GET /api/v1/tasks/:id/events`：SSE 实时思考流（支持 `Last-Event-ID` / `last_event_id` 断线补发）
- `GET /api/v1/stats`：任务数、Token 消耗与当日预算统计
- `POST /api/v1/review`：手动触发审查（需 `X-Admin-Token` 管理员凭证，或请求体传临时 BYOK Key，仅内存透传不落库）
- `GET /`：Web 观测控制台（`web/` 静态单页）
- `GET /healthz`：健康检查

## Web 观测控制台

启动网关后访问 `http://localhost:8080/`（默认 `HTTP_ADDR=:8080`）：

- 游客默认只读：可查看任务列表、历史回放、SSE 实时思考/工具时间线与 Token 统计
- 触发新审查：填写管理员凭证（环境变量 `ADMIN_TOKEN`）或临时 BYOK（API Key 仅内存一次性透传给 Agent，不写数据库/Redis/日志，提交后前端立即清空）
- 页面按 F5 刷新会携带 `Last-Event-ID` / 缓存事件无缝续传

## M0.3 双栈流式链路验证

```bash
# 1. 生成 Go / Python gRPC 桩代码（需要 protoc、protoc-gen-go、protoc-gen-go-grpc）
./scripts/gen_proto.sh

# 2. 安装 Python 依赖（首次）
cd agent-py && uv venv --python 3.12 .venv \
  && uv pip install --python .venv/bin/python -r requirements.txt

# 3. 一键验收（流式接收 + 跨语言取消）
./scripts/verify_m03.sh
```

手动运行：

```bash
# 终端 A：启动 Python Agent 模拟服务
cd agent-py && PYTHONPATH=gen .venv/bin/python server.py --port 50051

# 终端 B：Go Client 正常接收
go run ./cmd/hello-client --addr localhost:50051
# 终端 B：收到 2 条后主动取消
go run ./cmd/hello-client --addr localhost:50051 --cancel-after 2
```

## 目录结构

```
.
├── agent-py/      # Python Agent 与评测
├── deploy/        # 容器与本地编排
├── docs/          # 需求与任务文档
├── gateway-go/    # Go 网关与调度
├── proto/         # gRPC Protobuf 契约
└── web/           # 极简观测控制台
```
