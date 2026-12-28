// 网关并发压测工具：覆盖 Webhook 突发洪峰与百级并发 SSE 连接场景。
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/store"
)

type latencyStats struct {
	Count int     `json:"count"`
	MinMS float64 `json:"min_ms"`
	AvgMS float64 `json:"avg_ms"`
	P50MS float64 `json:"p50_ms"`
	P95MS float64 `json:"p95_ms"`
	P99MS float64 `json:"p99_ms"`
	MaxMS float64 `json:"max_ms"`
}

func computeStats(values []float64) latencyStats {
	if len(values) == 0 {
		return latencyStats{}
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	var sum float64
	for _, v := range sorted {
		sum += v
	}
	pct := func(p float64) float64 {
		idx := int(float64(len(sorted)-1) * p)
		if idx < 0 {
			idx = 0
		}
		if idx >= len(sorted) {
			idx = len(sorted) - 1
		}
		return sorted[idx]
	}
	return latencyStats{
		Count: len(sorted),
		MinMS: sorted[0],
		AvgMS: sum / float64(len(sorted)),
		P50MS: pct(0.50),
		P95MS: pct(0.95),
		P99MS: pct(0.99),
		MaxMS: sorted[len(sorted)-1],
	}
}

type webhookSummary struct {
	Mode         string         `json:"mode"`
	Requests     int            `json:"requests"`
	Concurrency  int            `json:"concurrency"`
	TotalSec     float64        `json:"total_sec"`
	RPS          float64        `json:"rps"`
	StatusCodes  map[string]int `json:"status_codes"`
	Errors       int            `json:"errors"`
	Latency      latencyStats   `json:"latency"`
	SampleErrors []string       `json:"sample_errors,omitempty"`
}

func runWebhook(args *args) error {
	runID := time.Now().UnixNano()
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        args.concurrency * 2,
			MaxIdleConnsPerHost: args.concurrency * 2,
			MaxConnsPerHost:     args.concurrency * 2,
		},
	}
	jobs := make(chan int, args.requests)
	type result struct {
		ms     float64
		status int
		err    error
	}
	results := make(chan result, args.requests)
	var wg sync.WaitGroup
	for w := 0; w < args.concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				start := time.Now()
				status, err := sendWebhook(client, args, runID, i)
				results <- result{ms: float64(time.Since(start).Microseconds()) / 1000.0, status: status, err: err}
			}
		}()
	}
	startAll := time.Now()
	for i := 0; i < args.requests; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	close(results)
	totalSec := time.Since(startAll).Seconds()

	summary := webhookSummary{
		Mode: "webhook", Requests: args.requests, Concurrency: args.concurrency,
		TotalSec: totalSec, StatusCodes: map[string]int{},
	}
	latencies := make([]float64, 0, args.requests)
	for r := range results {
		if r.err != nil {
			summary.Errors++
			if len(summary.SampleErrors) < 5 {
				summary.SampleErrors = append(summary.SampleErrors, r.err.Error())
			}
			continue
		}
		latencies = append(latencies, r.ms)
		summary.StatusCodes[strconv.Itoa(r.status)]++
	}
	summary.Latency = computeStats(latencies)
	if totalSec > 0 {
		summary.RPS = float64(args.requests) / totalSec
	}
	printJSON(summary, args.jsonOut)
	return nil
}

func sendWebhook(client *http.Client, args *args, runID int64, i int) (int, error) {
	prNum := args.prBase + i
	sha := fmt.Sprintf("%040x", runID+int64(i))
	payload := map[string]any{
		"action": "opened",
		"number": prNum,
		"pull_request": map[string]any{
			"number": prNum,
			"head":   map[string]any{"sha": sha, "repo": map[string]any{"full_name": args.repo}},
			"base":   map[string]any{"sha": sha, "repo": map[string]any{"full_name": args.repo}},
		},
		"repository": map[string]any{"full_name": args.repo, "private": true},
		"sender":     map[string]any{"login": "bench"},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(args.url, "/")+"/api/v1/webhooks/github", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	mac := hmac.New(sha256.New, []byte(args.secret))
	mac.Write(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", fmt.Sprintf("bench-%d-%d", runID, i))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

type sseSummary struct {
	Mode         string       `json:"mode"`
	TaskID       uint64       `json:"task_id"`
	TaskStatus   string       `json:"task_status"`
	SeedEvents   int          `json:"seed_events"`
	Concurrency  int          `json:"concurrency"`
	HoldSeconds  float64      `json:"hold_seconds,omitempty"`
	Success      int          `json:"success"`
	Errors       int          `json:"errors"`
	FirstEvent   latencyStats `json:"first_event_latency"`
	TotalLatency latencyStats `json:"total_latency"`
	AvgEvents    float64      `json:"avg_events_received"`
	SampleErrors []string     `json:"sample_errors,omitempty"`
}

func runSSE(args *args) error {
	ctx := context.Background()
	db, err := store.Open(args.dsn)
	if err != nil {
		return fmt.Errorf("连接 PostgreSQL 失败: %w", err)
	}
	rdb, err := store.OpenRedis(args.redis)
	if err != nil {
		return fmt.Errorf("连接 Redis 失败: %w", err)
	}
	if err := store.AutoMigrate(db); err != nil {
		return fmt.Errorf("迁移失败: %w", err)
	}

	status := model.TaskCompleted
	if strings.EqualFold(args.sseStatus, "running") {
		status = model.TaskRunning
	}
	task := &model.ReviewTask{
		TaskNo:       fmt.Sprintf("bench-sse-%d", time.Now().UnixNano()),
		RepoFullName: "bench/sse",
		PRNumber:     1,
		HeadSHA:      "bench-sse-sha",
		EventType:    "manual",
		Status:       status,
	}
	if err := db.Create(task).Error; err != nil {
		return fmt.Errorf("创建压测任务失败: %w", err)
	}
	stream := events.NewStream(rdb, 2*time.Hour)
	for i := 0; i < args.seedEvents; i++ {
		evType := "thinking"
		payload := map[string]any{"stage": "bench", "content": fmt.Sprintf("压测事件 #%d：正在分析文件", i+1)}
		switch i % 3 {
		case 1:
			evType = "tool_call"
			payload = map[string]any{"call_id": fmt.Sprintf("call-%d", i), "tool_name": "read_file_range", "arguments_json": `{"path":"app/main.py","start_line":1,"end_line":50}`}
		case 2:
			evType = "tool_result"
			payload = map[string]any{"call_id": fmt.Sprintf("call-%d", i-1), "tool_name": "read_file_range", "result_json": `{"content":"..."}`, "is_error": false}
		}
		if _, err := stream.Publish(ctx, task.ID, evType, payload); err != nil {
			return fmt.Errorf("写入压测事件失败: %w", err)
		}
	}
	if status == model.TaskCompleted {
		_, _ = stream.Publish(ctx, task.ID, "final_review", map[string]any{"summary": "压测完成", "lgtm": true, "findings": []any{}})
	}
	defer func() {
		_ = db.Unscoped().Delete(task).Error
		_ = rdb.Del(context.Background(), fmt.Sprintf("task:events:%d", task.ID)).Err()
	}()

	summary := sseSummary{
		Mode: "sse", TaskID: task.ID, TaskStatus: string(status),
		SeedEvents: args.seedEvents, Concurrency: args.sseConcurrency,
	}
	if status == model.TaskRunning {
		summary.HoldSeconds = args.holdSeconds
	}

	type result struct {
		ok       bool
		firstMS  float64
		totalMS  float64
		events   int
		err      error
		holdOnly bool
	}
	results := make(chan result, args.sseConcurrency)
	var wg sync.WaitGroup
	baseURL := strings.TrimRight(args.url, "/")
	sseClient := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        args.sseConcurrency * 2,
			MaxIdleConnsPerHost: args.sseConcurrency * 2,
			MaxConnsPerHost:     args.sseConcurrency * 2,
			DisableKeepAlives:   true,
		},
	}
	for w := 0; w < args.sseConcurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- connectSSE(sseClient, baseURL, task.ID, args)
		}()
	}
	wg.Wait()
	close(results)

	firsts := make([]float64, 0, args.sseConcurrency)
	totals := make([]float64, 0, args.sseConcurrency)
	var eventSum int
	for r := range results {
		if r.err != nil {
			summary.Errors++
			if len(summary.SampleErrors) < 5 {
				summary.SampleErrors = append(summary.SampleErrors, r.err.Error())
			}
			continue
		}
		if r.holdOnly {
			// 长连接保持场景：统计成功建立连接数
			summary.Success++
			firsts = append(firsts, r.firstMS)
			continue
		}
		summary.Success++
		firsts = append(firsts, r.firstMS)
		totals = append(totals, r.totalMS)
		eventSum += r.events
	}
	summary.FirstEvent = computeStats(firsts)
	summary.TotalLatency = computeStats(totals)
	if summary.Success > 0 {
		summary.AvgEvents = float64(eventSum) / float64(summary.Success)
	}
	printJSON(summary, args.jsonOut)
	return nil
}

func connectSSE(client *http.Client, baseURL string, taskID uint64, args *args) (res struct {
	ok       bool
	firstMS  float64
	totalMS  float64
	events   int
	err      error
	holdOnly bool
}) {
	hold := strings.EqualFold(args.sseStatus, "running")
	ctx := context.Background()
	var cancel context.CancelFunc
	if hold {
		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(args.holdSeconds*float64(time.Second)))
	} else {
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	}
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/tasks/%d/events", baseURL, taskID), nil)
	if err != nil {
		res.err = err
		return
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		if hold && ctx.Err() != nil {
			res.err = fmt.Errorf("长连接在超时前未建立: %w", err)
		} else {
			res.err = err
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		res.err = fmt.Errorf("HTTP %d", resp.StatusCode)
		return
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		res.err = fmt.Errorf("unexpected content-type %s", ct)
		return
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	gotFirst := false
	done := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			if !gotFirst {
				gotFirst = true
				res.firstMS = float64(time.Since(start).Microseconds()) / 1000.0
			}
			res.events++
			if line == "event: done" {
				done = true
			}
		}
	}
	if hold {
		if !gotFirst {
			res.err = fmt.Errorf("长连接未收到首帧事件")
			return
		}
		res.ok = true
		res.holdOnly = true
		return
	}
	if err := scanner.Err(); err != nil && !hold {
		res.err = err
		return
	}
	if !gotFirst {
		res.err = fmt.Errorf("未收到任何事件")
		return
	}
	if !done {
		res.err = fmt.Errorf("未收到 done 事件")
		return
	}
	res.totalMS = float64(time.Since(start).Microseconds()) / 1000.0
	res.ok = true
	return
}

type args struct {
	mode           string
	url            string
	secret         string
	repo           string
	requests       int
	concurrency    int
	prBase         int
	sseConcurrency int
	sseStatus      string
	seedEvents     int
	holdSeconds    float64
	dsn            string
	redis          string
	jsonOut        string
}

func printJSON(v any, path string) {
	data, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(data))
	if path != "" {
		_ = os.WriteFile(path, append(data, '\n'), 0o600)
	}
}

func main() {
	var a args
	flag.StringVar(&a.mode, "mode", "webhook", "webhook | sse")
	flag.StringVar(&a.url, "url", "http://localhost:18090", "网关地址")
	flag.StringVar(&a.secret, "secret", "bench-secret", "Webhook HMAC 密钥")
	flag.StringVar(&a.repo, "repo", "bench/loadtest", "压测仓库名")
	flag.IntVar(&a.requests, "requests", 500, "Webhook 请求数")
	flag.IntVar(&a.concurrency, "concurrency", 50, "Webhook 并发数")
	flag.IntVar(&a.prBase, "pr-base", 100000, "PR 编号起始值")
	flag.IntVar(&a.sseConcurrency, "sse-concurrency", 100, "SSE 并发连接数")
	flag.StringVar(&a.sseStatus, "sse-status", "completed", "SSE 任务状态：completed | running")
	flag.IntVar(&a.seedEvents, "seed-events", 100, "预置事件数")
	flag.Float64Var(&a.holdSeconds, "hold-seconds", 5, "running 场景长连接保持秒数")
	flag.StringVar(&a.dsn, "dsn", "postgres://pr_review:pr_review@localhost:5432/pr_review?sslmode=disable", "PostgreSQL DSN")
	flag.StringVar(&a.redis, "redis", "localhost:6379", "Redis 地址")
	flag.StringVar(&a.jsonOut, "json-out", "", "可选：输出 JSON 文件路径")
	flag.Parse()

	var err error
	switch a.mode {
	case "webhook":
		err = runWebhook(&a)
	case "sse":
		err = runSSE(&a)
	default:
		err = fmt.Errorf("未知 mode: %s", a.mode)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "压测失败:", err)
		os.Exit(1)
	}
}
