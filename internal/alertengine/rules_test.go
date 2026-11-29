package alertengine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShardOwns(t *testing.T) {
	// Total<=1 表示不分片：全部规则都归本副本
	single := Shard{Index: 0, Total: 1}
	if !single.Owns("any-rule") {
		t.Fatal("单副本应该拥有所有规则")
	}

	// 3 个副本：规则要均匀分布，且每条恰好归一个副本
	s := 0
	ids := make([]string, 300)
	for i := range ids {
		ids[i] = string(rune('a' + i%26)) + string(rune('0'+i/26%10)) + string(rune('A'+i%17))
	}
	owned := make([]int, 3)
	for _, id := range ids {
		cnt := 0
		for idx := 0; idx < 3; idx++ {
			if (Shard{Index: idx, Total: 3}).Owns(id) {
				cnt++
				owned[idx]++
			}
		}
		if cnt != 1 {
			t.Fatalf("规则 %q 被 %d 个副本同时拥有（必须恰好 1 个）", id, cnt)
		}
		s++
	}
	for idx, n := range owned {
		// 300 条分 3 份，期望各 100，允许 ±40 的哈希偏差
		if n < 60 || n > 140 {
			t.Fatalf("副本 %d 分到 %d 条，分布明显不均", idx, n)
		}
	}

	// 确定性：同一个 id 反复算必须一致（否则扩缩容时会丢状态）
	for _, id := range ids[:20] {
		first := (Shard{Index: 1, Total: 3}).Owns(id)
		for i := 0; i < 5; i++ {
			if (Shard{Index: 1, Total: 3}).Owns(id) != first {
				t.Fatalf("规则 %q 的分片结果不稳定", id)
			}
		}
	}
}

func TestFingerprintStable(t *testing.T) {
	a := map[string]string{"pod": "order-1", "namespace": "serving"}
	b := map[string]string{"namespace": "serving", "pod": "order-1"} // 插入顺序不同
	if Fingerprint(a) != Fingerprint(b) {
		t.Fatal("label 顺序不应影响指纹")
	}
	c := map[string]string{"pod": "order-2", "namespace": "serving"}
	if Fingerprint(a) == Fingerprint(c) {
		t.Fatal("不同 label 值必须得到不同指纹")
	}
	if Fingerprint(nil) != Fingerprint(map[string]string{}) {
		t.Fatal("空 label 应一致")
	}
}

func TestParseFor(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
		bad  bool
	}{
		{"", 0, false},
		{"0", 0, false},
		{"60s", time.Minute, false},
		{"5m", 5 * time.Minute, false},
		{"300", 300 * time.Second, false}, // 夜莺导出的是裸秒数
		{"-1m", 0, true},
		{"abc", 0, true},
	}
	for _, c := range cases {
		got, err := parseFor(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("%q 应报错", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q 解析失败: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("%q 得到 %v 期望 %v", c.in, got, c.want)
		}
	}
}

func writeRules(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadRules(t *testing.T) {
	dir := writeRules(t, map[string]string{
		"serving.yaml": `
busi_group: serving
cluster: k8s-test
rules:
  - id: pod-restart
    name: serving Pod 反复重启
    expr: increase(kube_pod_container_status_restarts_total{namespace="serving"}[15m]) > 1
    for: 60s
    severity: S1
    annotations:
      summary: 重启次数异常
  - id: disabled-one
    name: 已禁用
    expr: vector(1) > 0
    for: 0
    severity: S3
    enabled: false
`,
	})
	rules, err := LoadRules(dir)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("应加载 2 条，得到 %d", len(rules))
	}
	if rules[0].ID != "pod-restart" || rules[0].BusiGroup != "serving" ||
		rules[0].Severity != "S1" || rules[0].For != time.Minute || !rules[0].Enabled {
		t.Fatalf("字段解析错误: %+v", rules[0])
	}
	if rules[0].Annotations["summary"] != "重启次数异常" {
		t.Fatal("annotations 丢失")
	}
	if rules[1].Enabled {
		t.Fatal("enabled: false 应生效")
	}

	// EnabledRules 过滤
	if got := EnabledRules(rules); len(got) != 1 {
		t.Fatalf("启用规则应为 1 条，得到 %d", len(got))
	}
}

func TestLoadRulesValidation(t *testing.T) {
	cases := map[string]map[string]string{
		"缺 id": {"a.yaml": "busi_group: g\nrules:\n  - expr: up<1\n    severity: S1\n"},
		"空 expr": {"a.yaml": "busi_group: g\nrules:\n  - id: x\n    severity: S1\n"},
		"severity 非法": {"a.yaml": "busi_group: g\nrules:\n  - id: x\n    expr: up<1\n    severity: P0\n"},
		"缺 busi_group": {"a.yaml": "rules:\n  - id: x\n    expr: up<1\n    severity: S1\n"},
		"id 重复": {"a.yaml": "busi_group: g\nrules:\n  - {id: x, expr: up<1, severity: S1}\n",
			"b.yaml": "busi_group: g\nrules:\n  - {id: x, expr: up>1, severity: S2}\n"},
	}
	for name, files := range cases {
		dir := writeRules(t, files)
		if _, err := LoadRules(dir); err == nil {
			t.Errorf("%s：应该报错但没有", name)
		}
	}
}
