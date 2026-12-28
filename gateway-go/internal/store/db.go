package store

import (
	"fmt"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
)

// Open 建立 PostgreSQL 连接。
func Open(dsn string) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("连接 PostgreSQL 失败: %w", err)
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
