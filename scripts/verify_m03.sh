#!/usr/bin/env bash
# M0.3 验收脚本：验证 Server Streaming 与跨语言 context 取消
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PORT="${PORT:-50051}"
LOG="$(mktemp -t pr-review-m03-XXXXXX.log)"

cd "$ROOT/agent-py"
PYTHONPATH=gen .venv/bin/python server.py --port "$PORT" --event-count 5 --interval 0.2 >"$LOG" 2>&1 &
SERVER_PID=$!
trap 'kill "$SERVER_PID" 2>/dev/null || true' EXIT
sleep 1.5

echo "== 1. 正常流式接收 =="
cd "$ROOT/gateway-go"
OUT="$(go run ./cmd/hello-client --addr "localhost:$PORT")"
echo "$OUT"
echo "$OUT" | grep -q "共收到 5 条事件" || { echo "FAIL: 未收到 5 条事件"; exit 1; }

echo "== 2. 中途取消 =="
OUT2="$(go run ./cmd/hello-client --addr "localhost:$PORT" --cancel-after 2)"
echo "$OUT2"
echo "$OUT2" | grep -q "共收到 2 条事件" || { echo "FAIL: 取消后仍收到多余事件"; exit 1; }
sleep 1

echo "== 3. 校验 Python 侧感知取消且无残留 handler =="
cat "$LOG"
grep -q "CancelledError" "$LOG" || { echo "FAIL: Python 侧未感知取消"; exit 1; }
grep -q "active=0 cancelled=1" "$LOG" || { echo "FAIL: handler 未清理"; exit 1; }

echo "M0.3 验收通过 ✅"
