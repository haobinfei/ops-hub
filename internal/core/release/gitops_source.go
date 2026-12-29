package release

// 读 gitops 仓库内容（「连接仓库」列候选生效文件 / 「从仓库读取组件」/ 两侧对照 / 写前校验）。
//
// 用 git 二进制浅克隆（与 internal/iac/exec/git.go 同样的理由：仓库可能有 LFS/submodule/
// 各种认证，重新实现协议是负收益）。安全约定：
//   - 明文凭据只放内存/临时文件，不进命令行参数（token 走 http.extraHeader、SSH 私钥写 0600 临时文件）；
//   - SSH：GIT_SSH_COMMAND 指定 -i + IdentitiesOnly=yes + StrictHostKeyChecking=accept-new；
//   - 临时目录用完整即删。

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RepoSource 是 gitops 仓库只读访问接口（handler 测试注入 fake）。
type RepoSource interface {
	// ReadFiles 列出分支里的 yaml/yml 文件（路径 + 内容；>MaxRepoFileBytes 的截断到 Max+1 供判定 too_large）。
	ReadFiles(ctx context.Context, repo Repo) ([]RepoFile, error)
	// ReadFile 读单个文件（path 为仓库相对路径）。
	ReadFile(ctx context.Context, repo Repo, path string) ([]byte, error)
}

// GitRepoSource 用 git 二进制实现 RepoSource。
type GitRepoSource struct{}

// NormalizeRepoURL 把「github.com/haobinfei/gitops」这类简写补成 git 可用的 URL。
// 已经带 scheme（https:// / ssh:// / git@host:path）的原样返回。
func NormalizeRepoURL(u, mode string) string {
	u = strings.TrimSpace(u)
	if u == "" || strings.Contains(u, "://") || strings.Contains(u, ":") {
		return u
	}
	if mode == AuthModeSSH {
		if host, path, ok := strings.Cut(u, "/"); ok {
			return "git@" + host + ":" + strings.TrimSuffix(path, "/") + ".git"
		}
		return u
	}
	return "https://" + strings.TrimSuffix(u, ".git") + ".git"
}

// ReadFiles 列出分支里的 yaml/yml 文件（跳过 .git）。
func (g *GitRepoSource) ReadFiles(ctx context.Context, repo Repo) ([]RepoFile, error) {
	dir, cleanup, err := g.checkout(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	out := []RepoFile{}
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		lower := strings.ToLower(p)
		if !strings.HasSuffix(lower, ".yaml") && !strings.HasSuffix(lower, ".yml") {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		raw, err := io.ReadAll(io.LimitReader(f, MaxRepoFileBytes+1))
		_ = f.Close()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		out = append(out, RepoFile{Path: filepath.ToSlash(rel), Content: raw})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReadFile 读单个文件（拒绝路径穿越）。
func (g *GitRepoSource) ReadFile(ctx context.Context, repo Repo, path string) ([]byte, error) {
	dir, cleanup, err := g.checkout(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	clean := filepath.Clean("/" + strings.TrimPrefix(strings.ReplaceAll(path, "\\", "/"), "/"))
	full := filepath.Join(dir, clean)
	if !strings.HasPrefix(full, filepath.Clean(dir)+string(os.PathSeparator)) {
		return nil, fmt.Errorf("非法文件路径")
	}
	return os.ReadFile(full)
}

// checkout 浅克隆到临时目录，返回目录与清理函数。
func (g *GitRepoSource) checkout(ctx context.Context, repo Repo) (string, func(), error) {
	dir, err := os.MkdirTemp("", "opshub-release-git-")
	if err != nil {
		return "", func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	args, env, err := gitAuth(repo, dir)
	if err != nil {
		cleanup()
		return "", func() {}, err
	}
	run := func(extra ...string) error {
		all := append(append([]string{}, args...), extra...)
		cmd := exec.CommandContext(ctx, "git", all...)
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = err.Error()
			}
			return fmt.Errorf("%s", msg)
		}
		return nil
	}
	fail := func(err error) (string, func(), error) {
		cleanup()
		return "", func() {}, err
	}
	if err := run("init", "-q", dir); err != nil {
		return fail(err)
	}
	url := NormalizeRepoURL(repo.URL, repo.Auth.Mode)
	if err := run("-C", dir, "remote", "add", "origin", url); err != nil {
		return fail(err)
	}
	ref := repo.Branch
	if ref == "" {
		ref = "HEAD"
	}
	if err := run("-C", dir, "fetch", "-q", "--depth", "1", "origin", ref, "--no-tags"); err != nil {
		return fail(err)
	}
	if err := run("-C", dir, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
		return fail(err)
	}
	return dir, cleanup, nil
}

// gitAuth 返回 git 的认证参数与环境（clone / push 共用）。
//   - SSH：私钥写 0600 到 dir/id_key，GIT_SSH_COMMAND 指定 -i + IdentitiesOnly + accept-new；
//   - token/basic：-c http.extraHeader=Authorization: Basic ...（不进 URL/参数）。
func gitAuth(repo Repo, dir string) (args []string, env []string, err error) {
	env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/true")
	args = []string{"-c", "credential.helper=", "-c", "core.askPass="}
	switch repo.Auth.Mode {
	case AuthModeSSH:
		keyPath := filepath.Join(dir, "id_key")
		// 私钥末尾必须有换行：少了会 "Load key: error in libcrypto" → GitHub 报 Permission denied
		// （env 注入或页面粘贴都可能丢末尾换行，这里统一补齐）。
		key := repo.Auth.Secret
		if key != "" && !strings.HasSuffix(key, "\n") {
			key += "\n"
		}
		if err = os.WriteFile(keyPath, []byte(key), 0o600); err != nil {
			return nil, nil, err
		}
		sshCmd := fmt.Sprintf("ssh -i %s -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=%s",
			keyPath, filepath.Join(dir, "known_hosts"))
		env = append(env, "GIT_SSH_COMMAND="+sshCmd)
	case AuthModeToken, AuthModeBasic:
		user := repo.Auth.Username
		if user == "" {
			user = "x-access-token"
		}
		basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + repo.Auth.Secret))
		args = append(args, "-c", "http.extraHeader=Authorization: Basic "+basic)
	}
	return args, env, nil
}
