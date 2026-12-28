package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildContainerConfigIsolation(t *testing.T) {
	cfg := DefaultConfig()
	req := Request{
		WorkspaceDir: "/tmp/ws-test",
		Image:        "alpine:3.20",
		Cmd:          []string{"sh", "-c", "echo hi"},
		Timeout:      5 * time.Second,
	}
	c, h, err := BuildContainerConfig(req, cfg)
	if err != nil {
		t.Fatalf("BuildContainerConfig 失败: %v", err)
	}
	if !c.NetworkDisabled || string(h.NetworkMode) != "none" {
		t.Fatalf("网络未禁用: NetworkDisabled=%v NetworkMode=%s", c.NetworkDisabled, h.NetworkMode)
	}
	if c.WorkingDir != "/workspace" {
		t.Fatalf("WorkingDir=%s", c.WorkingDir)
	}
	if c.User != "65534:65534" {
		t.Fatalf("User=%s", c.User)
	}
	if h.Resources.NanoCPUs != int64(1e9) {
		t.Fatalf("NanoCPUs=%d", h.Resources.NanoCPUs)
	}
	if h.Resources.Memory != 512*1024*1024 {
		t.Fatalf("Memory=%d", h.Resources.Memory)
	}
	if h.Resources.PidsLimit == nil || *h.Resources.PidsLimit != 64 {
		t.Fatalf("PidsLimit=%v", h.Resources.PidsLimit)
	}
	if !h.ReadonlyRootfs {
		t.Fatal("根文件系统应为只读")
	}
	if len(h.Mounts) != 1 || h.Mounts[0].Source != req.WorkspaceDir || h.Mounts[0].Target != "/workspace" || !h.Mounts[0].ReadOnly {
		t.Fatalf("源码挂载配置异常: %+v", h.Mounts)
	}
	if len(h.CapDrop) == 0 || h.CapDrop[0] != "ALL" {
		t.Fatalf("CapDrop=%v", h.CapDrop)
	}
	if _, ok := h.Tmpfs["/tmp"]; !ok {
		t.Fatalf("缺少 /tmp tmpfs: %v", h.Tmpfs)
	}
	for _, e := range c.Env {
		lower := strings.ToLower(e)
		if strings.Contains(lower, "token") || strings.Contains(lower, "secret") || strings.Contains(lower, "key") || strings.Contains(lower, "password") {
			t.Fatalf("容器环境不应包含密钥: %s", e)
		}
	}
}

func TestBuildFailureReport(t *testing.T) {
	res := Result{
		ExitCode: 2,
		Stdout:   "PASS some tests",
		Stderr:   "--- FAIL: TestFoo\npanic: nil pointer",
		TimedOut: false,
		OOMKilled: true,
		Duration: 1500 * time.Millisecond,
	}
	report := BuildFailureReport(res)
	for _, want := range []string{"OOM Kill", "退出码：2", "TestFoo", "panic: nil pointer", "PASS some tests", "定位是哪一处变更"} {
		if !strings.Contains(report, want) {
			t.Fatalf("报告缺少 %q:\n%s", want, report)
		}
	}
}

func TestDetectCommand(t *testing.T) {
	dir := t.TempDir()
	ex := NewExecutor(ExecutorConfig{Runner: &Runner{}, Enabled: true})

	if _, _, ok := ex.DetectCommand(dir); ok {
		t.Fatal("空目录不应识别出项目")
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	img, cmd, ok := ex.DetectCommand(dir)
	if !ok || img != "golang:1.23-alpine" || !strings.Contains(strings.Join(cmd, " "), "go test ./...") {
		t.Fatalf("Go 项目识别异常: img=%s cmd=%v ok=%v", img, cmd, ok)
	}

	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "pyproject.toml"), []byte("[project]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	img2, _, ok2 := ex.DetectCommand(dir2)
	if !ok2 || img2 != "python:3.12-alpine" {
		t.Fatalf("Python 项目识别异常: img=%s ok=%v", img2, ok2)
	}
}

func TestCloneWorkspaceLocalRemote(t *testing.T) {
	base := t.TempDir()
	origin := filepath.Join(base, "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com",
			"GIT_TERMINAL_PROMPT=0",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v 失败: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(origin, "init", "--quiet", "-b", "main")
	if err := os.WriteFile(filepath.Join(origin, "demo.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(origin, "add", ".")
	git(origin, "commit", "--quiet", "-m", "init")
	sha := git(origin, "rev-parse", "HEAD")

	remotes := filepath.Join(base, "remotes")
	bare := filepath.Join(remotes, "owner", "demo.git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	git(base, "clone", "--quiet", "--bare", origin, bare)
	git(bare, "config", "uploadpack.allowAnySHA1InWant", "true")

	dir, cleanup, err := CloneWorkspace(context.Background(), CloneConfig{
		BaseDir:     filepath.Join(base, "ws"),
		RepoBaseURL: "file://" + remotes,
		Timeout:     30 * time.Second,
	}, "owner/demo", sha)
	if err != nil {
		t.Fatalf("CloneWorkspace 失败: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "demo.txt"))
	if err != nil || string(data) != "hello\n" {
		t.Fatalf("工作区内容异常: %q err=%v", data, err)
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("清理后目录仍存在: %v", err)
	}
}

func dockerReady(t *testing.T) *Runner {
	t.Helper()
	r, err := NewRunner(DefaultConfig())
	if err != nil {
		t.Skipf("Docker 不可用: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := r.cli.Ping(ctx); err != nil {
		r.Close()
		t.Skipf("Docker daemon 不可用: %v", err)
	}
	if _, _, err := r.cli.ImageInspectWithRaw(ctx, "alpine:3.20"); err != nil {
		r.Close()
		t.Skipf("缺少测试镜像 alpine:3.20: %v", err)
	}
	return r
}

func TestRunSandboxIntegration(t *testing.T) {
	r := dockerReady(t)
	defer r.Close()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. 退出码 + stdout/stderr 捕获
	res, err := r.Run(ctx, Request{
		WorkspaceDir: ws, Image: "alpine:3.20",
		Cmd:     []string{"sh", "-c", "echo hello; echo oops >&2; exit 3"},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if res.ExitCode != 3 || !strings.Contains(res.Stdout, "hello") || !strings.Contains(res.Stderr, "oops") {
		t.Fatalf("执行结果异常: %+v", res)
	}

	// 2. 源码只读挂载 + 不泄漏宿主机环境变量
	t.Setenv("HOST_SECRET_TOKEN", "should-not-leak-123")
	res2, err := r.Run(ctx, Request{
		WorkspaceDir: ws, Image: "alpine:3.20",
		Cmd:     []string{"sh", "-c", "touch /workspace/x 2>/dev/null && exit 0; env; exit 9"},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if res2.ExitCode != 9 {
		t.Fatalf("只读工作区应拒绝写入，exit=%d stderr=%s", res2.ExitCode, res2.Stderr)
	}
	if strings.Contains(res2.Stdout, "should-not-leak-123") || strings.Contains(res2.Stdout, "HOST_SECRET_TOKEN") {
		t.Fatalf("容器泄漏了宿主机环境变量: %s", res2.Stdout)
	}

	// 3. 断网：wget 外网应失败
	res3, err := r.Run(ctx, Request{
		WorkspaceDir: ws, Image: "alpine:3.20",
		Cmd:     []string{"sh", "-c", "if wget -T 2 -q -O - http://example.com >/dev/null 2>&1; then exit 0; else exit 7; fi"},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if res3.ExitCode == 0 {
		t.Fatalf("断网容器不应访问外网: %+v", res3)
	}

	// 4. 超时强杀
	start := time.Now()
	res4, err := r.Run(ctx, Request{
		WorkspaceDir: ws, Image: "alpine:3.20",
		Cmd:     []string{"sh", "-c", "sleep 10"},
		Timeout: 800 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if !res4.TimedOut {
		t.Fatalf("应标记超时: %+v", res4)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("超时强杀耗时过长: %v", time.Since(start))
	}
}
