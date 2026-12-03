package exec

// terraform 调用层。只做三件事：拼参数、跑子进程、把信号传下去。
//
// 三条容易忽略、但每次都会踩的规则：
//   1. 超时/取消先发 SIGINT 再等 60 秒 —— terraform 收到 SIGINT 会保存 state，
//      直接 SIGKILL 会留下锁和半写状态；
//   2. 子进程独立进程组，否则 kill 只杀掉 terraform 本身，provider 插件还活着；
//   3. 后端配置用 -backend-config 文件传，不往仓库目录里生成 .tf —— 生成物一旦
//      进了工作目录，本地和平台跑出来的结果就可能不是同一份。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type backendOpts struct {
	Bucket    string
	Key       string
	Region    string
	Endpoint  string
	AccessKey string
	SecretKey string
}

type tfRunner struct {
	bin string
	dir string
	env []string
	out io.Writer
}

// backendFile 生成 terraform 的 backend 配置（不是 .tf 代码，是 init 的输入参数）。
func backendFile(dir string, b backendOpts) (string, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "bucket = %q\n", b.Bucket)
	fmt.Fprintf(&sb, "key    = %q\n", b.Key)
	if b.Region != "" {
		fmt.Fprintf(&sb, "region = %q\n", b.Region)
	}
	if b.Endpoint != "" {
		fmt.Fprintf(&sb, "endpoints = {\n  s3 = %q\n}\n", b.Endpoint)
		// MinIO / OSS / COS 都不支持这些 AWS 专属探测，开着会直接 init 失败
		sb.WriteString("skip_credentials_validation = true\n")
		sb.WriteString("skip_region_validation      = true\n")
		sb.WriteString("skip_requesting_account_id  = true\n")
		sb.WriteString("skip_metadata_api_check     = true\n")
		sb.WriteString("use_path_style              = true\n")
	}
	if b.AccessKey != "" {
		fmt.Fprintf(&sb, "access_key = %q\n", b.AccessKey)
		fmt.Fprintf(&sb, "secret_key = %q\n", b.SecretKey)
	}
	p := filepath.Join(dir, "backend.tfbackend")
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		return "", err
	}
	return p, nil
}

// run 执行 terraform。返回退出码；2 在 -detailed-exitcode 下表示「有变更」，不是错误。
func (t *tfRunner) run(ctx context.Context, args ...string) (int, error) {
	cmd := exec.Command(t.bin, args...)
	cmd.Dir = t.dir
	cmd.Env = t.env
	cmd.Stdout = t.out
	cmd.Stderr = t.out
	// 独立进程组：超时时能一次收掉 terraform + provider 插件
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return -1, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		return exitCode(err)
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		select {
		case err := <-done:
			_ = err
			return -1, fmt.Errorf("已中止：%w", ctx.Err())
		case <-time.After(60 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			return -1, fmt.Errorf("中止超时，已强制结束：%w", ctx.Err())
		}
	}
}

func exitCode(err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return -1, err
}

// output 跑一条「只读、要拿输出」的子命令（show / state pull）。
// 这类命令出错时 stderr 才是有效信息，所以要把尾巴带进 error。
func (t *tfRunner) output(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, t.bin, args...)
	cmd.Dir = t.dir
	cmd.Env = t.env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%v: %s", err, tail(stderr.String(), 300))
	}
	return stdout.Bytes(), nil
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
