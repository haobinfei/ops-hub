package core

// 值班轮换规则（PRD 02 · E3 / US-305，实施计划 #7 后半）。
//
// 0044 建了 core_oncall_shifts（"谁在哪段时间值班"），但**只存班次、不存规则**，
// 所以只能一班班手排或脚本灌。本文件补上"轮换规则"：写一条规则，平台按固定
// 间隔把班次铺出来。
//
// 判据只有三个数：**轮换起点 anchor_at、每人值班时长 unit_seconds、槽位下标 k**。
// 第 k 个槽位 = [anchor + k×间隔, anchor + (k+1)×间隔)，值第 (k mod 成员数) 个人。
// 之所以刻意收得这么窄：真实排班里"今天该谁"必须**事后能重算**。任何把
// 历史状态（比如"跳过时让下一个人顶上"）混进判据的写法，都会让"为什么那天
// 排的是他"变成一个需要回放全部历史才能回答的问题 —— 而回放的前提正是
// 那些历史还在。
//
// 判定全部是纯函数（时间窗是最容易写错、又最难在真库里复现的东西：要靠 SQL
// now()）。SQL 只负责把候选行捞出来。

import (
	"fmt"
	"strings"
	"time"
)

// oncallZone 是"日历日"的判定时区。
//
// 为什么固定 +08:00 而不是 time.Local：跳过日期是人按**本地日历**写的
// （"12 月 25 日不排班"），而服务器容器的 TZ 可能是 UTC。用 time.Local 的话，
// 同一个规则在开发者机器上跳过 12-25、在容器里跳过 12-24 —— 而两边都不会报错。
// 与 rca 包、overview_api.go 的 'Asia/Shanghai' 同一口径（中国域名无夏令时，
// 固定偏移不会漂）。
var oncallZone = time.FixedZone("CST", 8*3600)

// RosterMember 是轮换里的一个人。
//
// Idx 就是轮换顺序（0 号值第 0 轮）。渠道按发送侧的口径拆成三列 ——
// 不是人人三种渠道都配齐，缺哪个渠道就跳过哪个（发送侧已有此行为）。
type RosterMember struct {
	Idx       int    `json:"idx"`
	Person    string `json:"person"`
	Email     string `json:"email,omitempty"`
	IMWebhook string `json:"im_webhook,omitempty"`
	Phone     string `json:"phone,omitempty"`
}

// Channels 这一班能通过哪些方式叫到人（页面上的"渠道"一列）。
func (m RosterMember) Channels() []string {
	out := make([]string, 0, 3)
	if m.IMWebhook != "" {
		out = append(out, "IM")
	}
	if m.Email != "" {
		out = append(out, "邮箱")
	}
	if m.Phone != "" {
		out = append(out, "电话")
	}
	return out
}

// OncallRoster 是一条轮换规则（含成员与派生出的当前/下一班）。
type OncallRoster struct {
	ID          string         `json:"id"`
	Role        string         `json:"role"`
	Name        string         `json:"name"`
	UnitSeconds int            `json:"unit_seconds"`
	AnchorAt    time.Time      `json:"anchor_at"`
	SkipDates   []string       `json:"skip_dates"`
	HorizonDays int            `json:"horizon_days"`
	Enabled     bool           `json:"enabled"`
	Note        string         `json:"note,omitempty"`
	CreatedBy   string         `json:"created_by,omitempty"`
	Members     []RosterMember `json:"members"`

	// SlotCount 已铺的班次数（页面要能看出"规则生效了、班次确实铺出来了"）。
	SlotCount int `json:"slot_count"`

	// Current / Next 由服务端按当前时刻算好下发。
	//
	// 为什么不给前端自己算：前端算要用浏览器时钟与本地时区，而后端算用的是
	// 服务端时钟 + 库里的 timestamptz。两者不一致的表现是"页面上说现在是张三，
	// 通知却发给了李四"—— 而这类不一致没有任何报错，只能靠对时发现。
	Current *RosterSlotView `json:"current,omitempty"`
	Next    *RosterSlotView `json:"next,omitempty"`
}

// RosterSlotView 是一个槽位上"谁在值班"，给页面显示。
type RosterSlotView struct {
	Person   string    `json:"person"`
	Idx      int       `json:"idx"`
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
	// Skipped 这一天被 skip_dates 跳过了 —— 会**显示但标明不排班**。
	//
	// 为什么不是"跳过就整个不显示"：规则表里明明写着"现在该轮到张三"，
	// 页面上却是空的，看的人只会以为规则没生效。标出来才是"规则算出来是他，
	// 但这天被跳过了"这两件事都在。
	Skipped  bool     `json:"skipped,omitempty"`
	Channels []string `json:"channels,omitempty"`
}

// RosterSlotAt 返回 t 落在第几个槽位（可为负：t 在轮换起点之前）。
//
// 负数**不夹到 0**：夹了的话"起点之前"与"第 0 轮"会混成同一个答案，
// 于是从起点前一周开始铺班会铺出错误的人（而页面上看起来完全正常）。
func RosterSlotAt(anchor time.Time, unitSeconds int, t time.Time) int {
	if unitSeconds <= 0 {
		return 0
	}
	unit := time.Duration(unitSeconds) * time.Second
	d := t.Sub(anchor)
	n := int(d / unit)
	// 负数方向：Go 的整数除法向零截断（-1.5 单元 → -1），而"落在哪个槽位"
	// 要的是向下取整（-1.5 单元属于第 -2 个槽位）。
	if d < 0 && time.Duration(n)*unit != d {
		n--
	}
	return n
}

// RosterSlotRange 返回第 k 个槽位的时间窗 [start, end)。恒为半开区间，
// 与 0044 的班次口径一致：交接那一刻恰好由下一班接手。
func RosterSlotRange(anchor time.Time, unitSeconds, k int) (time.Time, time.Time) {
	unit := time.Duration(unitSeconds) * time.Second
	start := anchor.Add(time.Duration(k) * unit)
	return start, start.Add(unit)
}

// RosterMemberAt 取第 k 个槽位该谁。成员为空返回 false（不猜一个人出来）。
//
// 取模对负数也成立（Go 的 % 保留被除数的符号，所以要自己纠正），
// 这样"起点之前的槽位"也能算出一个人名 —— 而不是得到负下标 panic。
func RosterMemberAt(members []RosterMember, k int) (RosterMember, bool) {
	if len(members) == 0 {
		return RosterMember{}, false
	}
	n := len(members)
	i := ((k % n) + n) % n
	// 成员按 Idx 排序后取第 i 个：库里 idx 可能有空洞（删过一个人），
	// 直接 members[i] 会把"顺序"和"下标"这两件事悄悄换掉。
	sorted := sortMembers(members)
	return sorted[i], true
}

// sortMembers 按 Idx 升序返回副本（不改调用方的切片 —— 就地排序会让
// 同一个切片在不同调用点呈现不同顺序，是典型的隐蔽耦合）。
func sortMembers(members []RosterMember) []RosterMember {
	out := make([]RosterMember, len(members))
	copy(out, members)
	for i := 1; i < len(out); i++ { // 成员数是个位数，插入排序足够且稳定
		for j := i; j > 0 && out[j].Idx < out[j-1].Idx; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// skipSet 把 skip_dates 变成查找集合。格式非法的日期**直接报错**而不是跳过：
// 跳过的话那个日期永远匹配不上任何一天，于是那天照常排班，而排班人以为
// 已经跳过了（静默失效，正是本文件最该避免的形态）。
func skipSet(dates []string) (map[string]bool, error) {
	out := make(map[string]bool, len(dates))
	for _, d := range dates {
		s := strings.TrimSpace(d)
		if s == "" {
			continue
		}
		if _, err := time.Parse("2006-01-02", s); err != nil {
			return nil, fmt.Errorf("跳过日期 %q 格式不对（要 YYYY-MM-DD）", d)
		}
		out[s] = true
	}
	return out, nil
}

// slotSkipped 判断第 k 个槽位是否落在跳过日期上。
//
// 判据是**槽位开始日的本地日历日**（不是"区间与这一天相交"）：一个 7 天的
// 槽位里当然每天都"相交"，那种口径下跳过任意一天都会空掉整周，而排班人
// 想说的通常只是"这一周别排"。用开始日口径时，跳周末就写那一周的起始日，
// 语义唯一且可复算。
func slotSkipped(skips map[string]bool, anchor time.Time, unitSeconds, k int) bool {
	if len(skips) == 0 {
		return false
	}
	start, _ := RosterSlotRange(anchor, unitSeconds, k)
	return skips[start.In(oncallZone).Format("2006-01-02")]
}

// RosterNow 返回此刻所在的槽位（含是否被跳过）。规则未启用或没有成员时 ok=false。
//
// 被跳过的槽位**也返回**（Skipped=true）：页面要能说清"算出来是他、
// 但今天跳过了"，而不是留白让人以为规则没生效。
func RosterNow(r OncallRoster, now time.Time) (RosterSlotView, bool) {
	if len(r.Members) == 0 || r.UnitSeconds <= 0 || r.AnchorAt.IsZero() {
		return RosterSlotView{}, false
	}
	k := RosterSlotAt(r.AnchorAt, r.UnitSeconds, now)
	m, ok := RosterMemberAt(r.Members, k)
	if !ok {
		return RosterSlotView{}, false
	}
	start, end := RosterSlotRange(r.AnchorAt, r.UnitSeconds, k)
	skips, err := skipSet(r.SkipDates)
	if err != nil {
		// 格式错的日期已经在保存时被拒（ValidateRoster）；这里是历史脏数据，
		// 按"不跳过"算，而不是让整块显示不出来。
		skips = nil
	}
	return RosterSlotView{
		Person: m.Person, Idx: k, StartsAt: start, EndsAt: end,
		Skipped: slotSkipped(skips, r.AnchorAt, r.UnitSeconds, k), Channels: m.Channels(),
	}, true
}

// rosterLookaheadLimit 找"下一班"时最多往后看多少个槽位。
//
// 必须有上限：skip_dates 可以把一整段时间全跳过，没有上限的话这里就是个
// 死循环。按月轮换时 500 个槽位 ≈ 41 年，足够表达"跳过很多天"，又不会卡住。
const rosterLookaheadLimit = 500

// planSlotLimit 一次铺班最多生成多少个班次（防调用方把时间区间算错）。
//
// 按 8 小时一班、366 天上限算，最多 1098 个 —— 给到 4000 是留余量，
// 同时保证"传成毫秒"这类错误能被明确拒绝而不是默默吃掉内存。
const planSlotLimit = 4000

// RosterNext 返回此刻之后**第一个不被跳过**的槽位。
//
// 从"此刻所在槽位的下一个"开始找（而不是从 k 本身）：k 正在进行中，
// 把还没结束的当前槽位当"下一班"是错的 —— 页面上会显示"下一班 张三"，
// 而他现在就在班。
func RosterNext(r OncallRoster, now time.Time) (RosterSlotView, bool) {
	if len(r.Members) == 0 || r.UnitSeconds <= 0 || r.AnchorAt.IsZero() {
		return RosterSlotView{}, false
	}
	skips, err := skipSet(r.SkipDates)
	if err != nil {
		skips = nil
	}
	base := RosterSlotAt(r.AnchorAt, r.UnitSeconds, now)
	for k := base + 1; k <= base+rosterLookaheadLimit; k++ {
		if slotSkipped(skips, r.AnchorAt, r.UnitSeconds, k) {
			continue
		}
		m, ok := RosterMemberAt(r.Members, k)
		if !ok {
			return RosterSlotView{}, false
		}
		start, end := RosterSlotRange(r.AnchorAt, r.UnitSeconds, k)
		return RosterSlotView{
			Person: m.Person, Idx: k, StartsAt: start, EndsAt: end, Channels: m.Channels(),
		}, true
	}
	return RosterSlotView{}, false
}

// PlannedSlot 是铺班时要写库的一条班次（还没落库，所以没有 id）。
type PlannedSlot struct {
	Idx      int
	StartsAt time.Time
	EndsAt   time.Time
	Member   RosterMember
}

// PlanRoster 算出 [from, to) 范围内该铺的班次。
//
// 三条口径：
//   - 与 [from,to) **有交集**的槽位才算（不是"起点落在区间内"）：铺班时
//     from 通常是"现在"，而现在多半落在某个槽位中间，用起点口径会把正在
//     进行中的这一班漏掉，于是"规则生效了但此刻没人值班"。
//   - 起点早于 anchor 的槽位**不铺**（负数下标）：轮换有一套明确的时间原点，
//     往前补班等于假装过去也有人按这个规则值班 —— 而那时规则还不存在。
//   - 被跳过的槽位**不生成班次**（不是"生成了再删"：先写后删会在两步之间
//     留下一个真实生效的班次，通知已经发出去就收不回来了）。
//
// 返回的顺序按时间升序（INSERT 顺序可预期，日志好读）。
func PlanRoster(r OncallRoster, from, to time.Time) ([]PlannedSlot, error) {
	if r.UnitSeconds <= 0 {
		return nil, fmt.Errorf("轮换间隔必须大于 0")
	}
	if r.AnchorAt.IsZero() {
		return nil, fmt.Errorf("轮换起点不能为空")
	}
	if len(r.Members) == 0 {
		return nil, fmt.Errorf("轮换成员不能为空（没有成员就没有人可轮）")
	}
	if !to.After(from) {
		return nil, nil
	}
	skips, err := skipSet(r.SkipDates)
	if err != nil {
		return nil, err
	}

	// 从哪个槽位开始扫：range 起点所属的槽位（与上面"有交集才算"一致），
	// 但不早于第 0 个槽位（不往 anchor 之前补班）。
	k := RosterSlotAt(r.AnchorAt, r.UnitSeconds, from)
	if k < 0 {
		k = 0
	}

	out := []PlannedSlot{}
	for {
		start, end := RosterSlotRange(r.AnchorAt, r.UnitSeconds, k)
		if !start.Before(to) {
			break
		}
		// 有交集：start < to 且 end > from。end 一定 > start，
		// 而循环条件已保证 start < to；这里只需再挡"整段都在 from 之前"。
		if end.After(from) && !slotSkipped(skips, r.AnchorAt, r.UnitSeconds, k) {
			m, ok := RosterMemberAt(r.Members, k)
			if !ok {
				return nil, fmt.Errorf("第 %d 个槽位取不到成员（成员清单为空）", k)
			}
			out = append(out, PlannedSlot{Idx: k, StartsAt: start, EndsAt: end, Member: m})
		}
		k++
		if len(out) > planSlotLimit {
			// 兜底：调用方把 to 算错（比如传成了毫秒）时，不至于在循环里
			// 默默吃掉几百 MB 内存再 OOM。正常调用（now → now+horizon，
			// horizon ≤ 366 天）永远走不到这里。
			return nil, fmt.Errorf("铺班范围过大（超过 %d 个班次），请检查时间区间与轮换间隔", planSlotLimit)
		}
	}
	return out, nil
}

// ValidateRoster 校验一条规则。返回空串表示通过。
//
// 逐条都是"不拦就会静默失效"的形态：间隔为 0 → 槽位区间长度 0、永远查不到
// 在班的人；成员为空 → 铺不出任何班次而规则看起来配好了；成员没渠道 →
// 铺出来的班次叫不到人（与 validateShift 同一条纪律）。
func ValidateRoster(r OncallRoster) string {
	if strings.TrimSpace(r.Name) == "" {
		return "规则名不能为空（同角色可能有多条，名字是唯一的辨认方式）"
	}
	if r.Role != "oncall" && r.Role != "dev" {
		return "角色只能是 oncall / dev"
	}
	if r.UnitSeconds <= 0 {
		return "轮换间隔必须大于 0 秒（否则每班的起止时间相同，永远查不到在班的人）"
	}
	// 上限是防手滑：把"7 天"填成 604800000（毫秒）会得到一个 19 年的班次 ——
	// 那一班永远轮不到下一个人，而页面上只是一个很大的数字，不像错误。
	if r.UnitSeconds > 366*24*3600 {
		return "轮换间隔不能超过 1 年（最常见的错因是把毫秒填了进来）"
	}
	if r.AnchorAt.IsZero() {
		return "轮换起点不能为空（它同时决定交接时刻）"
	}
	if r.HorizonDays <= 0 {
		return "每次铺班的天数必须大于 0"
	}
	if r.HorizonDays > 366 {
		return "每次铺班的天数不能超过 366 天"
	}
	if len(r.Members) == 0 {
		return "至少要有 1 个轮换成员（没有成员就轮不起来，而规则看起来是配好的）"
	}
	if len(r.Members) > 64 {
		return "轮换成员不能超过 64 人（再多请拆成多条规则）"
	}
	seen := map[int]bool{}
	names := map[string]bool{}
	for _, m := range r.Members {
		if m.Idx < 0 {
			return "成员顺序不能为负"
		}
		if seen[m.Idx] {
			// 重复序号会让"第 N 轮是谁"有两个答案，而页面只显示其中一个。
			return fmt.Sprintf("成员顺序 %d 重复了（每个人在轮换里的位置必须唯一）", m.Idx)
		}
		seen[m.Idx] = true
		name := strings.TrimSpace(m.Person)
		if name == "" {
			return "轮换成员的名字不能为空"
		}
		if names[name] {
			return fmt.Sprintf("成员 %s 出现了两次（同一个人在一轮里只能有一个位置）", name)
		}
		names[name] = true
		if strings.TrimSpace(m.Email) == "" && strings.TrimSpace(m.IMWebhook) == "" &&
			strings.TrimSpace(m.Phone) == "" {
			return fmt.Sprintf("成员 %s 至少要填一个联系方式（邮箱 / IM / 电话），否则轮到他那班叫不到人", name)
		}
	}
	if _, err := skipSet(r.SkipDates); err != nil {
		return err.Error()
	}
	return ""
}

// RosterFetchRange 算这次铺班要覆盖的时间区间。
//
// 起点取"现在"而不是 anchor：从 anchor 开始补的全部是已经过去的班次，
// 铺出来只会让"全部班次"列表里多几百条历史（而它们从来没生效过，
// 因为通知只在当时那一刻查在班的人）。终点 = 现在 + horizon_days。
//
// 往回留一点余量（slotLookback）：from 落在当前槽位中间时，PlanRoster 的
// "有交集才算"会把当前这一班收进来 —— 这正是我们要的（续铺时不该漏掉
// 正在进行的那一班）。
func RosterFetchRange(r OncallRoster, now time.Time) (time.Time, time.Time) {
	from := now
	if from.Before(r.AnchorAt) {
		from = r.AnchorAt
	}
	days := r.HorizonDays
	if days <= 0 {
		days = 30
	}
	return from, from.Add(time.Duration(days) * 24 * time.Hour)
}
