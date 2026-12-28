# syntax=docker/dockerfile:1
# 构建上下文：仓库根目录（docker compose 中 context: ..）
FROM golang:1.27-alpine AS build

ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}
ENV CGO_ENABLED=0

WORKDIR /src
RUN apk add --no-cache ca-certificates

COPY gateway-go/go.mod gateway-go/go.sum ./
RUN go mod download

COPY gateway-go/ ./
RUN go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway

FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata git wget \
    && adduser -D -u 10001 app

WORKDIR /app
COPY --from=build /out/gateway /app/gateway
# Web 观测控制台静态资源（由网关直接托管）
COPY web /app/web

ENV HTTP_ADDR=:8080 \
    WEB_DIR=/app/web

USER app
EXPOSE 8080

ENTRYPOINT ["/app/gateway"]
