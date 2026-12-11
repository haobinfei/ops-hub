package core

// 值班轮换规则的纯函数测试（US-305 / #7 后半）。
//
// 这批断言的重点不是"能跑通"，而是把**排班算法最容易错、又最难看出来的地方**
// 钉死。轮换算法有一个很讨厌的性质：写错了几乎不会报错，只会把班排给错的人 ——
// 而"这周该张三、排成了李四"从页面上完全看不出来（两个人都是合法成员，
// 时间窗也都成立）。所以下面每一条都对应一种**真实的误改**。

import (
	"strings"
	"testing"
	"time"
)

// weekly 造一条按周轮换的规则：周一起点 + 4 个人（A/B/C/D）。
func weekly(t *testing.T) OncallRoster {
	t.Helper()
	return OncallRoster{
		ID: "r1", Role: "oncall", Name: "一线值班", UnitSeconds: 7 * 24 * 3600,
		AnchorAt:    at(t, "2026-12-07T09:00:00+08:00"), // 周一 09:00
		HorizonDays: 30, Enabled: true,
		Members: []RosterMember{
			{Idx: 0, Person: "A", Email: "a@x.com"},
			{Idx: 1, Person: "B", Email: "b@x.com"},
			{Idx: 2, Person: "C", Email: "c@x.com"},
			{Idx: 3, Person: "D", Email: "d@x.com"},
		},
	}
}

// 轮次下标：t 落在第几个槽位。负数方向必须是**向下取整**。
//
// 这是最容易写错的一处：Go 的整数除法向零截断，`-1.5 个单元` 会得到 -1，
// 而它其实属于第 -2 个槽位。差了 1 个槽位 = 排给错误的人。
func TestRosterSlotAt(t *testing.T) {
	anchor := at(t, "2026-12-07T09:00:00+08:00")
	week := 7 * 24 * 3600
	cases := []struct {
		name string
		t    string
		want int
	}{
		{"起点那一刻（第 0 槽的起点）", "2026-12-07T09:00:00+08:00", 0},
		{"第 0 槽中间", "2026-12-10T12:00:00+08:00", 0},
		{"第 0 槽结束前一刻", "2026-12-14T08:59:59+08:00", 0},
		{"交接那一刻进第 1 槽", "2026-12-14T09:00:00+08:00", 1},
		{"第 3 槽", "2026-12-28T09:00:00+08:00", 3},
		{"起点前一刻（应为 -1）", "2026-12-07T08:59:59+08:00", -1},
		{"起点前整一周（应为 -1）", "2026-11-30T09:00:00+08:00", -1},
		{"起点前一周零一刻（应为 -2）", "2026-11-30T08:59:59+08:00", -2},
		{"起点前很久（应为 -5）", "2026-11-02T09:00:00+08:00", -5},
	}
	for _, c := range cases {
		if got := RosterSlotAt(anchor, week, at(t, c.t)); got != c.want {
			t.Errorf("%s: 期望第 %d 个槽位，得到 %d", c.name, c.want, got)
		}
	}
}

// 成员取值：负数槽位也要能算出人（不能负下标 panic）。
func TestRosterMemberAt(t *testing.T) {
	members := []RosterMember{{Idx: 0, Person: "A"}, {Idx: 1, Person: "B"}, {Idx: 2, Person: "C"}}
	cases := []struct {
		k    int
		want string
	}{
		{0, "A"}, {1, "B"}, {2, "C"},
		{3, "A"}, {4, "B"}, // 回绕
		{-1, "C"}, {-2, "B"}, {-3, "A"}, {-4, "C"}, // 负数方向也要回绕，不是取第一个
	}
	for _, c := range cases {
		m, ok := RosterMemberAt(members, c.k)
		if !ok {
			t.Fatalf("k=%d 取不到成员", c.k)
		}
		if m.Person != c.want {
			t.Errorf("k=%d 期望 %s，得到 %s", c.k, c.want, m.Person)
		}
	}
	if _, ok := RosterMemberAt(nil, 0); ok {
		t.Error("成员为空时必须返回 ok=false —— 不能凭空猜一个人出来")
	}
}

// 成员顺序按 Idx 排，而不是按切片顺序。
//
// 库里 idx 可能有空洞（删过一个人），此时"切片第 i 个"与"轮换第 i 位"
// 就不是一回事了。直接索引切片会把顺序悄悄换掉，页面上看不出任何异常。
func TestRosterMemberAtUsesIdx(t *testing.T) {
	// 故意乱序 + 有空洞（没有 idx=1）
	members := []RosterMember{{Idx: 2, Person: "C"}, {Idx: 0, Person: "A"}, {Idx: 5, Person: "E"}}
	want := []string{"A", "C", "E", "A", "C"}
	for k, w := range want {
		m, _ := RosterMemberAt(members, k)
		if m.Person != w {
			t.Errorf("k=%d 期望 %s，得到 %s —— 成员必须按 idx 排，不能直接索引切片", k, w, m.Person)
		}
	}
}

// sortMembers 不能就地改调用方的切片。
func TestSortMembersDoesNotMutate(t *testing.T) {
	in := []RosterMember{{Idx: 1, Person: "B"}, {Idx: 0, Person: "A"}}
	_ = sortMembers(in)
	if in[0].Person != "B" {
		t.Error("sortMembers 改了调用方的切片 —— 同一个切片在不同调用点会呈现不同顺序")
	}
}

// PlanRoster：区间内该铺哪些班。
//
// 四种真实误改都在这里被挡住：
//   - 用"起点落在区间内"而不是"有交集" → 漏掉正在进行中的当前班
//   - 往 anchor 之前补班（负数槽位）→ 假装过去也按这个规则值过班
//   - 跳过日期不生效 → 那天照常排班
//   - 与到期时间的关系搞反（<= / <）→ 多铺或漏铺一班
func TestPlanRoster(t *testing.T) {
	r := weekly(t)
	// 从第 0 槽中间开始（12-10 12:00），铺 21 天到 12-31 12:00。
	from := at(t, "2026-12-10T12:00:00+08:00")
	to := from.Add(21 * 24 * time.Hour)
	slots, err := PlanRoster(r, from, to)
	if err != nil {
		t.Fatalf("铺班失败: %v", err)
	}
	// 判据是"与 [from,to) 有交集"，不是"起点落在区间内"。
	// 与这个区间相交的槽位依次是 12-07 / 12-14 / 12-21 / 12-28，共 4 班：
	// 12-07 那一班正在进行中（起点早于 from，但 end=12-14 > from）；
	// 12-28 那一班起点 12-28 09:00 < to 12-31 12:00，也算相交（它的 end 超出区间）。
	// 按"起点落在区间内"写的话只会得到 3 班，且此刻值班人凭空消失。
	if len(slots) != 4 {
		t.Fatalf("期望 4 个班次，得到 %d 个：%+v", len(slots), slots)
	}
	// 第一班就是**正在进行中的**那一班（起点 12-07 09:00，早于 from）——
	// 漏掉它会导致"规则生效了但此刻没人值班"。
	if !slots[0].StartsAt.Equal(at(t, "2026-12-07T09:00:00+08:00")) {
		t.Errorf("第一个班次的起点应是 12-07 09:00（区间起点所在的那一班），得到 %v", slots[0].StartsAt)
	}
	if slots[0].Member.Person != "A" {
		t.Errorf("第一班应是 A，得到 %s", slots[0].Member.Person)
	}
	// 最后一班必须是起点仍落在区间内的那一班（12-28），不能多铺到 01-04。
	if !slots[3].StartsAt.Equal(at(t, "2026-12-28T09:00:00+08:00")) {
		t.Errorf("最后一班的起点应是 12-28 09:00，得到 %v", slots[3].StartsAt)
	}
	// 顺序必须是升序，且人名按 A → B → C → D 轮。
	wantPeople := []string{"A", "B", "C", "D"}
	for i, s := range slots {
		if s.Member.Person != wantPeople[i] {
			t.Errorf("第 %d 班期望 %s，得到 %s", i, wantPeople[i], s.Member.Person)
		}
		if i > 0 && !s.StartsAt.After(slots[i-1].StartsAt) {
			t.Error("班次必须按时间升序（否则 INSERT 顺序不可预期）")
		}
	}
	// 半开区间：前班的 end 必须正好等于后班的 start（交接无缝隙、无重叠）
	for i := 1; i < len(slots); i++ {
		if !slots[i-1].EndsAt.Equal(slots[i].StartsAt) {
			t.Errorf("第 %d 班与第 %d 班之间有空隙或重叠", i-1, i)
		}
	}
}

// 不往 anchor 之前补班。
//
// 轮换有一个明确的时间原点。往前补班等于**假装过去也按这个规则值过班** ——
// 而那时规则还不存在，那些班次是对历史的编造。
func TestPlanRosterNeverBackfillsBeforeAnchor(t *testing.T) {
	r := weekly(t)
	from := at(t, "2026-11-01T00:00:00+08:00") // 远早于 anchor
	to := at(t, "2026-12-10T00:00:00+08:00")   // 但区间覆盖了 anchor 之后
	slots, err := PlanRoster(r, from, to)
	if err != nil {
		t.Fatalf("铺班失败: %v", err)
	}
	if len(slots) == 0 {
		t.Fatal("区间覆盖了 anchor 之后，应该有班次")
	}
	if slots[0].StartsAt.Before(r.AnchorAt) {
		t.Errorf("不该往轮换起点之前补班；得到起点 %v（anchor %v）", slots[0].StartsAt, r.AnchorAt)
	}
	if !slots[0].StartsAt.Equal(r.AnchorAt) {
		t.Errorf("第一个班次应正好是 anchor 那一刻，得到 %v", slots[0].StartsAt)
	}
}

// 区间完全在 anchor 之前 → 一个班都不铺（而不是补一堆过去）。
func TestPlanRosterAllBeforeAnchor(t *testing.T) {
	r := weekly(t)
	slots, err := PlanRoster(r, at(t, "2026-10-01T00:00:00+08:00"), at(t, "2026-11-01T00:00:00+08:00"))
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if len(slots) != 0 {
		t.Errorf("区间全在 anchor 之前时不该铺班，得到 %d 个", len(slots))
	}
}

// skip_dates：跳过的日期**不生成班次**。
//
// 注意判据是**槽位开始日**的本地日历日，不是"与这一天相交"。用相交口径时，
// 一个 7 天的槽位里当然每天都相交，跳过任意一天都会空掉整周。
func TestPlanRosterSkipsDates(t *testing.T) {
	r := weekly(t)
	// 第 1 个槽位从 2026-12-14（周一）开始，挑它
	r.SkipDates = []string{"2026-12-14"}
	from := at(t, "2026-12-07T09:00:00+08:00")
	to := from.Add(21 * 24 * time.Hour)
	slots, err := PlanRoster(r, from, to)
	if err != nil {
		t.Fatalf("铺班失败: %v", err)
	}
	for _, s := range slots {
		if s.StartsAt.Equal(at(t, "2026-12-14T09:00:00+08:00")) {
			t.Errorf("2026-12-14 被跳过了，不该生成班次；得到 %+v", s)
		}
	}
	// 但**不改变轮次下标**：12-21 那一班仍然是 C（第 2 槽），不是被顶上来的 B。
	// 若跳过时顺延，则"今天该谁"取决于历史上跳过过哪几天 —— 一条隐藏状态，
	// 事后没人能重算出来。
	var wk2 *PlannedSlot
	for i := range slots {
		if slots[i].StartsAt.Equal(at(t, "2026-12-21T09:00:00+08:00")) {
			wk2 = &slots[i]
		}
	}
	if wk2 == nil {
		t.Fatal("12-21 那一班应该还在")
	}
	if wk2.Idx != 2 || wk2.Member.Person != "C" {
		t.Errorf("跳过不改变轮次下标：12-21 应是第 2 槽的 C，得到 Idx=%d Person=%s",
			wk2.Idx, wk2.Member.Person)
	}
}

// 日期格式错的跳过日期必须**报错**，不能静默跳过。
//
// 静默跳过的话，那个日期永远匹配不上任何一天 → 那天照常排班，
// 而排班人以为已经跳过了。这正是本项最该避免的静默失效形态。
func TestPlanRosterRejectsBadSkipDates(t *testing.T) {
	r := weekly(t)
	for _, bad := range []string{"2026/12/14", "12-14", "2026-13-01", "明天", "2026-12-14T09:00:00"} {
		r.SkipDates = []string{bad}
		if _, err := PlanRoster(r, at(t, "2026-12-07T09:00:00+08:00"), at(t, "2026-12-21T09:00:00+08:00")); err == nil {
			t.Errorf("跳过日期 %q 格式不对，必须报错（静默跳过会让那天照常排班而排班人以为跳过了）", bad)
		}
	}
}

// 单成员：所有人都轮到他，等价于"固定一个人值班"。
func TestPlanRosterSingleMember(t *testing.T) {
	r := weekly(t)
	r.Members = []RosterMember{{Idx: 0, Person: "独苗", Email: "x@x.com"}}
	slots, err := PlanRoster(r, at(t, "2026-12-07T09:00:00+08:00"), at(t, "2026-12-28T09:00:00+08:00"))
	if err != nil {
		t.Fatalf("铺班失败: %v", err)
	}
	if len(slots) != 3 {
		t.Fatalf("每周一班、铺 3 周应得 3 班，得到 %d", len(slots))
	}
	for _, s := range slots {
		if s.Member.Person != "独苗" {
			t.Errorf("只有一个成员时每班都应是他，得到 %s", s.Member.Person)
		}
	}
}

// to <= from → 空结果，且不报错（"现在铺到今天"是合法的空操作）。
func TestPlanRosterEmptyRange(t *testing.T) {
	r := weekly(t)
	same := at(t, "2026-12-10T12:00:00+08:00")
	slots, err := PlanRoster(r, same, same)
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if len(slots) != 0 {
		t.Errorf("空区间不该铺出班次，得到 %d", len(slots))
	}
	// 反序同理
	slots, err = PlanRoster(r, at(t, "2026-12-20T00:00:00+08:00"), at(t, "2026-12-10T00:00:00+08:00"))
	if err != nil || len(slots) != 0 {
		t.Errorf("反序区间应是空结果（err=%v，slots=%d）", err, len(slots))
	}
}

// 缺成员 / 缺间隔 / 缺 anchor 都要报错，不能铺出错误的班。
func TestPlanRosterRejectsIncompleteRoster(t *testing.T) {
	base := weekly(t)
	bad := []struct {
		name string
		mod  func(OncallRoster) OncallRoster
	}{
		{"没有成员", func(r OncallRoster) OncallRoster { r.Members = nil; return r }},
		{"间隔为 0", func(r OncallRoster) OncallRoster { r.UnitSeconds = 0; return r }},
		{"间隔为负", func(r OncallRoster) OncallRoster { r.UnitSeconds = -1; return r }},
		{"起点零值", func(r OncallRoster) OncallRoster { r.AnchorAt = time.Time{}; return r }},
	}
	from := at(t, "2026-12-07T09:00:00+08:00")
	to := from.Add(24 * time.Hour)
	for _, c := range bad {
		if _, err := PlanRoster(c.mod(base), from, to); err == nil {
			t.Errorf("%s: 必须报错（铺不出正确的班就该拒绝，而不是静默给出一个错的）", c.name)
		}
	}
}

// 当前班与下一班。
//
// "下一班"必须是**第一个尚未开始的**槽位，不能是"当前槽位"——否则页面上会
// 显示"下一班 张三"，而他此刻就在班。
func TestRosterNowAndNext(t *testing.T) {
	r := weekly(t)
	// 第 0 槽中间
	now := at(t, "2026-12-10T12:00:00+08:00")

	cur, ok := RosterNow(r, now)
	if !ok {
		t.Fatal("应能算出当前在班的人")
	}
	if cur.Person != "A" || cur.Idx != 0 {
		t.Errorf("当前应是第 0 槽的 A，得到 Idx=%d Person=%s", cur.Idx, cur.Person)
	}
	if cur.Skipped {
		t.Error("没配跳过日期时 Skipped 应为 false")
	}
	if len(cur.Channels) != 1 || cur.Channels[0] != "邮箱" {
		t.Errorf("渠道应来自该成员的联系方式，得到 %v", cur.Channels)
	}

	next, ok := RosterNext(r, now)
	if !ok {
		t.Fatal("应能算出下一班")
	}
	if next.Person != "B" || next.Idx != 1 {
		t.Errorf("下一班应是第 1 槽的 B，得到 Idx=%d Person=%s", next.Idx, next.Person)
	}
	if !next.StartsAt.Equal(at(t, "2026-12-14T09:00:00+08:00")) {
		t.Errorf("下一班的起点应是 12-14 09:00，得到 %v", next.StartsAt)
	}
}

// 交接时刻：那一刻**当前班**必须已经是下一班的人（半开区间）。
func TestRosterNowAtHandover(t *testing.T) {
	r := weekly(t)
	cur, ok := RosterNow(r, at(t, "2026-12-14T09:00:00+08:00"))
	if !ok {
		t.Fatal("依然应能算出在班的人")
	}
	if cur.Person != "B" {
		t.Errorf("交接时刻应归下一班 B，得到 %s", cur.Person)
	}
}

// 当前槽位被跳过时，当前班要**显示但标明 Skipped**（不是整个消失）。
//
// 消失的话，规则表里明明写着"现在该轮到 A"，页面上却是空的 ——
// 看的人只会以为规则没生效。
func TestRosterNowMarksSkipped(t *testing.T) {
	r := weekly(t)
	r.SkipDates = []string{"2026-12-07"}
	cur, ok := RosterNow(r, at(t, "2026-12-10T12:00:00+08:00"))
	if !ok {
		t.Fatal("被跳过的槽位也要能算出来（要显示，只是标明不排班）")
	}
	if !cur.Skipped {
		t.Error("2026-12-07 起的这一槽被跳过了，Skipped 必须为 true")
	}
	if cur.Person != "A" {
		t.Errorf("人还是算出来的那个（A），得到 %s", cur.Person)
	}
}

// "下一班"要跳过被跳过的槽位 —— 否则页面上会说"下一班是 A"，
// 而 A 那一班根本不会生成。
func TestRosterNextSkipsSkippedSlots(t *testing.T) {
	r := weekly(t)
	// 把 A（第 0 槽起点 12-07）与 B（第 1 槽起点 12-14）都跳掉
	r.SkipDates = []string{"2026-12-07", "2026-12-14"}
	next, ok := RosterNext(r, at(t, "2026-12-10T12:00:00+08:00"))
	if !ok {
		t.Fatal("应能算出下一班")
	}
	if next.Person != "C" {
		t.Errorf("A 与 B 的槽位都被跳过了，下一班应是 C，得到 %s", next.Person)
	}
}

// 连续跳过很多槽位时不能死循环（rosterLookaheadLimit 兜底）。
func TestRosterNextAllSkipped(t *testing.T) {
	r := weekly(t)
	// 跳过起点起的所有日期：几乎全部槽位都被跳（只留 12-30 之后的极少数）
	r.SkipDates = []string{
		"2026-12-07", "2026-12-14", "2026-12-21", "2026-12-28",
		"2027-01-04", "2027-01-11",
	}
	// 当前落在 12-07 那一槽，往后只有 2026-12-07+k*7 的槽位；
	// 上面跳掉 6 个后，下一个是 2027-01-18（第 6 槽）—— 依然应能找到。
	next, ok := RosterNext(r, at(t, "2026-12-10T12:00:00+08:00"))
	if !ok {
		t.Fatal("跳过若干槽位后仍应能找到下一班")
	}
	if !strings.HasPrefix(next.StartsAt.In(oncallZone).Format("2006-01-02"), "2027-01-18") {
		t.Errorf("应找到 2027-01-18 那一班，得到 %v", next.StartsAt)
	}
}

// 没有成员（脏数据）时 RosterNow / RosterNext 返回 false，不能 panic。
func TestRosterNowWithoutMembers(t *testing.T) {
	r := weekly(t)
	r.Members = nil
	if _, ok := RosterNow(r, at(t, "2026-12-10T12:00:00+08:00")); ok {
		t.Error("没有成员时应返回 ok=false（有群兜底，不要猜一个人出来）")
	}
	if _, ok := RosterNext(r, at(t, "2026-12-10T12:00:00+08:00")); ok {
		t.Error("没有成员时 RosterNext 应返回 ok=false")
	}
}

// 铺班区间：起点不早于 anchor，终点 = 起点 + horizon。
func TestRosterFetchRange(t *testing.T) {
	r := weekly(t)
	now := at(t, "2026-12-10T12:00:00+08:00")
	from, to := RosterFetchRange(r, now)
	if !from.Equal(now) {
		t.Errorf("now 晚于 anchor 时，铺班起点应是 now，得到 %v", from)
	}
	if got := to.Sub(from); got != 30*24*time.Hour {
		t.Errorf("终点应是起点 + %d 天，得到 %v", r.HorizonDays, got)
	}

	// now 早于 anchor：起点抬到 anchor（不往前补班）
	r2 := weekly(t)
	from2, _ := RosterFetchRange(r2, at(t, "2026-11-01T00:00:00+08:00"))
	if !from2.Equal(r2.AnchorAt) {
		t.Errorf("now 早于 anchor 时起点应抬到 anchor，得到 %v", from2)
	}

	// horizon 缺失（0）时退到 30 天，而不是"铺 0 天"（那等于铺不出任何班，
	// 而规则看起来配好了）。
	r3 := weekly(t)
	r3.HorizonDays = 0
	f3, t3 := RosterFetchRange(r3, now)
	_ = f3
	if got := t3.Sub(from); got != 30*24*time.Hour {
		t.Errorf("horizon_days 为 0 时应退到 30 天，得到 %v", got)
	}
}

// ValidateRoster：每一种坏值都必须被拒。
func TestValidateRoster(t *testing.T) {
	if msg := ValidateRoster(weekly(t)); msg != "" {
		t.Fatalf("合法规则不该报错，得到 %q", msg)
	}
	bad := []struct {
		name string
		mod  func(OncallRoster) OncallRoster
	}{
		{"规则名为空", func(r OncallRoster) OncallRoster { r.Name = "  "; return r }},
		{"角色非法", func(r OncallRoster) OncallRoster { r.Role = "boss"; return r }},
		{"间隔为 0", func(r OncallRoster) OncallRoster { r.UnitSeconds = 0; return r }},
		{"间隔为负", func(r OncallRoster) OncallRoster { r.UnitSeconds = -60; return r }},
		{"间隔填成毫秒（超过 1 年）", func(r OncallRoster) OncallRoster { r.UnitSeconds = 604800000; return r }},
		{"起点零值", func(r OncallRoster) OncallRoster { r.AnchorAt = time.Time{}; return r }},
		{"铺班天数为 0", func(r OncallRoster) OncallRoster { r.HorizonDays = 0; return r }},
		{"铺班天数过大", func(r OncallRoster) OncallRoster { r.HorizonDays = 9999; return r }},
		{"没有成员", func(r OncallRoster) OncallRoster { r.Members = nil; return r }},
		{"成员名字为空", func(r OncallRoster) OncallRoster { r.Members[1].Person = " "; return r }},
		{"成员顺序重复", func(r OncallRoster) OncallRoster { r.Members[1].Idx = 0; return r }},
		{"成员顺序为负", func(r OncallRoster) OncallRoster { r.Members[1].Idx = -1; return r }},
		{"同一个人出现两次", func(r OncallRoster) OncallRoster { r.Members[1].Person = "A"; return r }},
		{"成员没有任何联系方式", func(r OncallRoster) OncallRoster {
			r.Members[1].Email, r.Members[1].IMWebhook, r.Members[1].Phone = "", "", ""
			return r
		}},
		{"跳过日期格式错", func(r OncallRoster) OncallRoster { r.SkipDates = []string{"12/14"}; return r }},
	}
	for _, c := range bad {
		if msg := ValidateRoster(c.mod(weekly(t))); msg == "" {
			t.Errorf("%s: 应该报错但通过了", c.name)
		}
	}
}

// 成员渠道的人话标签（页面"渠道"一列）。
func TestRosterMemberChannels(t *testing.T) {
	m := RosterMember{Person: "A", IMWebhook: "https://x", Email: "a@x.com", Phone: "123"}
	got := m.Channels()
	if len(got) != 3 {
		t.Fatalf("三种渠道都配了应返回 3 项，得到 %v", got)
	}
	if got[0] != "IM" || got[1] != "邮箱" || got[2] != "电话" {
		t.Errorf("渠道顺序应固定（IM/邮箱/电话），得到 %v", got)
	}
	if len((RosterMember{Person: "B"}).Channels()) != 0 {
		t.Error("没配渠道时应返回空（调用方据此显示「渠道未填」）")
	}
}

// 日历日用的必须是**固定 +08:00**，不是 time.Local。
//
// 用 time.Local 的话，同一个规则在开发者机器上跳过 12-25、在 TZ=UTC 的容器里
// 跳过 12-24 —— 而两边都不会报错。
func TestSkipDatesUseFixedZone(t *testing.T) {
	if oncallZone.String() != "CST" {
		t.Fatalf("日历日判定的时区应是固定 CST，得到 %s", oncallZone)
	}
	_, off := time.Now().In(oncallZone).Zone()
	if off != 8*3600 {
		t.Errorf("CST 偏移应是 +08:00（%d 秒），得到 %d", 8*3600, off)
	}
	// 跨零点：UTC 的 12-24 16:00 = 北京时间 12-25 00:00，跳过日必须是 25 号
	utcMidnight := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
	if got := utcMidnight.In(oncallZone).Format("2006-01-02"); got != "2026-12-25" {
		t.Errorf("UTC 12-24 16:00 在北京应是 12-25，得到 %s", got)
	}
}

// 跳过日期必须按**固定 +08 时区**判，而不是按锚点自带的时区。
//
// 上面那条只断言了常量本身，抓不住"常量定义了但判据没用它"—— 注入验证证实：
// 把 `start.In(oncallZone).Format(...)` 改成 `start.Format(...)`（用锚点自带的
// 时区），上面那条**照样绿**（它压根不碰 slotSkipped）。
//
// 这条测试把真实场景摆出来：**锚点常常是 UTC** —— pgx 扫 timestamptz 默认
// 返回 UTC 的 time.Time，与开发机上手工造一个 +08 的 time.Time 完全不同。
// 而本机（或开发者机器）的 time.Local 恰好就是 +08:00，所以"改成 time.Local"
// 在本机也测不出来 —— 只有锚点自带 UTC 时才暴露。
//
// 具体构造：锚点 2026-12-13 16:00 UTC = 北京 2026-12-14 00:00。
// 槽位 0 的起点就是这个时刻：UTC 日历日是 12-13、北京日历日是 12-14。
// 跳过日写 "2026-12-14"（排班人写的是北京日历日）→ 必须跳过这一槽。
func TestSkipDatesJudgeByFixedZoneNotAnchorZone(t *testing.T) {
	r := weekly(t)
	r.AnchorAt = time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC) // = 北京 12-14 00:00
	r.SkipDates = []string{"2026-12-14"}                        // 北京日历日

	// 槽位 0 的开头就是锚点本身。
	start, _ := RosterSlotRange(r.AnchorAt, r.UnitSeconds, 0)
	if got := start.In(oncallZone).Format("2006-01-02"); got != "2026-12-14" {
		t.Fatalf("前提不成立：锚点的北京日历日应是 12-14，得到 %s", got)
	}
	// 直接问判据函数：用锚点自带时区（UTC）的话这天会匹配不上 → 照常排班，
	// 而排班人以为已经跳过了（静默失效）。
	skips, err := skipSet(r.SkipDates)
	if err != nil {
		t.Fatalf("skipSet 失败: %v", err)
	}
	if !slotSkipped(skips, r.AnchorAt, r.UnitSeconds, 0) {
		t.Error("锚点自带 UTC 时，跳过日必须按固定 +08 的日历日判：" +
			"这一槽在北京是 12-14、跳过日也是 12-14，应当被跳过。\n" +
			"按锚点自带时区（UTC）判的话它算成 12-13 → 匹配不上 → **那天照常排班**，" +
			"而排班人以为跳过了（静默失效，且本机时区恰好是 +08 时完全测不出来）")
	}
	// 铺班同样不能生成这一槽（不是"生成了再删"）。
	slots, err := PlanRoster(r, r.AnchorAt, r.AnchorAt.Add(time.Duration(r.UnitSeconds)*time.Second))
	if err != nil {
		t.Fatalf("铺班失败: %v", err)
	}
	if len(slots) != 0 {
		t.Errorf("被跳过的槽位不该生成班次，得到 %d 个：%+v", len(slots), slots)
	}
}
