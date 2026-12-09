package core

import "testing"

// application_name 的写法千奇百怪，规整错了会直接导致误并（把两个 app 归成一个）。
func TestNormalizeAppName(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"payment-gateway", "payment-gateway"},                     // 已经是 app_id
		{"payment-gateway-7f8c9d-x2k4", "payment-gateway"},         // k8s Pod 名 → 去掉 hash 与随机后缀
		{"payment-gateway?ApplicationName=foo", "payment-gateway"}, // JDBC 拼了参数
		{"", ""},
		{"-", ""},
		{"unknown", ""},
		{"  api  ", "api"},
		// 短横线分段但第二段不是 hash：不能乱切，否则会把 a-b-c 切成 a
		{"a-b-c", "a-b-c"},
	}
	for _, c := range cases {
		if got := normalizeAppName(c.in); got != c.want {
			t.Errorf("normalizeAppName(%q)=%q，期望 %q", c.in, got, c.want)
		}
	}
}

func TestLooksLikeHash(t *testing.T) {
	// k8s 生成的后缀：8~10 位小写字母数字
	for _, s := range []string{"7f8c9d", "7f8c9dab", "abc12345", "abcdefghij"} {
		if !looksLikeHash(s) {
			t.Errorf("%q 应判为 hash", s)
		}
	}
	for _, s := range []string{"", "abc", "abcde", "abcdefghijk", "ABC12345", "abc-defg"} {
		if looksLikeHash(s) {
			t.Errorf("%q 不该判为 hash", s)
		}
	}
}
