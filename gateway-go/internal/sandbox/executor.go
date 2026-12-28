package sandbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ExecutorConfig 沙箱执行器配置。
type ExecutorConfig struct {
	Runner  *Runner
	Clone   CloneConfig
	GoImage string
	PyImage string
	GoCmd   string
	PyCmd   string
	Timeout time.Duration
	Enabled bool
}

// Executor 负责准备只读工作区、识别语言并在沙箱内执行单测/Linter。
type Executor struct {
	cfg ExecutorConfig
}

func NewExecutor(cfg ExecutorConfig) *Executor {
	if cfg.GoImage == "" {
		cfg.GoImage = "golang:1.23-alpine"
	}
	if cfg.PyImage == "" {
		cfg.PyImage = "python:3.12-alpine"
	}
	if cfg.GoCmd == "" {
		cfg.GoCmd = "go test ./..."
	}
	if cfg.PyCmd == "" {
		cfg.PyCmd = "python -m pytest -q"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	return &Executor{cfg: cfg}
}

func (e *Executor) Enabled() bool {
	return e != nil && e.cfg.Enabled && e.cfg.Runner != nil
}

func (e *Executor) CloneWorkspace(ctx context.Context, repoFullName, headSHA string) (string, func(), error) {
	return CloneWorkspace(ctx, e.cfg.Clone, repoFullName, headSHA)
}

// DetectCommand 根据工作区文件识别语言并返回镜像与执行命令。
func (e *Executor) DetectCommand(workspaceDir string) (image string, cmd []string, ok bool) {
	if fileExists(filepath.Join(workspaceDir, "go.mod")) {
		return e.cfg.GoImage, []string{"sh", "-c", e.cfg.GoCmd}, true
	}
	if fileExists(filepath.Join(workspaceDir, "pyproject.toml")) ||
		fileExists(filepath.Join(workspaceDir, "requirements.txt")) ||
		fileExists(filepath.Join(workspaceDir, "setup.py")) {
		return e.cfg.PyImage, []string{"sh", "-c", e.cfg.PyCmd}, true
	}
	// 兜底：目录下存在 .py 文件时按 Python 项目处理
	if hasPyFile(workspaceDir) {
		return e.cfg.PyImage, []string{"sh", "-c", e.cfg.PyCmd}, true
	}
	return "", nil, false
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func hasPyFile(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".py") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// RunTests 在沙箱中运行单测/Linter；未识别到项目类型时 ran=false。
func (e *Executor) RunTests(ctx context.Context, workspaceDir string) (res Result, ran bool, err error) {
	if !e.Enabled() {
		return Result{}, false, nil
	}
	image, cmd, ok := e.DetectCommand(workspaceDir)
	if !ok {
		return Result{}, false, nil
	}
	res, err = e.cfg.Runner.Run(ctx, Request{
		WorkspaceDir: workspaceDir,
		Image:        image,
		Cmd:          cmd,
		Timeout:      e.cfg.Timeout,
	})
	return res, true, err
}

// BuildFailureReport 将沙箱失败结果整理成传给 Agent 的排障报告。
func BuildFailureReport(res Result) string {
	var b strings.Builder
	if res.TimedOut {
		b.WriteString("沙箱执行超时（已强制终止容器）。\n")
	}
	if res.OOMKilled {
		b.WriteString("沙箱容器因内存超限被 OOM Kill。\n")
	}
	fmt.Fprintf(&b, "退出码：%d，耗时：%s\n", res.ExitCode, res.Duration.Round(time.Millisecond))
	if strings.TrimSpace(res.Stderr) != "" {
		b.WriteString("\n[stderr]\n")
		b.WriteString(truncate(res.Stderr, 3000))
		b.WriteString("\n")
	}
	if strings.TrimSpace(res.Stdout) != "" {
		b.WriteString("\n[stdout]\n")
		b.WriteString(truncate(res.Stdout, 2000))
		b.WriteString("\n")
	}
	b.WriteString("\n请根据以上测试/Linter 报错堆栈，结合本次 Diff 定位是哪一处变更破坏了测试，并给出修复建议。")
	return b.String()
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n...(truncated)"
}
