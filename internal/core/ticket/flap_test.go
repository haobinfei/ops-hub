package ticket

import (
	"testing"
	"time"
)

func TestWithinFlapCooldown(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		resolved time.Time
		want     bool
	}{
		{"没恢复过", time.Time{}, false},
		{"刚恢复 1 分钟", now.Add(-1 * time.Minute), true},
		{"恢复 14 分钟", now.Add(-14 * time.Minute), true},
		{"恢复 16 分钟", now.Add(-16 * time.Minute), false},
		{"时间倒挂（数据异常）", now.Add(5 * time.Minute), false},
	}
	for _, c := range cases {
		if got := WithinFlapCooldown(c.resolved, now); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
		}
	}
}

func TestShouldMarkFlapping(t *testing.T) {
	if ShouldMarkFlapping(2) {
		t.Error("1 小时复发 2 次不该标记")
	}
	if !ShouldMarkFlapping(3) {
		t.Error("1 小时复发 3 次应标记 flapping")
	}
}
