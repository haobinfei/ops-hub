package alertengine

import (
	"strings"
	"testing"
	"time"
)

func TestUnstableGroupingLabels(t *testing.T) {
	cases := []struct {
		expr     string
		wantHard []string
		wantSoft []string
		desc     string
	}{
		{`sum by (pod) (rate(container_cpu[5m])) > 0.8`, []string{"pod"}, nil, "按 pod 分组"},
		{`sum by (service) (rate(x[5m])) > 1`, nil, nil, "按 service 分组：稳定"},
		{`sum without (pod) (rate(x[5m])) > 1`, nil, nil, "without 移除 pod：安全"},
		{`sum by (instance) (rate(node_cpu[5m])) > 0.9`, nil, []string{"instance"}, "instance 需要人确认数据源"},
		{`sum by (namespace, container_id) (rate(x[5m])) > 1`, []string{"container_id"}, nil, "容器 ID 必然不稳定"},
		{`up{job="x"} < 1`, nil, nil, "裸指标：不做静态判断（误报太多）"},
		{`sum by (pod, region) (rate(x[5m])) / sum by (pod) (rate(y[5m])) > 0.1`, []string{"pod"}, nil, "多个 by 子句"},
	}
	for _, c := range cases {
		hard, soft := unstableGroupingLabels(c.expr)
		if strings.Join(hard, ",") != strings.Join(c.wantHard, ",") {
			t.Errorf("%s（%s）：hard 得到 %v 期望 %v", c.desc, c.expr, hard, c.wantHard)
		}
		if strings.Join(soft, ",") != strings.Join(c.wantSoft, ",") {
			t.Errorf("%s（%s）：soft 得到 %v 期望 %v", c.desc, c.expr, soft, c.wantSoft)
		}
	}
}

func TestCheckFingerprintStability(t *testing.T) {
	rules := []Rule{
		{ID: "a", Name: "按pod分组的CPU", Expr: `sum by (pod) (rate(x[5m])) > 0.8`, For: 5 * time.Minute},
		{ID: "b", Name: "for为0的pod分组", Expr: `sum by (pod) (x) > 0`, For: 0},
		{ID: "c", Name: "按service分组", Expr: `sum by (service) (x) > 0`, For: time.Minute},
		{ID: "d", Name: "按instance分组", Expr: `sum by (instance) (x) > 0`, For: 5 * time.Minute},
	}
	warns := CheckFingerprintStability(rules)
	if len(warns) != 2 {
		t.Fatalf("应产生 2 条警告（a 的 pod + d 的 instance），得到 %d:\n%s",
			len(warns), strings.Join(warns, "\n"))
	}
	joined := strings.Join(warns, "\n")
	if !strings.Contains(joined, "按pod分组的CPU") {
		t.Error("应指出 pod 分组的那条规则")
	}
	if !strings.Contains(joined, "按instance分组") {
		t.Error("应指出 instance 分组的那条规则")
	}
	if strings.Contains(joined, "for为0的pod分组") {
		t.Error("for=0 的规则不应警告（指纹怎么变都会立即触发）")
	}
	if strings.Contains(joined, "按service分组") {
		t.Error("按 service 分组不应警告")
	}
}
