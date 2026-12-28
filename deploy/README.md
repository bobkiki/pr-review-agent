# M4.3 生产级内网收敛部署

`docker-compose.prod.yml` 用于本地完整演示或单机生产部署，核心原则是**最小暴露面**：

- 仅 `caddy` 对外发布 **443** 端口（HTTPS 终止 + 反向代理 + SSE 透传）
- `postgres`、`redis` 仅接入 `internal: true` 私有网络，**无任何宿主机端口映射**
- `agent-py` 主网络为 `internal`（访问 PostgreSQL 等全部走内网），无端口映射；另挂 `egress` 网络仅用于出站调用外部 LLM API
  - 完全内网/金融合规场景：移除 `agent-py` 的 `egress` 网络，并将 `LLM_BASE_URL` 指向内网 `vLLM / Ollama`
- `gateway` 同时接入 `edge`（供 Caddy 反代）与 `internal`（访问 PG / Redis / Agent），不直接暴露端口
- 所有镜像以非 root 用户运行；Web 静态页打包进网关镜像，无需额外 Nginx 静态站点

## 网络拓扑

```
Internet / 浏览器 / GitHub Webhook
        │  HTTPS :443（唯一暴露端口）
        ▼
     [caddy] ── edge ── [gateway] ── internal ── [postgres]
                           │              ├──── [redis]
                           │              └──── [agent-py] ── egress ──▶ LLM API
                           └───────────────────────────────┘
```

## 快速启动

```bash
cp deploy/.env.prod.example deploy/.env.prod
# 编辑 deploy/.env.prod：至少设置 POSTGRES_PASSWORD、GITHUB_WEBHOOK_SECRET、
# GITHUB_TOKEN、LLM_API_KEY、ADMIN_TOKEN；本地演示 SITE_ADDRESS=localhost

docker compose -f deploy/docker-compose.prod.yml --env-file deploy/.env.prod up -d --build

# 健康检查（本地 Caddy 使用内部自签证书，需 -k）
curl -k https://localhost/healthz
curl -k https://localhost/api/v1/stats
# 浏览器访问 https://localhost/ （自签证书需手动信任）
```

查看日志/状态：

```bash
docker compose -f deploy/docker-compose.prod.yml --env-file deploy/.env.prod ps
docker compose -f deploy/docker-compose.prod.yml --env-file deploy/.env.prod logs -f gateway
```

## 正式域名 HTTPS

本地演示使用 `deploy/Caddyfile` 中的 `tls internal`（Caddy 内部 CA 自签证书，仅监听 443）。
绑定正式域名时：

1. 将 `SITE_ADDRESS` 设置为正式域名（如 `pr-review.example.com`）；
2. 将 `deploy/Caddyfile` 中 `tls internal` 改为 `tls your@email.com`（Caddy 自动申请 Let's Encrypt 证书；HTTP-01 验证需要临时开放 80，或改用 DNS-01 / 挂载已有证书）；
3. 重新 `docker compose ... up -d --force-recreate caddy`。

## 安全与运维要点

- **零硬编码密钥**：密钥仅通过 `deploy/.env.prod`（已 gitignore）注入，镜像与仓库中不包含 `.env`；提交前仍由 `gitleaks` 扫描。
- **网络最小暴露**：`docker compose ps` 中只有 `caddy` 显示 `0.0.0.0:443->443/tcp`；PG/Redis/Agent/Gateway 均无 `ports`。
- **SSE 透传**：Caddy `reverse_proxy` 配置 `flush_interval -1`，避免代理缓冲导致实时思考流延迟。
- **安全响应头**：HSTS、`X-Content-Type-Options`、`X-Frame-Options`、`Referrer-Policy` 由 Caddy 统一添加，并隐藏 `Server`。
- **成本与盗刷防线**：Webhook HMAC 验签 + Redis 幂等 + 令牌桶限流 + 每日预算硬熔断 + BYOK 内存透传。
- **沙箱说明**：`SANDBOX_ENABLED` 默认 `false`；如需启用需为 gateway 挂载 Docker socket（`/var/run/docker.sock`）或独立沙箱节点，生产请谨慎评估权限边界。
- **数据持久化**：`pg_prod_data`、`redis_prod_data`、`caddy_data` 均为独立卷，升级镜像不丢数据。
