package release

import (
	"strings"
	"testing"
)

func TestSetYAMLKeysPreservesCommentsAndOtherKeys(t *testing.T) {
	src := `# 顶部注释
serving:
  # 版本号（Kargo 晋级要改它）
  chartVersion:
    next: 0.7.0 # 小流量
    main: 0.7.0
  replicas: 3
`
	out, err := SetYAMLKeys([]byte(src), map[string]string{
		"serving.chartVersion.next": "0.8.0",
		"serving.chartVersion.main": "0.8.0",
	})
	if err != nil {
		t.Fatalf("SetYAMLKeys: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "# 顶部注释") || !strings.Contains(s, "# 版本号") {
		t.Fatalf("注释丢了：\n%s", s)
	}
	for _, want := range []string{"next: 0.8.0", "main: 0.8.0", "replicas: 3"} {
		if !strings.Contains(s, want) {
			t.Errorf("缺 %q：\n%s", want, s)
		}
	}
	vals, err := YAMLValues(out, []string{"serving.chartVersion.next", "serving.chartVersion.main", "serving.replicas", "serving.nope"})
	if err != nil {
		t.Fatal(err)
	}
	if vals["serving.chartVersion.next"] != "0.8.0" || vals["serving.chartVersion.main"] != "0.8.0" ||
		vals["serving.replicas"] != "3" || vals["serving.nope"] != "" {
		t.Fatalf("读回不对：%v", vals)
	}
}

func TestSetYAMLKeysCreatesMissingPath(t *testing.T) {
	out, err := SetYAMLKeys([]byte("foo: 1\n"), map[string]string{"a.b.c": "x"})
	if err != nil {
		t.Fatal(err)
	}
	vals, _ := YAMLValues(out, []string{"a.b.c", "foo"})
	if vals["a.b.c"] != "x" || vals["foo"] != "1" {
		t.Fatalf("新增路径不对：\n%s", out)
	}
	// 中间节点是标量 → 报错而不是覆盖整棵子树
	if _, err := SetYAMLKeys([]byte("a: scalar\n"), map[string]string{"a.b": "x"}); err == nil {
		t.Fatal("中间节点非映射应报错")
	}
}

func TestYAMLValuesNested(t *testing.T) {
	src := "zhulong:\n  chartVersion:\n    next:\n      api: 1.5.0\n    main:\n      api: 1.5.0\n"
	vals, err := YAMLValues([]byte(src), []string{"zhulong.chartVersion.next.api", "zhulong.chartVersion.main.api"})
	if err != nil {
		t.Fatal(err)
	}
	if vals["zhulong.chartVersion.next.api"] != "1.5.0" || vals["zhulong.chartVersion.main.api"] != "1.5.0" {
		t.Fatalf("嵌套读不对：%v", vals)
	}
}
