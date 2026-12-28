package config

import (
	"os"
	"strconv"
)

// Config 聚合网关运行所需的配置，全部来自环境变量（本地可由 .env 注入）。
type Config struct {
	PostgresDSN string
	RedisAddr   string
	GRPCAddr    string
	HTTPAddr    string

	GitHubWebhookSecret string
	GitHubToken         string
	GitHubAPIBase       string

	DailyBudgetCNY float64
	WorkerCount    int
	LogLevel       string

	RateLimitCapacity  float64
	RateLimitRefillSec float64
	TaskTokenCost      float64
	InputPricePerMil   float64
	OutputPricePerMil  float64
}

func Load() Config {
	return Config{
		PostgresDSN:         getEnv("POSTGRES_DSN", "postgres://pr_review:pr_review@localhost:5432/pr_review?sslmode=disable"),
		RedisAddr:           getEnv("REDIS_ADDR", "localhost:6379"),
		GRPCAddr:            getEnv("AGENT_GRPC_ADDR", "localhost:50051"),
		HTTPAddr:            getEnv("HTTP_ADDR", ":8080"),
		GitHubWebhookSecret: getEnv("GITHUB_WEBHOOK_SECRET", ""),
		GitHubToken:         getEnv("GITHUB_TOKEN", ""),
		GitHubAPIBase:       getEnv("GITHUB_API_BASE", "https://api.github.com"),
		DailyBudgetCNY:      getEnvFloat("DAILY_BUDGET_CNY", 3),
		WorkerCount:         getEnvInt("WORKER_COUNT", 4),
		LogLevel:            getEnv("LOG_LEVEL", "info"),
		RateLimitCapacity:   getEnvFloat("RATE_LIMIT_CAPACITY", 200000),
		RateLimitRefillSec:  getEnvFloat("RATE_LIMIT_REFILL_PER_SEC", 1000),
		TaskTokenCost:       getEnvFloat("TASK_TOKEN_COST", 20000),
		InputPricePerMil:    getEnvFloat("INPUT_PRICE_PER_MILLION", 2),
		OutputPricePerMil:   getEnvFloat("OUTPUT_PRICE_PER_MILLION", 8),
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}

func getEnvFloat(key string, fallback float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}
