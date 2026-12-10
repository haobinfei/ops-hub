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

// ShouldNoteFlap 是"时间线不刷屏"（US-204）的判据所在。
//
// 为什么专门测：改造前每一次压制都写一条评论，一条抖动告警一晚上能刷几百条。
// 但"干脆不写"又会把噪音藏起来（US-203 已否掉）。所以这里钉住
// "只在状态变化时写"这条中间路线。
func TestShouldNoteFlap(t *testing.T) {
	cases := []struct {
		name      string
		prevCount int
		prev, now bool
		want      FlapNote
	}{
		{"第一次压制 → 必须写", 0, false, false, FlapNoteFirst},
		{"第一次压制且同时达标 → 先写第一次", 0, false, true, FlapNoteFirst},
		{"继续压制（未达标）→ 不写", 3, false, false, FlapNoteSilent},
		{"刚跨过抖动阈值 → 写", 3, false, true, FlapNoteFlapping},
		{"已经在抖动中 → 不写", 8, true, true, FlapNoteSilent},
		{"抖动标记被清掉后继续压（不该发生但要有确定行为）→ 不写", 8, true, false, FlapNoteSilent},
	}
	for _, c := range cases {
		if got := ShouldNoteFlap(c.prevCount, c.prev, c.now); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
		}
	}
}

// 一轮持续压制里，"写"的次数必须极少先于压制次数。
//
// 这条是抗退化的：如果哪天有人把 ShouldNoteFlap 改回"每次都写"，
// 下面的循环会直接暴露出来。
func TestFlapNotesAreRare(t *testing.T) {
	prevCount, prevFlapping := 0, false
	writes := 0
	// 模拟 100 次连续压制，其中第 3 次跨过抖动阈值（FlappingThreshold=3）
	for i := 1; i <= 100; i++ {
		nowFlapping := ShouldMarkFlapping(i)
		if ShouldNoteFlap(prevCount, prevFlapping, nowFlapping) != FlapNoteSilent {
			writes++
		}
		prevCount, prevFlapping = i, nowFlapping
	}
	if writes != 2 {
		t.Errorf("100 次压制只该写 2 条（第一次 + 刚达标），实际写了 %d 条 —— 时间线又被刷屏了", writes)
	}
}
