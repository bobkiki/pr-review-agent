package main

import (
	"log"

	"github.com/joho/godotenv"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/config"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/store"
)

func main() {
	// .env 可选，不存在时忽略
	_ = godotenv.Load("../.env", ".env")

	cfg := config.Load()
	db, err := store.Open(cfg.PostgresDSN)
	if err != nil {
		log.Fatalf("%v", err)
	}
	if err := store.AutoMigrate(db); err != nil {
		log.Fatalf("%v", err)
	}

	tables, err := db.Migrator().GetTables()
	if err != nil {
		log.Fatalf("读取表列表失败: %v", err)
	}
	log.Printf("迁移完成，当前表：%v", tables)
}
