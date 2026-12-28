package main

import (
	"context"
	"errors"
	"fmt"
	"log"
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
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/config"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/queue"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/store"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/worker"
)

func main() {
	_ = godotenv.Load("../.env", ".env")
	cfg := config.Load()

	db, err := store.Open(cfg.PostgresDSN)
	if err != nil {
		log.Fatalf("%v", err)
	}
	if err := store.AutoMigrate(db); err != nil {
		log.Fatalf("%v", err)
	}
	rdb, err := store.OpenRedis(cfg.RedisAddr)
	if err != nil {
		log.Fatalf("%v", err)
	}

	// 连接 Python Agent gRPC 服务（惰性连接，真正调用时才拨号）
	conn, err := grpc.NewClient(cfg.GRPCAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		log.Fatalf("创建 Agent gRPC 客户端失败: %v", err)
	}
	defer conn.Close()
	agentClient := reviewerv1.NewReviewerClient(conn)

	svc := service.NewTaskService(db, rdb)
	router := api.NewRouter(cfg, svc)

	processor := worker.NewProcessor(db, agentClient)
	consumerName := fmt.Sprintf("gateway-%d", os.Getpid())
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
		log.Printf("Worker 池已启动：consumer=%s workers=%d", consumerName, cfg.WorkerCount)
		consumerDone <- consumer.Run(ctx)
	}()

	go func() {
		log.Printf("Go 网关已启动：%s", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP 服务异常退出: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("收到退出信号，开始优雅停机...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP 优雅停机失败: %v", err)
	}

	// 等待在途任务处理完成
	select {
	case err := <-consumerDone:
		if err != nil {
			log.Printf("Worker 池退出异常: %v", err)
		} else {
			log.Printf("Worker 池已优雅退出")
		}
	case <-time.After(15 * time.Second):
		log.Printf("等待在途任务超时，强制退出")
	}

	_ = rdb.Close()
}
