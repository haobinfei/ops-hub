package release

// gitops 写入器（PRD §5.2，v0.11 一次发布 = 一次 commit 写两侧 key）。
//
// 流程：浅克隆 → 读旧值 → Node 级 set 目标 key → 一次 commit（author = 操作人，
// committer = ops-hub）→ push；push 非 fast-forward 则重新克隆重放（最多 3 次）。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// errNonFastForward 表示 push 被拒（远端有更新），外层可重试。
var errNonFastForward = errors.New("non-fast-forward")

// CommitResult 是一次 CommitKeys 的结果（Before 是写前各 key 的旧值，供回滚用）。
type CommitResult struct {
	BeforeSHA string
	CommitSHA string
	Before    map[string]string
}

// GitWriter 是 gitops 写入口（executor 只依赖接口；测试注入 fake）。
type GitWriter interface {
	// CommitKeys 在 repo.File 上把 sets（点分 key → 值）一起改掉，一次 commit + push。
	CommitKeys(ctx context.Context, repo Repo, sets map[string]string, message, authorName, authorEmail string) (CommitResult, error)
	// ReadValues 读分支 HEAD 上 repo.File 里 keys 的当前值（写前校验 / 两侧对照）。
	ReadValues(ctx context.Context, repo Repo, keys []string) (map[string]string, error)
}

// GitCLIWriter 用 git 二进制实现 GitWriter。
type GitCLIWriter struct {
	CommitterName  string // 默认 ops-hub
	CommitterEmail string // 默认 release-bot@ss-vip.cn
}

func (w *GitCLIWriter) committer() (string, string) {
	name, email := w.CommitterName, w.CommitterEmail
	if name == "" {
		name = "ops-hub"
	}
	if email == "" {
		email = "release-bot@ss-vip.cn"
	}
	return name, email
}

// ReadValues 读分支 HEAD 上生效文件里 keys 的值。
func (w *GitCLIWriter) ReadValues(ctx context.Context, repo Repo, keys []string) (map[string]string, error) {
	src := &GitRepoSource{}
	dir, cleanup, err := src.checkout(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	full, err := safeRepoPath(dir, repo.File)
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(full)
	if err != nil {
		return nil, fmt.Errorf("读生效文件 %s 失败: %w", repo.File, err)
	}
	return YAMLValues(content, keys)
}

// CommitKeys 一次 commit 写多个 key；push 非 ff 重试（重新克隆重放，最多 3 次）。
func (w *GitCLIWriter) CommitKeys(ctx context.Context, repo Repo, sets map[string]string, message, authorName, authorEmail string) (CommitResult, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		res, err := w.commitOnce(ctx, repo, sets, message, authorName, authorEmail)
		if err == nil {
			return res, nil
		}
		lastErr = err
		if !errors.Is(err, errNonFastForward) {
			return CommitResult{}, err
		}
	}
	return CommitResult{}, lastErr
}

func (w *GitCLIWriter) commitOnce(ctx context.Context, repo Repo, sets map[string]string, message, authorName, authorEmail string) (CommitResult, error) {
	src := &GitRepoSource{}
	dir, cleanup, err := src.checkout(ctx, repo)
	if err != nil {
		return CommitResult{}, err
	}
	defer cleanup()
	full, err := safeRepoPath(dir, repo.File)
	if err != nil {
		return CommitResult{}, err
	}
	content, err := os.ReadFile(full)
	if err != nil {
		return CommitResult{}, fmt.Errorf("读生效文件 %s 失败: %w", repo.File, err)
	}
	keys := make([]string, 0, len(sets))
	for k := range sets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	before, err := YAMLValues(content, keys)
	if err != nil {
		return CommitResult{}, err
	}
	updated, err := SetYAMLKeys(content, sets)
	if err != nil {
		return CommitResult{}, err
	}
	if err := os.WriteFile(full, updated, 0o644); err != nil {
		return CommitResult{}, err
	}
	beforeSHA, err := gitRun(ctx, dir, nil, "rev-parse", "HEAD")
	if err != nil {
		return CommitResult{}, err
	}
	cname, cemail := w.committer()
	if authorName == "" {
		authorName = cname
	}
	if authorEmail == "" {
		authorEmail = cemail
	}
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME="+authorName, "GIT_AUTHOR_EMAIL="+authorEmail,
		"GIT_COMMITTER_NAME="+cname, "GIT_COMMITTER_EMAIL="+cemail,
		"GIT_TERMINAL_PROMPT=0")
	relPath := normalizeRepoPath(repo.File)
	if _, err := gitRun(ctx, dir, env, "add", "--", relPath); err != nil {
		return CommitResult{}, fmt.Errorf("git add 失败: %w", err)
	}
	if _, err := gitRun(ctx, dir, env, "commit", "-q", "-m", message); err != nil {
		return CommitResult{}, fmt.Errorf("git commit 失败: %w", err)
	}
	commitSHA, err := gitRun(ctx, dir, env, "rev-parse", "HEAD")
	if err != nil {
		return CommitResult{}, err
	}
	// push：认证方式与克隆一致（SSH 临时 key / HTTPS extraHeader，都不进 URL）
	args, authEnv, err := gitAuth(repo, dir)
	if err != nil {
		return CommitResult{}, err
	}
	pushArgs := append(append([]string{}, args...), "-C", dir, "push", "-q", "origin",
		"HEAD:refs/heads/"+repo.Branch)
	pushCmd := exec.CommandContext(ctx, "git", pushArgs...)
	pushCmd.Env = authEnv
	if out, err := pushCmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		if isNonFastForward(msg) {
			return CommitResult{}, fmt.Errorf("%w: %s", errNonFastForward, msg)
		}
		return CommitResult{}, fmt.Errorf("push 失败: %s", msg)
	}
	return CommitResult{
		BeforeSHA: strings.TrimSpace(beforeSHA),
		CommitSHA: strings.TrimSpace(commitSHA),
		Before:    before,
	}, nil
}

func isNonFastForward(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "non-fast-forward") || strings.Contains(m, "fetch first") ||
		strings.Contains(m, "rejected") || strings.Contains(m, "failed to push some refs")
}

func safeRepoPath(dir, rel string) (string, error) {
	clean := filepath.Clean("/" + strings.TrimPrefix(strings.ReplaceAll(rel, "\\", "/"), "/"))
	full := filepath.Join(dir, clean)
	if !strings.HasPrefix(full, filepath.Clean(dir)+string(os.PathSeparator)) {
		return "", fmt.Errorf("非法文件路径：%s", rel)
	}
	return full, nil
}

func gitRun(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	var out, erb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &erb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(erb.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.String(), fmt.Errorf("%s", msg)
	}
	return out.String(), nil
}
