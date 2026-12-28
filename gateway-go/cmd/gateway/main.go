package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	reviewerv1 "github.com/bobkiki/pr-review-agent/gateway-go/gen/reviewer/v1"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/api"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/byok"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/config"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/github"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/lease"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/logging"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/preempt"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/queue"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/ratelimit"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/review"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/sandbox"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/store"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/worker"
)

func main() {
	_ = godotenv.Load("../.env", ".env")
	cfg := config.Load()
	slog.SetDefault(logging.New(cfg.LogLevel, os.Stdout))

	db, err := store.Open(cfg.PostgresDSN)
	if err != nil {
		slog.Error("连接数据库失败", "error", err)
		os.Exit(1)
	}
	if err := store.AutoMigrate(db); err != nil {
		slog.Error("数据库迁移失败", "error", err)
		os.Exit(1)
	}
	rdb, err := store.OpenRedis(cfg.RedisAddr)
	if err != nil {
		slog.Error("连接 Redis 失败", "error", err)
		os.Exit(1)
	}

	// 连接 Python Agent gRPC 服务（惰性连接，真正调用时才拨号）
	conn, err := grpc.NewClient(cfg.GRPCAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		slog.Error("创建 Agent gRPC 客户端失败", "error", err)
		os.Exit(1)
	}
	defer conn.Close()
	agentClient := reviewerv1.NewReviewerClient(conn)

	registry := preempt.NewRegistry()
	eventStream := events.NewStream(rdb, 2*time.Hour)
	limiter := ratelimit.New(rdb, ratelimit.Config{
		BucketCapacity:    cfg.RateLimitCapacity,
		RefillPerSec:      cfg.RateLimitRefillSec,
		TaskTokenCost:     cfg.TaskTokenCost,
		DailyBudgetCNY:    cfg.DailyBudgetCNY,
		InputPricePerMil:  cfg.InputPricePerMil,
		OutputPricePerMil: cfg.OutputPricePerMil,
	})
	svc := service.NewTaskService(db, rdb, registry, limiter)
	byokStore := byok.NewStore(10 * time.Minute)

	consumerName := fmt.Sprintf("gateway-%d", os.Getpid())

	// GitHub REST 客户端始终初始化（公开仓库无 Token 也可拉取 PR Diff / Head SHA）；
	// 仅在配置了 GITHUB_TOKEN 时启用 PR Review 回写器。
	ghClient := github.NewClient(cfg.GitHubToken, cfg.GitHubAPIBase, nil)
	var poster *review.Poster
	if cfg.GitHubToken != "" {
		poster = review.NewPoster(ghClient)
	}
	router := api.NewRouter(cfg, svc, eventStream, byokStore, ghClient)
	var sandboxExec *sandbox.Executor
	if cfg.SandboxEnabled {
		runner, err := sandbox.NewRunner(sandbox.DefaultConfig())
		if err != nil {
			slog.Warn("初始化 Docker 沙箱失败，将跳过沙箱执行", "error", err)
		} else {
			defer runner.Close()
			sandboxExec = sandbox.NewExecutor(sandbox.ExecutorConfig{
				Runner:  runner,
				Clone:   sandbox.CloneConfig{RepoBaseURL: cfg.GitRepoBaseURL, GitHubToken: cfg.GitHubToken},
				GoImage: cfg.SandboxGoImage,
				PyImage: cfg.SandboxPyImage,
				GoCmd:   cfg.SandboxGoCmd,
				PyCmd:   cfg.SandboxPyCmd,
				Timeout: time.Duration(cfg.SandboxTimeoutSeconds) * time.Second,
				Enabled: true,
			})
		}
	}
	processor := worker.NewProcessor(db, agentClient, rdb, registry, consumerName, ghClient, poster, eventStream, limiter, sandboxExec, byokStore)
	consumer := queue.NewConsumer(rdb, consumerName, cfg.WorkerCount, processor.Process)

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 启动 Redis Stream 消费组与 Worker 池
	consumerDone := make(chan error, 1)
	go func() {
		slog.Info("Worker 池已启动", "consumer", consumerName, "workers", cfg.WorkerCount)
		consumerDone <- consumer.Run(ctx)
	}()

	// 启动前及周期性回收租约过期的僵尸任务
	if n, err := lease.ReapStaleTasks(ctx, db, rdb); err != nil {
		slog.Warn("启动时回收僵尸任务失败", "error", err)
	} else if n > 0 {
		slog.Info("启动时已回收僵尸任务", "count", n)
	}
	lease.StartReaper(ctx, db, rdb, 15*time.Second)

	go func() {
		slog.Info("Go 网关已启动", "addr", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("HTTP 服务异常退出", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("收到退出信号，开始优雅停机")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Warn("HTTP 优雅停机失败", "error", err)
	}

	// 等待在途任务处理完成
	select {
	case err := <-consumerDone:
		if err != nil {
			slog.Warn("Worker 池退出异常", "error", err)
		} else {
			slog.Info("Worker 池已优雅退出")
		}
	case <-time.After(15 * time.Second):
		slog.Warn("等待在途任务超时，强制退出")
	}

	_ = rdb.Close()
}
