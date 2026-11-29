package alertengine

import (
	"os"
	"strings"
	"testing"
	"time"
)

// 解析器的最小回归：用内联 fixture，不依赖仓库里的规则文件。
// 生产规则在 gitops 仓的 alerting/rules，由 ConfigMap 挂进来。
func TestExampleRulesParse(t *testing.T) {
	dir := t.TempDir()
	fixture := `busi_group: "serving"
rules:
  - id: fixture-a
    name: "测试规则 A"
    expr: up == 0
    for: "60s"
    severity: S2
  - id: fixture-b
    name: "测试规则 B"
    expr: rate(http_requests_total{code=~"5.."}[5m]) > 0
    for: "5m"
    severity: S3
  - id: fixture-c
    name: "测试规则 C"
    expr: pg_up == 0
    severity: S1
`
	if err := os.WriteFile(dir+"/fixture.yaml", []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := LoadRules(dir)
	if err != nil {
		t.Fatalf("规则解析失败: %v", err)
	}
	if len(rules) < 3 {
		t.Fatalf("规则太少: %d", len(rules))
	}
	for _, r := range rules {
		if r.BusiGroup == "" || r.Severity == "" || r.Expr == "" {
			t.Fatalf("规则字段缺失: %+v", r)
		}
	}
}

// TestMigratedRulesParse 校验从夜莺迁移过来的规则能被引擎解析。
//
// 规则文件在 gitops 仓库（alerting/rules），不随 portal 代码走，
// 所以用环境变量指定路径；未设置时跳过。
//
//	MIGRATED_RULES_DIR=../gitops/alerting/rules go test ./internal/alertengine/ -run TestMigratedRulesParse
func TestMigratedRulesParse(t *testing.T) {
	dir := os.Getenv("MIGRATED_RULES_DIR")
	if dir == "" {
		t.Skip("未设置 MIGRATED_RULES_DIR")
	}
	rules, err := LoadRules(dir)
	if err != nil {
		t.Fatalf("迁移规则解析失败: %v", err)
	}
	if len(rules) < 70 {
		t.Fatalf("迁移规则数量异常: %d（夜莺全部 79 条（含 5 条 loki））", len(rules))
	}
	// 每条规则都要能在 Redis 里定位状态：id 非空且唯一（LoadRules 已校验唯一）
	for _, r := range rules {
		if len(r.ID) != 12 {
			t.Fatalf("id 长度异常 %q（迁移脚本用 sha256 前 12 位）", r.ID)
		}
	}
	cnt := map[string]int{}
	for _, r := range rules {
		cnt[r.BusiGroup]++
	}
	t.Logf("按业务组：%v", cnt)
}

// 节点池聚合规则的形态必须能被加载器接受（多行 expr + 阈值 + join）。
//
// 千级节点下主机告警要按池聚合，规则长这样（见 docs/design/host-pool-rules.md）。
// 这里锁住两件事：块标量能解析、`>= 2` 这种带比较的表达式不被当成语法错误——
// 因为引擎语义是"结果非空即触发"，阈值写在表达式里，不是单独的字段。
func TestPoolRuleShapeParses(t *testing.T) {
	dir := t.TempDir()
	content := `busi_group: infra
cluster: k8s-test
rules:
  - id: k8s-test-node-pool-down
    name: k8s-test 节点池多台失联
    expr: |
      count by (pool) (
        label_replace(
          (up{job="node-exporter",cluster="k8s-test"} == 0)
            * on (pod) group_left (node) kube_pod_info{cluster="k8s-test"},
          "pool", "$1", "node", "^(.*)-[0-9]+$"
        )
      ) >= 2
    for: 60s
    severity: S1
`
	if err := os.WriteFile(dir+"/host-pool.yaml", []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, err := LoadRules(dir)
	if err != nil {
		t.Fatalf("池级规则应能解析: %v", err)
	}
	if len(rules) != 1 {
		t.Fatalf("应解析出 1 条规则，实际 %d", len(rules))
	}
	r := rules[0]
	if !strings.Contains(r.Expr, "count by (pool)") || !strings.Contains(r.Expr, ">= 2") {
		t.Errorf("多行表达式被截断: %q", r.Expr)
	}
	if r.For != time.Minute {
		t.Errorf("for 应为 1m，实际 %v", r.For)
	}
}
