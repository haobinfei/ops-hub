package release

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 用本地裸仓库做一次真实「一次 commit 写两侧 key + push」：
// 验证旧值读回、注释保留、author/committer 分离、push 后远端内容与提交信息。
func TestGitCLIWriterCommitKeysLocalBareRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("无 git 二进制")
	}
	root := t.TempDir()
	bare := filepath.Join(root, "repo.git")
	seed := filepath.Join(root, "seed")
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
			"GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v @ %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(bare, "init", "--bare", "-q")
	runGit(seed, "init", "-q", "-b", "master")
	orig := "# 顶部注释\nserving:\n  chartVersion:\n    next: 0.7.0\n    main: 0.7.0\n  replicas: 3\n"
	if err := os.WriteFile(filepath.Join(seed, "values.yaml"), []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(seed, "add", "values.yaml")
	runGit(seed, "commit", "-q", "-m", "init")
	runGit(seed, "remote", "add", "origin", "file://"+bare)
	runGit(seed, "push", "-q", "origin", "HEAD:refs/heads/master")

	repo := Repo{URL: "file://" + bare, Branch: "master", File: "values.yaml",
		Auth: RepoAuth{Mode: AuthModeToken}}
	w := &GitCLIWriter{}
	res, err := w.CommitKeys(context.Background(), repo,
		map[string]string{"serving.chartVersion.next": "0.8.0", "serving.chartVersion.main": "0.8.0"},
		CommitMessage("serving", "0.8.0", "R-1042"), "王锐", "wang@example.com")
	if err != nil {
		t.Fatalf("CommitKeys: %v", err)
	}
	if res.Before["serving.chartVersion.next"] != "0.7.0" || res.Before["serving.chartVersion.main"] != "0.7.0" {
		t.Fatalf("写前旧值不对：%v", res.Before)
	}
	if res.BeforeSHA == "" || res.CommitSHA == "" || res.BeforeSHA == res.CommitSHA {
		t.Fatalf("sha 不对：before=%q after=%q", res.BeforeSHA, res.CommitSHA)
	}

	// 远端内容：两侧 key 都改了、注释与其它 key 保留
	content := runGit(bare, "show", "master:values.yaml")
	if !strings.Contains(content, "next: 0.8.0") || !strings.Contains(content, "main: 0.8.0") {
		t.Fatalf("远端 values.yaml 未改对：\n%s", content)
	}
	if !strings.Contains(content, "# 顶部注释") || !strings.Contains(content, "replicas: 3") {
		t.Fatalf("注释/其它 key 丢了：\n%s", content)
	}
	// 提交信息 + author/committer 分离
	meta := runGit(bare, "log", "-1", "--format=%an|%cn|%s", "master")
	if meta != "王锐|ops-hub|release(serving): next+main 0.8.0 (R-1042)" {
		t.Fatalf("commit 元信息不对：%s", meta)
	}
	// ReadValues 读回新值
	vals, err := w.ReadValues(context.Background(), repo, []string{"serving.chartVersion.next", "serving.chartVersion.main"})
	if err != nil || vals["serving.chartVersion.next"] != "0.8.0" || vals["serving.chartVersion.main"] != "0.8.0" {
		t.Fatalf("ReadValues 不对：%v %v", err, vals)
	}
}
