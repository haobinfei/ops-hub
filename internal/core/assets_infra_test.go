package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInstanceHost(t *testing.T) {
	cases := []struct{ in, want string }{
		{"10.90.0.45:9121", "10.90.0.45"},
		{"[fd00::1]:9104", "fd00::1"},
		{"mysqld-exporter-abc", "mysqld-exporter-abc"},
		{" 10.0.0.1 ", "10.0.0.1"},
	}
	for _, c := range cases {
		if got := instanceHost(c.in); got != c.want {
			t.Errorf("instanceHost(%q)=%q，期望 %q", c.in, got, c.want)
		}
	}
}

// MySQL 中间件要能被 mysql_up 发现，且数据量/连接数/上限按 instance 回填。
func TestFillMySQLMetrics(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		var val string
		switch {
		case strings.Contains(q, "mysql_info_schema_table_size"):
			val = "377946112"
		case strings.Contains(q, "mysql_global_status_threads_connected"):
			val = "13"
		case strings.Contains(q, "mysql_global_variables_max_connections"):
			val = "5000"
		default:
			val = "1"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"result": []any{
					map[string]any{
						"metric": map[string]string{"instance": "10.90.0.126:9104"},
						"value":  []any{0, val},
					},
				},
			},
		})
	}))
	defer fake.Close()

	m := &Middleware{Kind: "mysql", Name: "mysqld-exporter-abc", Instance: "10.90.0.126:9104"}
	// 用 Name≠Instance 证明回填按 Instance 匹配，不按显示名。
	other := &Middleware{Kind: "redis", Name: "redis-exporter-abc", Instance: "10.90.0.45:9121"}
	byKey := map[string]*Middleware{"mysql/10.90.0.126:9104": m, "redis/10.90.0.45:9121": other}

	s := &Server{vm: newVMClient(fake.URL)}
	s.fillMySQLMetrics(context.Background(), byKey)

	if m.SizeBytes != 377946112 {
		t.Errorf("SizeBytes=%v，期望 377946112", m.SizeBytes)
	}
	if m.Conns != 13 {
		t.Errorf("Conns=%v，期望 13", m.Conns)
	}
	if m.MaxConns != 5000 {
		t.Errorf("MaxConns=%v，期望 5000", m.MaxConns)
	}
	if other.Conns != 0 || other.SizeBytes != 0 {
		t.Errorf("Redis 实例不该被 MySQL 指标回填：%+v", other)
	}
}
