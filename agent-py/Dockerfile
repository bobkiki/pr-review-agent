# syntax=docker/dockerfile:1
# 构建上下文：agent-py/ 目录
FROM python:3.12-slim AS runtime

ARG PIP_INDEX_URL=https://pypi.org/simple
ARG APT_MIRROR=deb.debian.org

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PYTHONPATH=/app/gen

WORKDIR /app

# git 用于临时工作区克隆 / git blame；ripgrep 用于 MCP 代码检索工具
RUN if [ "${APT_MIRROR}" != "deb.debian.org" ]; then \
        sed -i "s|deb.debian.org|${APT_MIRROR}|g" /etc/apt/sources.list.d/debian.sources; \
    fi \
    && apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata git ripgrep \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --uid 10001 appuser

COPY requirements.txt ./
RUN pip install --no-cache-dir --index-url "${PIP_INDEX_URL}" -r requirements.txt

COPY app ./app
COPY gen ./gen
COPY server.py ./
COPY mcp_server.py ./

USER appuser
EXPOSE 50051

HEALTHCHECK --interval=10s --timeout=3s --start-period=15s --retries=10 \
    CMD python -c "import socket; s=socket.create_connection(('127.0.0.1', 50051), 2); s.close()"

CMD ["python", "server.py", "--host", "0.0.0.0", "--port", "50051"]
