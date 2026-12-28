#!/usr/bin/env bash
# 生成 Go 与 Python 的 gRPC 桩代码
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PROTO_DIR="$ROOT/proto"
GO_OUT="$ROOT/gateway-go/gen"
PY_OUT="$ROOT/agent-py/gen"

mkdir -p "$GO_OUT" "$PY_OUT"

# Go 桩代码
protoc \
  -I "$PROTO_DIR" \
  --go_out="$GO_OUT" --go_opt=paths=source_relative \
  --go-grpc_out="$GO_OUT" --go-grpc_opt=paths=source_relative \
  "$PROTO_DIR/reviewer/v1/reviewer.proto"

# Python 桩代码（使用 agent-py/.venv 中的 grpc_tools）
"$ROOT/agent-py/.venv/bin/python" -m grpc_tools.protoc \
  -I "$PROTO_DIR" \
  --python_out="$PY_OUT" \
  --grpc_python_out="$PY_OUT" \
  "$PROTO_DIR/reviewer/v1/reviewer.proto"

# grpc_tools 生成的 import 默认是绝对路径，这里补上 __init__.py 并修正为包内相对导入
touch "$PY_OUT/reviewer/__init__.py" "$PY_OUT/reviewer/v1/__init__.py" "$PY_OUT/__init__.py"
sed -i '' 's/^import reviewer\.v1\.reviewer_pb2 as reviewer_dot_v1_dot_reviewer__pb2$/from reviewer.v1 import reviewer_pb2 as reviewer_dot_v1_dot_reviewer__pb2/' \
  "$PY_OUT/reviewer/v1/reviewer_pb2_grpc.py"

echo "桩代码生成完成：$GO_OUT, $PY_OUT"
