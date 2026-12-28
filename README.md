# pr-review-agent

GitHub PR 智能审查与自动化排障 Agent。

- **Go 网关**（`gateway-go/`）：Webhook 验签、幂等、Redis Stream 异步队列、并发取消、SSE 流式网关、限流熔断、Docker 沙箱管控
- **Python Agent**（`agent-py/`）：LangGraph 状态图编排、MCP 代码上下文探索、Reflection 反思降噪、离线 Eval
- **Proto 契约**（`proto/`）：gRPC 跨语言接口
- **部署**（`deploy/`）：Docker Compose 编排
- **Web 观测台**（`web/`）：极简 SSE 实时追踪面板

## 文档

- [需求分析](docs/requirements_analysis.md)
- [任务清单](docs/task_list.md)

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
- `GET /api/v1/tasks/:id/events`：SSE 实时思考流（支持 `Last-Event-ID` 断线补发）
- `GET /healthz`：健康检查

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
