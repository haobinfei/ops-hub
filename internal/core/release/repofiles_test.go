package release

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestContainsChartVersion(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"顶层", "serving:\n  chartVersion:\n    next: 0.8.0\n", true},
		{"嵌套多层", "zhulong:\n  chartVersion:\n    next:\n      api: 0.8.0\n", true},
		{"无该键", "serving:\n  replicas: 3\n", false},
		{"空文件", "", false},
		{"带注释", "# chartVersion 不在键位\nserving:\n  other: 1\n", false},
	}
	for _, c := range cases {
		got, err := ContainsChartVersion([]byte(c.src))
		if err != nil {
			t.Fatalf("%s: 不应报错：%v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: 期望 %v，实际 %v", c.name, c.want, got)
		}
	}
	if _, err := ContainsChartVersion([]byte(":\n  - [unclosed")); err == nil {
		t.Error("非法 yaml 应报错（调用方记 parse_error）")
	}
}

func TestFilterRepoFiles(t *testing.T) {
	withCV := []byte("serving:\n  chartVersion:\n    next: 0.8.0\n")
	noCV := []byte("serving:\n  replicas: 3\n")
	big := append([]byte("serving:\n  chartVersion:\n    next: 1.0.0\n"), bytes.Repeat([]byte("#"), MaxRepoFileBytes+10)...)

	files := []RepoFile{
		{Path: "values.yaml", Content: withCV},
		{Path: "values-secrets.yaml", Content: withCV},
		{Path: "templates/62-ops-hub.yaml", Content: withCV},
		{Path: "charts/serving/values.yaml", Content: withCV},
		{Path: "README.md", Content: []byte("# readme")},
		{Path: "apps/nochart.yaml", Content: noCV},
		{Path: "big.yaml", Content: big},
		{Path: "broken.yaml", Content: []byte(":\n  - [unclosed")},
		{Path: "./nested/values-prod.yaml", Content: withCV},
	}
	kept, skipped := FilterRepoFiles(files)
	wantKept := []string{"nested/values-prod.yaml", "values.yaml"}
	if strings.Join(kept, ",") != strings.Join(wantKept, ",") {
		t.Fatalf("候选文件不符：%v（期望 %v）", kept, wantKept)
	}
	reasons := map[string]string{}
	for _, s := range skipped {
		reasons[s.Path] = s.Reason
	}
	expect := map[string]string{
		"values-secrets.yaml":        SkipSecretPath,
		"templates/62-ops-hub.yaml":  SkipExcludedPath,
		"charts/serving/values.yaml": SkipExcludedPath,
		"README.md":                  SkipNotYAML,
		"apps/nochart.yaml":          SkipNoChartVersion,
		"big.yaml":                   SkipTooLarge,
		"broken.yaml":                SkipParseError,
	}
	for p, want := range expect {
		if reasons[p] != want {
			t.Errorf("%s 跳过原因期望 %s，实际 %q", p, want, reasons[p])
		}
	}
	if len(kept) != len(wantKept) {
		t.Errorf("不应有漏网：%v", kept)
	}
}

func TestFilterRepoFilesSkipsGitDir(t *testing.T) {
	withCV := []byte("a:\n  chartVersion: 1.0.0\n")
	files := []RepoFile{
		{Path: ".git/foo.yaml", Content: withCV},
		{Path: "a/values.yaml", Content: withCV},
	}
	kept, skipped := FilterRepoFiles(files)
	if len(kept) != 1 || kept[0] != "a/values.yaml" {
		t.Fatalf("只该留 a/values.yaml：%v", kept)
	}
	if len(skipped) != 1 || skipped[0].Path != ".git/foo.yaml" || skipped[0].Reason != SkipExcludedPath {
		t.Fatalf(".git 下应记 excluded_path：%+v", skipped)
	}
}

func TestFilterRepoFilesLimit(t *testing.T) {
	withCV := []byte("a:\n  chartVersion: 1.0.0\n")
	files := make([]RepoFile, 0, MaxRepoFiles+5)
	for i := 0; i < MaxRepoFiles+5; i++ {
		files = append(files, RepoFile{Path: fmt.Sprintf("f%03d.yaml", i), Content: withCV})
	}
	kept, skipped := FilterRepoFiles(files)
	if len(kept) != MaxRepoFiles {
		t.Fatalf("应只留 %d 个，实际 %d", MaxRepoFiles, len(kept))
	}
	over := 0
	for _, s := range skipped {
		if s.Reason == SkipOverLimit {
			over++
		}
	}
	if over != 5 {
		t.Fatalf("应记 5 个 over_limit，实际 %d", over)
	}
}
