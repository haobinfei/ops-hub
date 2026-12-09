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

// FlapActionFor 是"接线与否"的判据所在。
//
// 为什么专门测它：2026-12-09 之前，本文件的纯函数都写好了，但 Ingest 的重开
// 分支无条件重开 —— 冷却从未生效，而所有单测都通过（它们只测了纯函数存在）。
// 这条测试锁住"已解决的单在冷却期内必须被压制"这个决策本身。
func TestFlapActionFor(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	r1 := now.Add(-1 * time.Minute)   // 冷却期内
	r20 := now.Add(-20 * time.Minute) // 已过冷却
	cases := []struct {
		name       string
		resolvedAt *time.Time
		want       FlapAction
	}{
		{"没解决过（新单路径，不该走到这）", nil, FlapReopen},
		{"刚解决 1 分钟 → 压制", &r1, FlapSuppress},
		{"解决 20 分钟 → 重开", &r20, FlapReopen},
	}
	for _, c := range cases {
		if got := FlapActionFor(c.resolvedAt, now); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
		}
	}
}
