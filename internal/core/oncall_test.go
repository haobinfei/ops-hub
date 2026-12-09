package core

import (
	"encoding/json"
	"testing"
	"time"
)

// at 解析 RFC3339，测试里手写时间用。
func at(t *testing.T, s string) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("测试用例时间写错了 %q: %v", s, err)
	}
	return tm
}

// OnDutyAt 是值班表的核心判定。时间窗是最容易写错、又最难在真库里复现的东西
// （要靠 SQL now()），所以边界全在纯函数层钉死。
func TestOnDutyAt(t *testing.T) {
	shifts := []OncallShift{
		{Role: "oncall", Person: "张三", StartsAt: at(t, "2026-12-09T09:00:00+08:00"), EndsAt: at(t, "2026-12-09T21:00:00+08:00")}, // 白班
		{Role: "oncall", Person: "李四", StartsAt: at(t, "2026-12-09T21:00:00+08:00"), EndsAt: at(t, "2026-12-10T09:00:00+08:00")}, // 夜班
	}

	cases := []struct {
		name string
		now  string
		want []string // 期望当班人
	}{
		{"白班中间", "2026-12-09T12:00:00+08:00", []string{"张三"}},
		{"刚好交接（21:00 归夜班）", "2026-12-09T21:00:00+08:00", []string{"李四"}},
		{"白班开始那一刻（含）", "2026-12-09T09:00:00+08:00", []string{"张三"}},
		{"白班结束前一刻", "2026-12-09T20:59:59+08:00", []string{"张三"}},
		{"夜班中间（跨零点）", "2026-12-10T02:00:00+08:00", []string{"李四"}},
		{"夜班结束那一刻（不含）", "2026-12-10T09:00:00+08:00", nil},
		{"两班都没覆盖", "2026-12-09T08:00:00+08:00", nil},
	}
	for _, c := range cases {
		got := OnDutyAt(shifts, at(t, c.now))
		var names []string
		for _, g := range got {
			names = append(names, g.Person)
		}
		if len(names) != len(c.want) {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, names)
			continue
		}
		for i := range names {
			if names[i] != c.want[i] {
				t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, names)
				break
			}
		}
	}
}

// 半开区间 [start, end) 的边界是这张表最该保证的性质：交接时刻绝不能
// 出现"两人都在班"或"两人都不在班"。
func TestOnDutyAtNoGapNoDouble(t *testing.T) {
	shifts := []OncallShift{
		{Role: "oncall", Person: "A", StartsAt: at(t, "2026-12-09T09:00:00+08:00"), EndsAt: at(t, "2026-12-09T21:00:00+08:00")},
		{Role: "oncall", Person: "B", StartsAt: at(t, "2026-12-09T21:00:00+08:00"), EndsAt: at(t, "2026-12-10T09:00:00+08:00")},
	}
	handover := at(t, "2026-12-09T21:00:00+08:00")
	got := OnDutyAt(shifts, handover)
	if len(got) != 1 {
		t.Fatalf("交接时刻应恰好 1 人在班，得到 %d 人：%v", len(got), got)
	}
	if got[0].Person != "B" {
		t.Errorf("交接时刻应归后一班 B，得到 %s", got[0].Person)
	}
}

// 双人值班（重叠）时两人都该返回，不能静默取一个。
func TestOnDutyAtOverlapReturnsAll(t *testing.T) {
	shifts := []OncallShift{
		{Role: "oncall", Person: "A", StartsAt: at(t, "2026-12-09T09:00:00+08:00"), EndsAt: at(t, "2026-12-09T21:00:00+08:00")},
		{Role: "oncall", Person: "B", StartsAt: at(t, "2026-12-09T14:00:00+08:00"), EndsAt: at(t, "2026-12-09T18:00:00+08:00")},
	}
	got := OnDutyAt(shifts, at(t, "2026-12-09T15:00:00+08:00"))
	if len(got) != 2 {
		t.Fatalf("重叠时段应返回 2 人（双人值班），得到 %d", len(got))
	}
}

// 脏数据（零值时间，库里是 NULL 或没写）不能让整个查询崩 ——
// 宁可当"没人排班"（有群兜底）。
func TestOnDutyAtSkipsBadRows(t *testing.T) {
	shifts := []OncallShift{
		{Role: "oncall", Person: "坏行"}, // StartsAt/EndsAt 零值
		{Role: "oncall", Person: "好行", StartsAt: at(t, "2026-12-09T09:00:00+08:00"), EndsAt: at(t, "2026-12-09T21:00:00+08:00")},
	}
	got := OnDutyAt(shifts, at(t, "2026-12-09T12:00:00+08:00"))
	if len(got) != 1 || got[0].Person != "好行" {
		t.Errorf("脏数据行应被跳过，保留好行；得到 %v", got)
	}
}

// 回归：从库里取出来的时间一定得被正确识别，否则整张值班表静默空转。
//
// 老实现用 SQL 的 to_char(..., 'OF') 取字符串再 time.Parse(RFC3339)。
// PostgreSQL 的 OF 在分钟为 0 时输出 "+08"（不是 "+08:00"），RFC3339 解析器
// 只认后者 → 所有行被跳过 → 值班表永远空、重叠提示永远不出现。
// 这里用一个"分钟为 0 的偏移"确认 time.Time 能扛住（pgx 直接解析 timestamptz，
// 不经过字符串格式，所以构造时间时怎么给偏移都不影响）。
func TestOnDutyAtZeroMinuteOffset(t *testing.T) {
	// 与 UTC 的偏移分钟为 0（+08:00 这种最常见），正是老实现会踩的形态
	loc := time.FixedZone("CST", 8*3600)
	shifts := []OncallShift{
		{Role: "oncall", Person: "张三",
			StartsAt: time.Date(2026, 12, 9, 9, 0, 0, 0, loc),
			EndsAt:   time.Date(2026, 12, 9, 21, 0, 0, 0, loc)},
	}
	got := OnDutyAt(shifts, time.Date(2026, 12, 9, 12, 0, 0, 0, loc))
	if len(got) != 1 || got[0].Person != "张三" {
		t.Fatalf("偏移分钟为 0 的时间应正常判定在班；得到 %v", got)
	}
}

// 回归：前端传的是 new Date().toISOString()（带毫秒 + Z），
// 必须能被解析成后端要的 time.Time，否则排班提交全 400。
func TestOncallShiftJSONRoundTrip(t *testing.T) {
	// 前端 toISOString() 的实际形态
	const iso = "2026-12-09T01:00:00.000Z" // = 北京时间 09:00
	var in OncallShift
	if err := json.Unmarshal([]byte(`{"role":"oncall","person":"张三","email":"z@x.com","starts_at":"`+iso+`","ends_at":"2026-12-09T13:00:00.000Z"}`), &in); err != nil {
		t.Fatalf("前端格式的时间应能解析，得到错误：%v", err)
	}
	if in.StartsAt.IsZero() {
		t.Fatal("解析后时间不该是零值")
	}
	want := time.Date(2026, 12, 9, 9, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if !in.StartsAt.Equal(want) {
		t.Errorf("UTC 01:00 应等于北京时间 09:00；得到 %v", in.StartsAt)
	}
	if msg := validateShift(in); msg != "" {
		t.Errorf("合法请求不该被拒，得到 %q", msg)
	}
}

func TestOncallOverlaps(t *testing.T) {
	existing := []OncallShift{
		{Role: "oncall", Person: "A", StartsAt: at(t, "2026-12-09T09:00:00+08:00"), EndsAt: at(t, "2026-12-09T21:00:00+08:00")},
	}
	mk := func(st, en string) OncallShift {
		return OncallShift{Role: "oncall", StartsAt: at(t, st), EndsAt: at(t, en)}
	}
	cases := []struct {
		name string
		in   OncallShift
		want bool
	}{
		{"完全重叠", mk("2026-12-09T10:00:00+08:00", "2026-12-09T11:00:00+08:00"), true},
		{"部分重叠（尾部）", mk("2026-12-09T20:00:00+08:00", "2026-12-09T22:00:00+08:00"), true},
		{"相邻不算重叠（21:00 接手）", mk("2026-12-09T21:00:00+08:00", "2026-12-10T09:00:00+08:00"), false},
		{"完全在之前", mk("2026-12-09T05:00:00+08:00", "2026-12-09T08:00:00+08:00"), false},
		{"不同角色不算重叠", OncallShift{Role: "dev", StartsAt: at(t, "2026-12-09T10:00:00+08:00"), EndsAt: at(t, "2026-12-09T11:00:00+08:00")}, false},
	}
	for _, c := range cases {
		if got := OncallOverlaps(c.in, existing); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
		}
	}
}

func TestValidateShift(t *testing.T) {
	base := OncallShift{
		Role: "oncall", Person: "张三", Email: "z@x.com",
		StartsAt: at(t, "2026-12-09T09:00:00+08:00"), EndsAt: at(t, "2026-12-09T21:00:00+08:00"),
	}
	if msg := validateShift(base); msg != "" {
		t.Errorf("合法班次不该报错，得到 %q", msg)
	}

	bad := []struct {
		name string
		mod  func(OncallShift) OncallShift
	}{
		{"没人名", func(s OncallShift) OncallShift { s.Person = "  "; return s }},
		{"角色非法", func(s OncallShift) OncallShift { s.Role = "boss"; return s }},
		{"没有任何联系方式", func(s OncallShift) OncallShift { s.Email = ""; return s }},
		{"结束早于开始", func(s OncallShift) OncallShift { s.EndsAt = at(t, "2026-12-09T08:00:00+08:00"); return s }},
		{"结束等于开始", func(s OncallShift) OncallShift { s.EndsAt = s.StartsAt; return s }},
		{"时间没填（零值）", func(s OncallShift) OncallShift { s.StartsAt = time.Time{}; return s }},
	}
	for _, c := range bad {
		if msg := validateShift(c.mod(base)); msg == "" {
			t.Errorf("%s: 应该报错但通过了", c.name)
		}
	}
}
