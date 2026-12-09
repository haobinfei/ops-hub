package ticket

import (
	"testing"
	"time"
)

// 场景：发版 bug → DB 连接打满（集群外）→ 超时 → 5xx。
// 这些纯函数决定"告警落到哪个 incident"，弄错就是误并，所以逐条钉住。
func TestDimsOf(t *testing.T) {
	ev := AlertEvent{
		RuleName: "网关 5xx 比例过高",
		Labels: map[string]string{
			"cluster":   "c1",
			"node":      "k8s-pr-01",
			"service":   "api",
			"namespace": "serving",
			"pod":       "api-abc",    // 易变维度不该进
			"instance":  "10.0.0.1:9", // 同样不进
		},
	}
	d := dimsOf(ev)
	want := map[string]string{"cluster": "c1", "node": "k8s-pr-01", "service": "api", "namespace": "serving"}
	if len(d) != len(want) {
		t.Fatalf("维度数不对：%v", d)
	}
	for k, v := range want {
		if d[k] != v {
			t.Errorf("维度 %s=%q，期望 %q", k, d[k], v)
		}
	}
	if _, ok := d["pod"]; ok {
		t.Error("pod 是易变维度，不该参与合并")
	}
}

// service 缺失时用 app_id 兜底（有些规则只带 app_service）
func TestDimsOfServiceFallback(t *testing.T) {
	ev := AlertEvent{Labels: map[string]string{"cluster": "c1", "platform_io_app_id": "order-api"}}
	if got := dimsOf(ev)["service"]; got != "order-api" {
		t.Errorf("service 应从 app_id 兜底，得到 %q", got)
	}
}

func TestDepOf(t *testing.T) {
	cases := []struct {
		name string
		ev   AlertEvent
		want string
	}{
		{"显式中间件标签", AlertEvent{Labels: map[string]string{"middleware_kind": "postgresql", "middleware": "pg-prod-01"}}, "postgresql:pg-prod-01"},
		{"按规则名判 PG", AlertEvent{RuleName: "数据库连接打满", Target: "pg-prod-01"}, "postgresql:pg-prod-01"},
		{"Redis", AlertEvent{RuleName: "Redis 内存不足", Target: "redis-1"}, "redis:redis-1"},
		{"业务告警不是依赖", AlertEvent{RuleName: "网关 5xx 比例过高", Target: "api"}, ""},
		{"判出类型但拿不到实例名", AlertEvent{RuleName: "数据库连接打满"}, ""},
	}
	for _, c := range cases {
		if got := depOf(c.ev); got != c.want {
			t.Errorf("%s: depOf=%q，期望 %q", c.name, got, c.want)
		}
	}
}

func TestScopeOf(t *testing.T) {
	cases := []struct {
		name string
		ev   AlertEvent
		want string
	}{
		{"集群内资源", AlertEvent{Labels: map[string]string{"cluster": "c1"}}, "cluster:c1"},
		// 关键：集群外共享资源必须判成 global，否则跨集群合并永远发生不了
		{"集群外 DB（无 cluster）", AlertEvent{RuleName: "数据库连接打满", Target: "pg-1"}, "global"},
		{"集群内中间件（有 cluster）", AlertEvent{RuleName: "Redis 内存不足", Target: "r-1", Labels: map[string]string{"cluster": "c1"}}, "cluster:c1"},
		{"既无 cluster 也无依赖", AlertEvent{RuleName: "网关 5xx 比例过高"}, ""},
	}
	for _, c := range cases {
		if got := scopeOf(c.ev); got != c.want {
			t.Errorf("%s: scopeOf=%q，期望 %q", c.name, got, c.want)
		}
	}
}

func TestNullableUUID(t *testing.T) {
	if nullableUUID("") != nil {
		t.Error("空串应写成 NULL")
	}
	if nullableUUID("  ") != nil {
		t.Error("空白串应写成 NULL")
	}
	if got := nullableUUID("abc"); got != "abc" {
		t.Errorf("正常 id 应原样返回，得到 %v", got)
	}
}

var _ = time.Now
