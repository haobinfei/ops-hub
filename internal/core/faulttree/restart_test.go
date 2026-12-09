package faulttree

import "testing"

func TestRestartNotify(t *testing.T) {
	cases := []struct {
		restarts, oom int
		want          Notify
	}{
		{1, 0, NotifyEvidence},
		{3, 0, NotifyEvidence},
		{4, 0, NotifyTicket},
		{10, 0, NotifyTicket},
		{11, 0, NotifyPage},
		{2, 3, NotifyPage}, // 连续 OOM 比次数更严重
		{0, 0, NotifyTicket},
	}
	for _, c := range cases {
		if got := RestartNotify(c.restarts, c.oom); got != c.want {
			t.Errorf("restarts=%d oom=%d: 期望 %s，得到 %s", c.restarts, c.oom, c.want, got)
		}
	}
}

func TestIsRestartRule(t *testing.T) {
	for _, r := range []string{"Pod 重启次数异常", "container_restart", "OOMKilled 连续", "Redis 内存"} {
		want := r != "Redis 内存"
		if got := IsRestartRule(r); got != want {
			t.Errorf("%q: 期望 %v，得到 %v", r, want, got)
		}
	}
}
