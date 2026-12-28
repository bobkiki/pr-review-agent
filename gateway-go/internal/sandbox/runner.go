package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/strslice"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

const (
	DefaultCPUs        = 1.0
	DefaultMemoryBytes = 512 * 1024 * 1024
	DefaultPIDsLimit   = 64
	DefaultTimeout     = 60 * time.Second
	maxLogBytes        = 2 << 20 // 2MB
)

// Config 沙箱容器隔离配置。
type Config struct {
	Image          string
	CPUs           float64
	MemoryBytes    int64
	PIDsLimit      int64
	Timeout        time.Duration
	ReadOnlyRootfs bool
	User           string
}

func DefaultConfig() Config {
	return Config{
		Image:          "golang:1.23-alpine",
		CPUs:           DefaultCPUs,
		MemoryBytes:    DefaultMemoryBytes,
		PIDsLimit:      DefaultPIDsLimit,
		Timeout:        DefaultTimeout,
		ReadOnlyRootfs: true,
		User:           "65534:65534",
	}
}

// Request 一次沙箱执行请求。
type Request struct {
	WorkspaceDir string
	Image        string
	Cmd          []string
	Timeout      time.Duration
}

// Result 沙箱执行结果。
type Result struct {
	ExitCode    int
	Stdout      string
	Stderr      string
	TimedOut    bool
	OOMKilled   bool
	Duration    time.Duration
	ContainerID string
}

// Runner 基于 Docker Engine SDK 的轻量隔离容器执行器。
type Runner struct {
	cli *client.Client
	cfg Config
}

// NewRunner 创建 Runner；Docker daemon 不可用时返回错误。
func NewRunner(cfg Config) (*Runner, error) {
	if cfg.Image == "" {
		cfg.Image = DefaultConfig().Image
	}
	if cfg.CPUs <= 0 {
		cfg.CPUs = DefaultCPUs
	}
	if cfg.MemoryBytes <= 0 {
		cfg.MemoryBytes = DefaultMemoryBytes
	}
	if cfg.PIDsLimit <= 0 {
		cfg.PIDsLimit = DefaultPIDsLimit
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.User == "" {
		cfg.User = "65534:65534"
	}
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("创建 Docker 客户端失败: %w", err)
	}
	return &Runner{cli: cli, cfg: cfg}, nil
}

// Close 关闭底层 Docker 客户端。
func (r *Runner) Close() error {
	if r.cli == nil {
		return nil
	}
	return r.cli.Close()
}

// BuildContainerConfig 构造容器配置（独立导出便于单测校验隔离参数）。
func BuildContainerConfig(req Request, cfg Config) (*container.Config, *container.HostConfig, error) {
	if req.WorkspaceDir == "" {
		return nil, nil, fmt.Errorf("WorkspaceDir 不能为空")
	}
	if len(req.Cmd) == 0 {
		return nil, nil, fmt.Errorf("Cmd 不能为空")
	}
	image := req.Image
	if image == "" {
		image = cfg.Image
	}
	if image == "" {
		image = DefaultConfig().Image
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = cfg.Timeout
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	_ = timeout // 超时由 Run 控制

	pids := cfg.PIDsLimit
	if pids <= 0 {
		pids = DefaultPIDsLimit
	}
	mem := cfg.MemoryBytes
	if mem <= 0 {
		mem = DefaultMemoryBytes
	}
	cpus := cfg.CPUs
	if cpus <= 0 {
		cpus = DefaultCPUs
	}
	user := cfg.User
	if user == "" {
		user = "65534:65534"
	}

	// 最小白名单环境变量：绝不透传宿主机环境变量或任何密钥
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
		"GOCACHE=/tmp/go-cache",
		"GOPATH=/tmp/go",
		"PYTHONDONTWRITEBYTECODE=1",
		"PYTHONUNBUFFERED=1",
	}

	cConfig := &container.Config{
		Image:           image,
		Cmd:             req.Cmd,
		WorkingDir:      "/workspace",
		User:            user,
		Env:             env,
		NetworkDisabled: true,
		Tty:             false,
		AttachStdout:    false,
		AttachStderr:    false,
	}
	hConfig := &container.HostConfig{
		NetworkMode: container.NetworkMode("none"),
		Resources: container.Resources{
			NanoCPUs:   int64(cpus * 1e9),
			Memory:     mem,
			MemorySwap: mem,
			PidsLimit:  &pids,
		},
		CapDrop:        strslice.StrSlice{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		ReadonlyRootfs: cfg.ReadOnlyRootfs,
		Tmpfs: map[string]string{
			"/tmp": "rw,noexec,nosuid,size=128m,mode=1777",
		},
		Mounts: []mount.Mount{
			{
				Type:     mount.TypeBind,
				Source:   req.WorkspaceDir,
				Target:   "/workspace",
				ReadOnly: true,
			},
		},
		AutoRemove: false,
	}
	return cConfig, hConfig, nil
}

// Run 启动隔离容器执行命令；超时后 SIGKILL 强杀，无论结果如何都会清理容器。
func (r *Runner) Run(ctx context.Context, req Request) (Result, error) {
	cConfig, hConfig, err := BuildContainerConfig(req, r.cfg)
	if err != nil {
		return Result{}, err
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = r.cfg.Timeout
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	created, err := r.cli.ContainerCreate(ctx, cConfig, hConfig, nil, nil, "")
	if err != nil {
		return Result{}, fmt.Errorf("创建沙箱容器失败（镜像 %s 是否已拉取？）: %w", cConfig.Image, err)
	}
	containerID := created.ID
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := r.cli.ContainerRemove(rmCtx, containerID, container.RemoveOptions{Force: true}); err != nil {
			slog.Warn("清理沙箱容器失败", "container_id", containerID, "error", err)
		}
	}()

	startedAt := time.Now()
	if err := r.cli.ContainerStart(ctx, containerID, container.StartOptions{}); err != nil {
		return Result{}, fmt.Errorf("启动沙箱容器失败: %w", err)
	}

	waitCh, errCh := r.cli.ContainerWait(ctx, containerID, container.WaitConditionNotRunning)
	result := Result{ContainerID: containerID}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-timer.C:
		result.TimedOut = true
		killCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.cli.ContainerKill(killCtx, containerID, "SIGKILL")
		cancel()
		// 等待容器真正退出，避免读取日志时容器仍在运行
		select {
		case wr := <-waitCh:
			result.ExitCode = int(wr.StatusCode)
		case <-time.After(5 * time.Second):
		}
	case wr := <-waitCh:
		result.ExitCode = int(wr.StatusCode)
	case waitErr := <-errCh:
		if waitErr != nil {
			return result, fmt.Errorf("等待沙箱容器退出失败: %w", waitErr)
		}
	case <-ctx.Done():
		killCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = r.cli.ContainerKill(killCtx, containerID, "SIGKILL")
		cancel()
		return result, ctx.Err()
	}
	result.Duration = time.Since(startedAt)

	if logs, err := r.cli.ContainerLogs(context.Background(), containerID, container.LogsOptions{
		ShowStdout: true, ShowStderr: true,
	}); err == nil {
		defer logs.Close()
		var stdout, stderr bytes.Buffer
		limited := io.LimitReader(logs, maxLogBytes)
		if _, err := stdcopy.StdCopy(&stdout, &stderr, limited); err != nil {
			// 日志解复用失败时尽力读取原始内容
			raw, _ := io.ReadAll(io.LimitReader(logs, maxLogBytes))
			stdout.Write(raw)
		}
		result.Stdout = stdout.String()
		result.Stderr = stderr.String()
	} else {
		slog.Warn("读取沙箱容器日志失败", "container_id", containerID, "error", err)
	}

	if inspect, err := r.cli.ContainerInspect(context.Background(), containerID); err == nil && inspect.State != nil {
		result.OOMKilled = inspect.State.OOMKilled
		if !result.TimedOut {
			result.ExitCode = inspect.State.ExitCode
		}
	}
	return result, nil
}
