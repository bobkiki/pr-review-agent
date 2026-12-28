package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// CloneConfig 拉取待测仓库只读工作区的配置。
type CloneConfig struct {
	BaseDir     string
	RepoBaseURL string
	GitHubToken string
	Timeout     time.Duration
}

// CloneWorkspace 浅克隆指定 Commit 到隔离临时目录，返回目录路径与清理函数。
func CloneWorkspace(ctx context.Context, cfg CloneConfig, repoFullName, headSHA string) (string, func(), error) {
	if repoFullName == "" || headSHA == "" {
		return "", nil, fmt.Errorf("repoFullName 或 headSHA 为空")
	}
	baseDir := cfg.BaseDir
	if baseDir == "" {
		baseDir = filepath.Join(os.TempDir(), "pr-review-sandbox")
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return "", nil, fmt.Errorf("创建工作区根目录失败: %w", err)
	}
	dir, err := os.MkdirTemp(baseDir, "repo-*")
	if err != nil {
		return "", nil, fmt.Errorf("创建临时工作区失败: %w", err)
	}
	cleanup := func() {
		_ = os.RemoveAll(dir)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	url := buildCloneURL(cfg, repoFullName)
	if err := runGit(runCtx, dir, url, "init", "--quiet"); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := runGit(runCtx, dir, url, "remote", "add", "origin", url); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := runGit(runCtx, dir, url, "fetch", "--depth", "1", "--no-tags", "origin", headSHA); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := runGit(runCtx, dir, url, "checkout", "--quiet", "--detach", "FETCH_HEAD"); err != nil {
		cleanup()
		return "", nil, err
	}
	out, err := runGitOutput(runCtx, dir, "rev-parse", "HEAD")
	if err != nil {
		cleanup()
		return "", nil, err
	}
	if strings.TrimSpace(out) != headSHA {
		cleanup()
		return "", nil, fmt.Errorf("检出 Commit 不一致：期望 %s，实际 %s", headSHA, strings.TrimSpace(out))
	}
	return dir, cleanup, nil
}

func buildCloneURL(cfg CloneConfig, repoFullName string) string {
	if cfg.RepoBaseURL != "" {
		return strings.TrimRight(cfg.RepoBaseURL, "/") + "/" + repoFullName + ".git"
	}
	if cfg.GitHubToken != "" {
		return fmt.Sprintf("https://x-access-token:%s@github.com/%s.git", cfg.GitHubToken, repoFullName)
	}
	return fmt.Sprintf("https://github.com/%s.git", repoFullName)
}

func gitEnv() []string {
	env := os.Environ()
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=true",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	return env
}

func runGit(ctx context.Context, dir, secretURL string, args ...string) error {
	_, err := runGitOutput(ctx, dir, args...)
	if err != nil && secretURL != "" {
		msg := strings.ReplaceAll(err.Error(), secretURL, redactURL(secretURL))
		return fmt.Errorf("%s", msg)
	}
	return err
}

func runGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s 失败: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func redactURL(url string) string {
	if idx := strings.LastIndex(url, "@"); idx > 0 {
		if scheme := strings.Index(url, "://"); scheme > 0 && idx > scheme {
			return url[:scheme+3] + "****@" + url[idx+1:]
		}
	}
	return "****"
}
