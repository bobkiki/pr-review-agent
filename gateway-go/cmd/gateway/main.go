package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/api"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/config"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/store"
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

	svc := service.NewTaskService(db, rdb)
	router := api.NewRouter(cfg, svc)

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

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
	_ = rdb.Close()
}
