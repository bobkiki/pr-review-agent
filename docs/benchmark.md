# M4.2 网关并发压测报告

## 测试环境

| 项 | 配置 |
| --- | --- |
| 机器 | Apple M3（Darwin arm64） |
| Go | go1.27.5 darwin/arm64 |
| 网关 | 单进程 `cmd/gateway`，`WORKER_COUNT=8`，`LOG_LEVEL=warn`，沙箱关闭 |
| Python Agent | 本地 gRPC mock 服务（`PR_REVIEW_MOCK=1 --event-count 1 --interval 0`） |
| 存储 | Docker 本地 PostgreSQL 16 + Redis 7 |
| 压测工具 | `gateway-go/cmd/loadtest`（Go 标准库 HTTP 客户端，自研延迟分位统计） |
| 压测脚本 | `scripts/bench_gateway.sh`（自动启动/清理服务与压测数据、每 0.1s 采样网关 RSS） |
| 测试时间 | 2026-12-28 19:24 CST |

> 说明：为聚焦网关自身吞吐与 SSE 并发能力，压测时放宽了限流/预算配置（`RATE_LIMIT_CAPACITY=100000000`、`TASK_TOKEN_COST=1`、`DAILY_BUDGET_CNY=100000`），并让 Worker 连接快速响应的 mock Agent，避免真实 LLM 延迟成为瓶颈。

## 压测场景与结果

### 1. Webhook 突发洪峰

- 场景：500 个合法签名的 `pull_request.opened` Webhook，50 并发，覆盖 HMAC-SHA256 验签、Delivery 幂等键写入、限流/预算检查、PostgreSQL 落库、Redis Stream 入队。
- 原始结果：[benchmark-results/webhook.json](benchmark-results/webhook.json)

| 指标 | 结果 |
| --- | --- |
| 请求数 / 并发 | 500 / 50 |
| 总耗时 | 0.226 s |
| 吞吐（RPS） | **2,213 req/s** |
| 状态码 | 全部 202（500/500），错误 0 |
| 延迟 P50 / P95 / P99 | **16.7 ms / 69.3 ms / 80.0 ms** |
| 最大延迟 | 82.4 ms |

### 2. SSE 历史回放（百级并发）

- 场景：预置 1 个 `COMPLETED` 任务 + 100 条 Redis Stream 事件，100 个并发 SSE 连接从开始回放到收到 `done` 关闭。
- 原始结果：[benchmark-results/sse-replay.json](benchmark-results/sse-replay.json)

| 指标 | 结果 |
| --- | --- |
| 并发连接数 | 100 |
| 成功 / 失败 | **100 / 0** |
| 首帧延迟 P50 / P95 / P99 | **24.9 ms / 36.6 ms / 39.6 ms** |
| 完整回放延迟 P50 / P95 / P99 | **37.7 ms / 40.5 ms / 41.0 ms** |
| 平均接收事件数 | 102（100 条历史事件 + final_review + done） |

### 3. SSE 长连接保持（200 并发）

- 场景：预置 1 个 `RUNNING` 任务 + 20 条事件，200 个并发 SSE 连接保持 5 秒（验证长连接并发承载与首帧响应）。
- 原始结果：[benchmark-results/sse-hold.json](benchmark-results/sse-hold.json)

| 指标 | 结果 |
| --- | --- |
| 并发连接数 | 200 |
| 成功建立 / 失败 | **200 / 0** |
| 首帧延迟 P50 / P95 / P99 | **25.8 ms / 36.5 ms / 38.0 ms** |

### 4. 网关进程内存占用（RSS）

| 阶段 | RSS |
| --- | ---: |
| 启动后基线 | 29.8 MB |
| Webhook 500 请求后 | 54.2 MB |
| SSE 100 并发回放后 | 55.6 MB |
| SSE 200 并发长连接后 | **61.8 MB（全程峰值）** |

## 压测中发现并修复的问题

1. **数据库连接池无上限导致百级 SSE 并发打满 PostgreSQL 连接**：初版 200 并发 SSE 时出现 `FATAL: sorry, too many clients already`（HTTP 500）。已在 `internal/store/db.go` 设置 `MaxOpenConns=25`、`MaxIdleConns=25`、`ConnMaxLifetime=30m`。
2. **SSE 历史回放无谓等待 1 秒**：任务已终态时原实现仍会进入 `XREAD BLOCK` 等待一轮；已在 `internal/api/sse.go` 增加终态快速返回路径。
3. **SSE 终态轮询压力**：优先识别事件流中的 `status` 终态事件立即结束，DB 状态检查降频为每 2s 兜底一次（覆盖 `SUPERSEDED` 等无 status 事件的场景），并避免客户端断开后继续用已取消 context 查询数据库。

## 复现方式

```bash
# 需要本地 PostgreSQL / Redis 已启动（deploy/docker-compose.dev.yml）
./scripts/bench_gateway.sh
# 产物默认输出到 /tmp/pr-review-bench/
```

可用环境变量调整规模：`BENCH_WEBHOOK_REQUESTS`、`BENCH_WEBHOOK_CONCURRENCY`、`BENCH_SSE_CONCURRENCY`、`BENCH_SSE_HOLD_CONCURRENCY`、`BENCH_SSE_HOLD_SECONDS`。

## 简历可用表述（示例）

- Go 网关压测：本地单进程下 Webhook 洪峰吞吐 **2,213 RPS**（500 请求/50 并发，P95 69ms，0 错误）；支持 **200 并发 SSE 长连接**（首帧 P95 36ms），网关 RSS 峰值 **61.8MB**。
- 针对百级 SSE 并发暴露的数据库连接风暴，落地连接池上限、终态快速返回与事件驱动状态收敛，消除 HTTP 500 并降低 2s 轮询压力。
