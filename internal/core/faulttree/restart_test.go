package faulttree

import "testing"

// 重启分档：page 已从字典删除，"立刻叫人"改由 severity=S1 表达
// （S1 的升级时长默认 5 分钟，等价于立刻叫人，但只有一套机制）。
func TestRestartNotify(t *testing.T) {
	cases := []struct {
		name          string
		restarts, oom int
		wantNotify    Notify
		wantSeverity  string
	}{
		{"偶发重启 → 证据", 1, 0, NotifyEvidence, ""},
		{"3 次仍算偶发", 3, 0, NotifyEvidence, ""},
		{"4 次 → 建单", 4, 0, NotifyTicket, ""},
		{"10 次仍按规则严重度", 10, 0, NotifyTicket, ""},
		{"11 次 → S1（等价于叫人）", 11, 0, NotifyTicket, "S1"},
		{"连续 OOM 3 次 → S1", 2, 3, NotifyTicket, "S1"},
		{"0 次（规则写错）→ 中间档", 0, 0, NotifyTicket, ""},
	}
	for _, c := range cases {
		got := RestartNotify(c.restarts, c.oom)
		if got.Notify != c.wantNotify || got.Severity != c.wantSeverity {
			t.Errorf("%s: 得到 notify=%s severity=%q，期望 %s / %q",
				c.name, got.Notify, got.Severity, c.wantNotify, c.wantSeverity)
		}
		if got.Reason == "" {
			t.Errorf("%s: 应给出理由（页面上要显示为什么这么分）", c.name)
		}
		if got.Notify == "" || !got.Notify.Valid() {
			t.Errorf("%s: 分档结果必须是合法级别，得到 %q", c.name, got.Notify)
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

// page 不该再出现在合法值里；存量 page 要走默认值落到 ticket
func TestNotifyNoPage(t *testing.T) {
	if Notify("page").Valid() {
		t.Error("page 已删除，不该是合法级别")
	}
	if Notify("page").IsEvidence() {
		t.Error("page 不是 evidence")
	}
	if !Notify("ticket").Valid() || !Notify("evidence").Valid() {
		t.Error("ticket / evidence 应合法")
	}
	if Notify("").Valid() {
		t.Error("空值不该合法（调用方走默认 ticket）")
	}
}
