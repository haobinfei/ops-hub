package exec

// 执行器里能纯函数测的部分：后端配置与日志落盘。
// 完整链路要 DB + terraform + 云账号，留给环境联调；
// 但这两块一旦错，症状分别是「init 直接失败」和「日志永远空」，值得先锁住。

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackendFile(t *testing.T) {
	dir := t.TempDir()
	p, err := backendFile(dir, backendOpts{
		Bucket: "ops-hub-tfstate", Key: "aliyun/prod/network/terraform.tfstate",
		Region: "cn-hangzhou", Endpoint: "http://minio:9000",
	})
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{
		`bucket = "ops-hub-tfstate"`,
		`key    = "aliyun/prod/network/terraform.tfstate"`,
		`endpoints = {`,
		`skip_credentials_validation = true`,
		`use_path_style              = true`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("缺少 %q\n实际:\n%s", want, got)
		}
	}
	// MinIO 下这三个跳过是必须的：不跳过的话 init 会去探测 AWS 元数据服务，
	// 在集群里表现为超时 30 秒后失败，报错还指向网络。
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("权限 = %v，期望 0600（里面有桶密钥）", fi.Mode().Perm())
	}
}

func TestBackendFileWithoutEndpoint(t *testing.T) {
	dir := t.TempDir()
	p, err := backendFile(dir, backendOpts{Bucket: "b", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	// 标准 S3 不能带 endpoints/use_path_style，否则会连到不存在的地址
	if strings.Contains(string(b), "use_path_style") {
		t.Errorf("没有自定义 endpoint 时不应写 use_path_style:\n%s", b)
	}
}

type memStore struct {
	objects map[string][]byte
}

func (m *memStore) Put(_ context.Context, key string, r io.Reader, _ int64, _ string) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.objects[key] = b
	return nil
}

func (m *memStore) Get(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(m.objects[key])), nil
}

func (m *memStore) Delete(_ context.Context, key string) error {
	delete(m.objects, key)
	return nil
}

func TestLogSinkFlush(t *testing.T) {
	ms := &memStore{objects: map[string][]byte{}}
	s := newLogSink(ms, "ws/p1.log")
	_, _ = s.Write([]byte("line-1\nline-2\n"))
	if err := s.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if string(ms.objects["ws/p1.log"]) != "line-1\nline-2\n" {
		t.Errorf("日志内容不对: %q", ms.objects["ws/p1.log"])
	}
	// 再写一次应当整体覆盖（追加由本地 buffer 负责，存储层只认最终内容）
	_, _ = s.Write([]byte("line-3\n"))
	if err := s.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ms.objects["ws/p1.log"]), "line-3") {
		t.Errorf("第二次 flush 丢了新行: %q", ms.objects["ws/p1.log"])
	}
}

func TestLogSinkEmptyNoop(t *testing.T) {
	ms := &memStore{objects: map[string][]byte{}}
	s := newLogSink(ms, "k")
	if err := s.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ms.objects) != 0 {
		t.Errorf("空日志不该写对象存储：会产生一堆 0 字节对象")
	}
}

func TestLogSinkTruncatesHugeLog(t *testing.T) {
	ms := &memStore{objects: map[string][]byte{}}
	s := newLogSink(ms, "k")
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	for i := 0; i < 10; i++ {
		_, _ = s.Write(chunk)
	}
	if err := s.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := len(ms.objects["k"])
	// 上限 8MB，截断后保留后半段；不能无限增长把桶写爆
	if got > 8<<20 {
		t.Errorf("日志 %d 字节，超过 8MB 上限", got)
	}
	if got < 1000 {
		t.Errorf("截断后几乎为空（%d），后段应保留", got)
	}
}

func TestShortSHA(t *testing.T) {
	if short("0123456789abcdef") != "0123456" {
		t.Error("short 应取前 7 位")
	}
	if short("abc") != "abc" {
		t.Error("短 sha 不应被截断")
	}
}

func TestBackendType(t *testing.T) {
	dir := t.TempDir()
	if got := backendType(dir); got != "" {
		t.Errorf("没有元数据时应返回空，实际 %q", got)
	}
	td := filepath.Join(dir, ".terraform")
	if err := os.MkdirAll(td, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(td, "terraform.tfstate"),
		[]byte(`{"backend":{"type":"s3","config":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := backendType(dir); got != "s3" {
		t.Errorf("backend type = %q，期望 s3", got)
	}
	// 本地后端必须被识别出来 —— 这是「state 落进 Pod」的唯一前兆
	if err := os.WriteFile(filepath.Join(td, "terraform.tfstate"),
		[]byte(`{"backend":{"type":"local"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := backendType(dir); got != "local" {
		t.Errorf("backend type = %q，期望 local", got)
	}
}

// 用本地仓库跑一遍 checkout：这条路径曾经因为「stdout 既给日志又给 Output()」
// 直接报 exec: Stdout already set，而手工 git clone 验不出来 —— 它不走这段代码。
func TestCheckoutLocalRepo(t *testing.T) {
	src := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(src, "main.tf"), []byte("# smoke\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "init")

	var log bytes.Buffer
	dst := filepath.Join(t.TempDir(), "dst")
	sha, err := checkout(context.Background(), checkoutOpts{
		RepoURL: src, Ref: "main", Dir: dst, Out: &log, Depth: 1,
	})
	if err != nil {
		t.Fatalf("checkout 失败: %v", err)
	}
	if len(sha) != 40 {
		t.Fatalf("应返回完整 commit sha，实际 %q", sha)
	}
	if _, err := os.Stat(filepath.Join(dst, "main.tf")); err != nil {
		t.Errorf("检出后应有 main.tf: %v", err)
	}
}
