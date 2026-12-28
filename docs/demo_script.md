# 演示脚本与截图/GIF 清单（M4.4）

用于录制 README 所需的真实 PR 抓 Bug 截图/GIF，以及面试现场快速演示。

## 一、本地演示准备

```bash
# 1. 基础设施
docker compose -f deploy/docker-compose.dev.yml up -d
cd gateway-go && go run ./cmd/migrate && cd ..

# 2. Python Agent（真实 LLM 需配置 LLM_API_KEY / LLM_BASE_URL / LLM_MODEL）
cd agent-py && PYTHONPATH=gen .venv/bin/python server.py --port 50051

# 3. Go 网关
cd gateway-go && GITHUB_WEBHOOK_SECRET=change-me ADMIN_TOKEN=change-me WORKER_COUNT=4 go run ./cmd/gateway

# 4. 打开 Web 观测台
open http://localhost:8080/
```

## 二、演示脚本（约 5 分钟）

### 1. Web 观测台与游客只读（30s）
- 打开 `http://localhost:8080/`，展示顶部统计卡片（任务总数、今日 Token、今日成本/预算进度、累计成本）。
- 点击左侧历史任务，展示 SSE 时间线回放与右侧缺陷/修复建议面板。
- 说明：未登录游客只能只读查看，无法触发新任务。

### 2. 触发新审查与实时 SSE（60s）
- 在左侧「触发新审查」填写 `owner/repo`、PR 编号，选择管理员 Token 或临时 BYOK（输入后提交即清空，不落浏览器存储）。
- 提交后自动选中新任务，展示 `thinking → tool_call → tool_result → final_review → token_usage → done` 滚动时间线。
- **按 F5 刷新页面**：时间线恢复且通过 `Last-Event-ID` 只续传缺失事件，不丢日志、不重复。
- 录制 GIF：`docs/images/demo-sse.gif`（建议 1280×800，10~15fps）。

### 3. 行级 Review 回写 GitHub（60s）
- 准备一个测试 PR（故意引入一个空指针/除零/硬编码密钥问题）。
- 展示 GitHub PR 页面上的行级评论与 Suggested Change（可一键采纳），以及降级摘要路径。
- 截图：`docs/images/demo-pr-review.png`。

### 4. 密钥脱敏 DLP（30s）
- 在 PR 中提交一个高熵假密钥（如 `sk-` 开头的测试值，勿用真实密钥）。
- 展示 SSE 时间线/最终 findings 中该密钥被替换为 `[REDACTED_SECRET]`，并直接生成 CRITICAL 安全告警。

### 5. 沙箱单测失败排障（60s）
- 开启 `SANDBOX_ENABLED=true` 并提前 `docker pull golang:1.23-alpine`。
- 提交一个导致单测失败的 PR；展示沙箱以 `network=none` 运行 `go test ./...` 失败，报错堆栈进入 Agent，最终给出根因定位与修复建议。
- 截图：`docs/images/demo-sandbox.png`。

### 6. 限流与预算熔断（30s）
- 临时将 `DAILY_BUDGET_CNY` 调小或连续触发任务；展示 `429 Retry-After` / `503` 熔断响应与 Web 控制台预算进度条变红。
- 截图：`docs/images/demo-budget.png`。

### 7. 离线 Eval 与压测数据（60s）
- 展示 `agent-py/eval/dataset/samples.jsonl`（49 条真实历史 Bug 修复样本）与 `eval/run_eval.py` 生成的对比报告（真实 LLM 运行后填入数据）。
- 展示 `docs/benchmark.md` 实测数据：Webhook 2,213 RPS、200 并发 SSE、RSS 峰值 61.8MB。

### 8. 生产部署（30s）
```bash
docker compose -f deploy/docker-compose.prod.yml --env-file deploy/.env.prod up -d --build
docker compose -f deploy/docker-compose.prod.yml --env-file deploy/.env.prod ps
curl -k https://localhost/healthz
```
- 展示只有 caddy 暴露 443，其余服务无宿主机端口；展示 Caddy 反代下的 HTTPS + SSE。

## 三、README 素材清单

| 素材 | 路径 | 状态 |
| --- | --- | --- |
| 架构图 | README.md Mermaid | ✅ 已有 |
| Web 控制台截图 | `docs/images/demo-console.png` | ⬜ 录制后放入 |
| SSE 断线续传 GIF | `docs/images/demo-sse.gif` | ⬜ 录制后放入 |
| PR 行级 Review 截图 | `docs/images/demo-pr-review.png` | ⬜ 录制后放入 |
| 沙箱排障截图 | `docs/images/demo-sandbox.png` | ⬜ 录制后放入 |
| 压测数据 | `docs/benchmark.md` + `docs/benchmark-results/*.json` | ✅ 已有 |
| Eval 数据表 | 运行 `eval/run_eval.py` 后填入 README | ⬜ 需真实 LLM Key |

> 建议使用真实开源 PR（或自建测试仓库 PR）录制，避免使用真实密钥；截图/GIF 放入 `docs/images/` 后在 README 中引用。
