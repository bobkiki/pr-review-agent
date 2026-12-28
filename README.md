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
