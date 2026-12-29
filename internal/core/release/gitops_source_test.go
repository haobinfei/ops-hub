package release

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 用本地临时仓库验证 GitRepoSource 的浅克隆 + 读文件 + 非 yaml 过滤 + 路径安全。
// （不连网、不碰真实 gitops 仓；auth 走 token 模式但 secret 为空，本地 file:// 不需要认证。）
func TestGitRepoSourceLocalRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("无 git 二进制")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q", "-b", "master")
	if err := os.WriteFile(filepath.Join(dir, "values.yaml"),
		[]byte("serving:\n  chartVersion:\n    next: 0.8.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "templates", "app.yaml"), []byte("kind: Application\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi"), 0o644)
	run("add", ".")
	run("commit", "-q", "-m", "init")

	src := &GitRepoSource{}
	repo := Repo{URL: "file://" + dir, Branch: "master", Auth: RepoAuth{Mode: AuthModeToken}}
	files, err := src.ReadFiles(context.Background(), repo)
	if err != nil {
		t.Fatalf("ReadFiles: %v", err)
	}
	mp := map[string]string{}
	for _, f := range files {
		mp[f.Path] = string(f.Content)
	}
	if !strings.Contains(mp["values.yaml"], "chartVersion") {
		t.Fatalf("应读到 values.yaml：%v", mp)
	}
	if _, ok := mp["templates/app.yaml"]; !ok {
		t.Fatalf("templates/app.yaml 也应被列出（过滤交给 FilterRepoFiles）：%v", mp)
	}
	if _, ok := mp["README.md"]; ok {
		t.Fatal("非 yaml 不该返回")
	}

	raw, err := src.ReadFile(context.Background(), repo, "values.yaml")
	if err != nil || !strings.Contains(string(raw), "0.8.0") {
		t.Fatalf("ReadFile: %v %q", err, string(raw))
	}
	if _, err := src.ReadFile(context.Background(), repo, "does-not-exist.yaml"); err == nil {
		t.Fatal("不存在的文件应报错")
	}
}

func TestNormalizeRepoURL(t *testing.T) {
	cases := []struct{ in, mode, want string }{
		{"github.com/haobinfei/gitops", AuthModeSSH, "git@github.com:haobinfei/gitops.git"},
		{"github.com/haobinfei/gitops", AuthModeToken, "https://github.com/haobinfei/gitops.git"},
		{"git@github.com:haobinfei/gitops.git", AuthModeSSH, "git@github.com:haobinfei/gitops.git"},
		{"https://github.com/x/y.git", AuthModeToken, "https://github.com/x/y.git"},
		{"file:///tmp/x", AuthModeToken, "file:///tmp/x"},
		{"", AuthModeSSH, ""},
	}
	for _, c := range cases {
		if got := NormalizeRepoURL(c.in, c.mode); got != c.want {
			t.Errorf("NormalizeRepoURL(%q,%s) = %q，期望 %q", c.in, c.mode, got, c.want)
		}
	}
}
