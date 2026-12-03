package exec

// 拉代码。用 git 二进制而不是库：仓库可能有 LFS、submodule、自签证书、
// 私有 GitLab 的各种认证方式。重新实现一遍 GIit 协议是负收益。

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type checkoutOpts struct {
	RepoURL string
	Ref     string
	SHA     string
	Token   string
	// User 是 HTTPS basic auth 的用户名。PAT 用 oauth2，GitLab deploy token
	// 必须用它自己的用户名（gitlab+deploy-token-N）——用错就是 401，
	// 而 git 的报错只说 authentication failed，很难归因。
	User string
	Dir  string
	Out  io.Writer
	// Depth 默认 1。要 checkout 历史提交（apply/drift）时传大一点，
	// 否则目标 commit 根本不在本地对象库里。
	Depth int
}

// checkout 把仓库拉到 dir，返回实际检出的 commit sha。
//
// 令牌不放进 URL，而是走 extraHeader：URL 会出现在 git 的错误信息、ps 输出和
// 我们的日志里，一旦带上 token 就等于把它写进了日志。
func checkout(ctx context.Context, o checkoutOpts) (string, error) {
	if err := os.MkdirAll(o.Dir, 0o750); err != nil {
		return "", err
	}
	ref := o.Ref
	if ref == "" {
		ref = "HEAD"
	}
	depth := o.Depth
	if depth <= 0 {
		depth = 1
	}
	if err := git(ctx, o, "init", "-q", o.Dir); err != nil {
		return "", err
	}
	if err := git(ctx, o, "-C", o.Dir, "remote", "add", "origin", o.RepoURL); err != nil {
		return "", err
	}
	// 先取 ref。--depth 是为了不让「拉一个 monorepo 的完整历史」拖垮 runner。
	if err := git(ctx, o, "-C", o.Dir, "fetch", "-q", "--depth", strconv.Itoa(depth), "origin", ref, "--no-tags"); err != nil {
		return "", fmt.Errorf("拉取 %s 失败: %w", ref, err)
	}
	if err := git(ctx, o, "-C", o.Dir, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
		return "", err
	}
	head, err := gitOut(ctx, o, "-C", o.Dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	head = strings.TrimSpace(head)

	// 漂移检测要跑 last_applied_sha、apply 要跑 plan 当时的 commit，
	// 它们通常不在分支顶端。先看本地有没有，没有再按 sha 取一次。
	if o.SHA != "" && head != o.SHA {
		if _, err := gitOut(ctx, o, "-C", o.Dir, "cat-file", "-e", o.SHA+"^{commit}"); err != nil {
			_ = git(ctx, o, "-C", o.Dir, "fetch", "-q", "--depth", "1", "origin", o.SHA, "--no-tags")
		}
		if err := git(ctx, o, "-C", o.Dir, "checkout", "-q", "--detach", o.SHA); err == nil {
			if h, err := gitOut(ctx, o, "-C", o.Dir, "rev-parse", "HEAD"); err == nil {
				head = strings.TrimSpace(h)
			}
		}
	}
	// 拉不到就如实返回当前 HEAD，由上层判定不一致并拒绝执行。
	// 悄悄在别的提交上 apply 比报错糟得多。
	return head, nil
}

func git(ctx context.Context, o checkoutOpts, args ...string) error {
	_, err := runGit(ctx, o, false, args...)
	return err
}

func gitOut(ctx context.Context, o checkoutOpts, args ...string) (string, error) {
	return runGit(ctx, o, true, args...)
}

// runGit 的 capture 决定 stdout 去哪：
//   - capture=true  ：命令输出要当返回值（rev-parse），必须独占 stdout；
//   - capture=false ：输出直接进日志。
//
// 两者不能同时设置 —— cmd.Output() 内部会自己设 Stdout，外面再设一次就是
// "exec: Stdout already set"，而这条错误曾经让所有 run 都卡在拉代码这一步。
func runGit(ctx context.Context, o checkoutOpts, capture bool, args ...string) (string, error) {
	all := append([]string{"-c", "credential.helper=", "-c", "core.askPass="}, args...)
	if o.Token != "" {
		user := o.User
		if user == "" {
			user = "oauth2"
		}
		basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + o.Token))
		all = append([]string{"-c", "http.extraHeader=Authorization: Basic " + basic}, all...)
	}
	cmd := exec.CommandContext(ctx, "git", all...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=/bin/true")
	var stdout, stderr bytes.Buffer
	cmd.Stderr = &stderr
	switch {
	case capture:
		cmd.Stdout = &stdout
	case o.Out != nil:
		cmd.Stdout = o.Out
	}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("%s", msg)
	}
	return stdout.String(), nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
