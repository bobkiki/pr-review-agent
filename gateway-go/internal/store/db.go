package store

import (
	"fmt"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
)

// Open 建立 PostgreSQL 连接并限制连接池大小，避免百级 SSE 并发轮询耗尽数据库连接。
func Open(dsn string) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("连接 PostgreSQL 失败: %w", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(25)
		sqlDB.SetMaxIdleConns(25)
		sqlDB.SetConnMaxLifetime(30 * time.Minute)
		sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	}
	return db, nil
}

// AutoMigrate 迁移核心表结构。
func AutoMigrate(db *gorm.DB) error {
	if err := db.AutoMigrate(&model.ReviewTask{}, &model.ReviewFinding{}); err != nil {
		return fmt.Errorf("自动迁移失败: %w", err)
	}
	return nil
}
