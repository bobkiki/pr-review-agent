#!/usr/bin/env bash
# M4.2 网关并发压测脚本：Webhook 洪峰 + 百级并发 SSE 连接 + 内存采样
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="${BENCH_TMP:-/tmp/pr-review-bench}"
mkdir -p "$TMP"
GW_PORT="${BENCH_GW_PORT:-18090}"
AGENT_PORT="${BENCH_AGENT_PORT:-50091}"
WEBHOOK_REQUESTS="${BENCH_WEBHOOK_REQUESTS:-500}"
WEBHOOK_CONCURRENCY="${BENCH_WEBHOOK_CONCURRENCY:-50}"
SSE_CONCURRENCY="${BENCH_SSE_CONCURRENCY:-100}"
SSE_HOLD_CONCURRENCY="${BENCH_SSE_HOLD_CONCURRENCY:-200}"
SSE_HOLD_SECONDS="${BENCH_SSE_HOLD_SECONDS:-5}"
WEBHOOK_SECRET="$(printf 'bench%s' '-secret')"

GW_PID=""
AGENT_PID=""
SAMPLER_PID=""
cleanup() {
  set +e
  [ -n "$SAMPLER_PID" ] && kill "$SAMPLER_PID" 2>/dev/null
  [ -n "$GW_PID" ] && kill "$GW_PID" 2>/dev/null
  [ -n "$AGENT_PID" ] && kill "$AGENT_PID" 2>/dev/null
  wait 2>/dev/null
  # 清理压测产生的 DB / Redis 数据
  docker exec pr-review-postgres psql -U pr_review -d pr_review -q -c \
    "DELETE FROM review_findings WHERE task_id IN (SELECT id FROM review_tasks WHERE repo_full_name LIKE 'bench/%'); DELETE FROM review_tasks WHERE repo_full_name LIKE 'bench/%';" >/dev/null 2>&1
  docker exec pr-review-redis sh -c "redis-cli --scan --pattern 'task:events:*' | xargs -r redis-cli DEL" >/dev/null 2>&1
  docker exec pr-review-redis sh -c "redis-cli --scan --pattern 'ratelimit:repo:bench/*' | xargs -r redis-cli DEL" >/dev/null 2>&1
  docker exec pr-review-redis sh -c "redis-cli --scan --pattern 'ratelimit:user:bench' | xargs -r redis-cli DEL" >/dev/null 2>&1
  docker exec pr-review-redis sh -c "redis-cli --scan --pattern 'webhook:delivery:bench-*' | xargs -r redis-cli DEL" >/dev/null 2>&1
}
trap cleanup EXIT

echo "[1/5] 构建二进制与启动模拟 Agent ..."
(cd "$ROOT/gateway-go" && go build -o "$TMP/gateway" ./cmd/gateway && go build -o "$TMP/loadtest" ./cmd/loadtest)
cd "$ROOT/agent-py"
env PYTHONPATH=gen PR_REVIEW_MOCK=1 .venv/bin/python server.py --host 127.0.0.1 --port "$AGENT_PORT" --event-count 1 --interval 0 > "$TMP/agent.log" 2>&1 &
AGENT_PID=$!
cd "$ROOT"
sleep 1

echo "[2/5] 启动网关（端口 :${GW_PORT}）..."
cd "$ROOT/gateway-go"
env HTTP_ADDR=":$GW_PORT" \
  GITHUB_WEBHOOK_SECRET="$WEBHOOK_SECRET" \
  GITHUB_TOKEN="" \
  AGENT_GRPC_ADDR="127.0.0.1:$AGENT_PORT" \
  WORKER_COUNT=8 \
  RATE_LIMIT_CAPACITY=100000000 \
  RATE_LIMIT_REFILL_PER_SEC=100000000 \
  TASK_TOKEN_COST=1 \
  DAILY_BUDGET_CNY=100000 \
  SANDBOX_ENABLED=false \
  ADMIN_TOKEN="bench-admin" \
  LOG_LEVEL=warn \
  "$TMP/gateway" > "$TMP/gateway.log" 2>&1 &
GW_PID=$!
cd "$ROOT"

for i in $(seq 1 50); do
  if curl -sf "http://127.0.0.1:$GW_PORT/healthz" >/dev/null; then break; fi
  sleep 0.2
done
if ! curl -sf "http://127.0.0.1:$GW_PORT/healthz" >/dev/null || ! kill -0 "$GW_PID" 2>/dev/null; then
  echo "网关启动失败：" >&2
  cat "$TMP/gateway.log" >&2
  exit 1
fi

RSS_FILE="$TMP/rss.log"
: > "$RSS_FILE"
( while kill -0 "$GW_PID" 2>/dev/null; do
    ps -o rss= -p "$GW_PID" 2>/dev/null | tr -d '[:space:]' >> "$RSS_FILE"
    echo >> "$RSS_FILE"
    sleep 0.1
  done ) &
SAMPLER_PID=$!
sleep 0.4

rss_mb() { awk '{ if ($1+0 > 0) { v=$1/1024; if (v > m) m=v } } END { printf "%.1f", m }' "$RSS_FILE"; }
rss_now() { tail -n 1 "$RSS_FILE" | awk '{printf "%.1f", ($1+0)/1024}'; }
echo "  基线 RSS: $(rss_now) MB"

echo "[3/5] Webhook 洪峰压测：${WEBHOOK_REQUESTS} 请求 / 并发 ${WEBHOOK_CONCURRENCY} ..."
"$TMP/loadtest" --mode webhook --url "http://127.0.0.1:$GW_PORT" --secret "$WEBHOOK_SECRET" \
  --requests "$WEBHOOK_REQUESTS" --concurrency "$WEBHOOK_CONCURRENCY" \
  --json-out "$TMP/webhook.json" > "$TMP/webhook.out"
cat "$TMP/webhook.out"
sleep 1
AFTER_WEBHOOK_RSS=$(rss_now)

echo "[4/5] SSE 历史回放并发压测：并发 ${SSE_CONCURRENCY}，100 条预置事件 ..."
"$TMP/loadtest" --mode sse --url "http://127.0.0.1:$GW_PORT" --sse-concurrency "$SSE_CONCURRENCY" \
  --sse-status completed --seed-events 100 --json-out "$TMP/sse-replay.json" > "$TMP/sse-replay.out"
cat "$TMP/sse-replay.out"
sleep 0.5
AFTER_REPLAY_RSS=$(rss_now)

echo "[5/5] SSE 长连接并发压测：并发 ${SSE_HOLD_CONCURRENCY}，保持 ${SSE_HOLD_SECONDS}s ..."
"$TMP/loadtest" --mode sse --url "http://127.0.0.1:$GW_PORT" --sse-concurrency "$SSE_HOLD_CONCURRENCY" \
  --sse-status running --seed-events 20 --hold-seconds "$SSE_HOLD_SECONDS" \
  --json-out "$TMP/sse-hold.json" > "$TMP/sse-hold.out"
cat "$TMP/sse-hold.out"
sleep 0.5
CURRENT_RSS=$(rss_now)
PEAK_RSS=$(rss_mb)

echo
echo "===== 内存采样（网关进程 RSS）====="
echo "基线: $(head -n 1 "$RSS_FILE" | awk '{printf "%.1f", ($1+0)/1024}') MB"
echo "Webhook 后: ${AFTER_WEBHOOK_RSS} MB"
echo "SSE 回放后: ${AFTER_REPLAY_RSS} MB"
echo "SSE 长连接后: ${CURRENT_RSS} MB"
echo "全程峰值: ${PEAK_RSS} MB"
echo "压测产物目录: $TMP"
