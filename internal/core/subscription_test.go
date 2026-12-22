package core

import (
	"strings"
	"testing"
	"time"
)

// ---- 归属判定：谁受影响了 —— 弄错在页面上看不出来 ----

func TestIncidentScopeNamespaceHits(t *testing.T) {
	nsTeam := map[string]string{"serving": "serving-team", "platform": "platform-team"}
	got := IncidentScope(nsTeam, []string{"serving-team"}, []string{"serving"}, nil, nil)
	if got != ScopeMine {
		t.Fatalf("namespace 归我团队时应判 mine，得到 %q", got)
	}
	// 别人的 namespace → other
	other := IncidentScope(nsTeam, []string{"serving-team"}, []string{"platform"}, nil, nil)
	if other != ScopeOther {
		t.Fatalf("别人的 namespace 应判 other，得到 %q", other)
	}
}

func TestIncidentScopeNoTeamIsNotEverything(t *testing.T) {
	// ⚠️ 最容易犯的错：我不属于任何团队时"反正没团队"就返回 everything。
	// 那样每个人都能看到全公司故障 —— 订阅视图反而成了越权入口。
	nsTeam := map[string]string{"serving": "serving-team"}
	got := IncidentScope(nsTeam, nil, []string{"serving"}, []string{"serving"}, []string{"serving-team"})
	if got != ScopeOther {
		t.Fatalf("不属于任何团队时不该看到任何东西，得到 %q", got)
	}
	// 空团队列表里混入空串同样不算命中
	got2 := IncidentScope(nsTeam, []string{""}, []string{"serving"}, nil, nil)
	if got2 != ScopeOther {
		t.Fatalf("空团队名不该命中（空串会匹配任何空值），得到 %q", got2)
	}
}

func TestIncidentScopeExactMatchOnly(t *testing.T) {
	// 前缀匹配会让 serving 与 serving-test 互相串台：
	// 研发看到别人的故障，或者看不到自己的。
	nsTeam := map[string]string{}
	got := IncidentScope(nsTeam, []string{"serving"}, []string{"serving-test"}, nil, nil)
	if got != ScopeOther {
		t.Fatalf("不该用前缀匹配（serving 不该命中 serving-test），得到 %q", got)
	}
	if IncidentScope(nsTeam, []string{"serving-team"}, nil, nil, []string{"serving"}) != ScopeOther {
		t.Fatalf("owner 也必须精确匹配，得到 mine")
	}
}

func TestIncidentScopeOwnerAndAppFallbacks(t *testing.T) {
	// namespace 没命中时，app_id / owner 命中同样算 mine。
	// 注意三个判据都是**精确匹配团队名**：app_id 命中要求 app_id 本身
	// 就等于团队名（app_id 有时就是服务/团队标识），不是"含团队名"。
	nsTeam := map[string]string{"ns-x": "other-team"}
	if got := IncidentScope(nsTeam, []string{"serving-team"}, []string{"ns-x"}, []string{"serving-team"}, nil); got != ScopeMine {
		t.Fatalf("app_id 等于团队名应判 mine，得到 %q", got)
	}
	if got := IncidentScope(nsTeam, []string{"serving-team"}, []string{"ns-x"}, nil, []string{"serving-team"}); got != ScopeMine {
		t.Fatalf("owner 命中应判 mine，得到 %q", got)
	}
}

func TestIncidentScopeNamespaceBeatsOthers(t *testing.T) {
	// namespace 是硬边界（PRD 02 §0 #3）：即使 app_id 命中别人的，
	// 只要 namespace 归我，就是 mine —— 顺序不能反。
	nsTeam := map[string]string{"my-ns": "my-team"}
	got := IncidentScope(nsTeam, []string{"my-team"}, []string{"my-ns"}, []string{"other-app"}, []string{"other-owner"})
	if got != ScopeMine {
		t.Fatalf("namespace 归我时必须是 mine，得到 %q", got)
	}
}

// ---- 订阅者权限边界（US-302）----

func TestActionsForSubscriberLimits(t *testing.T) {
	// 关注的事：能评论/接手，**不能**改状态、不能合并拆分、不能采纳根因
	a := ActionsForSubscriber(true, true, true)
	if !a.CanComment || !a.CanClaim {
		t.Fatalf("订阅者应能评论/申请接手，得到 %+v", a)
	}
	if a.CanChangeStatus || a.CanSplit || a.CanAdoptRCA {
		t.Fatalf("订阅者不该有这些能力（US-302），得到 %+v", a)
	}
	// 关注功能**还没实现**（没有表、没有接口、没有界面），所以这一位必须恒 false。
	// 返回 true 就是在接口契约里写一句做不到的承诺，以后有人照着它做界面，
	// 会得到一个点了没反应的按钮。
	if a.CanFollow {
		t.Fatalf("关注功能尚未实现，can_follow 必须为 false，得到 %+v", a)
	}
}

func TestActionsForSubscriberNothingWhenNotMine(t *testing.T) {
	// 与我无关的故障上连评论都不给 —— 否则只读视图变成公共留言板
	a := ActionsForSubscriber(false, true, true)
	if a.CanComment || a.CanFollow || a.CanClaim {
		t.Fatalf("与我无关时不该有任何动作，得到 %+v", a)
	}
}

// 没有落点的单时，动作全都不给。
//
// 这是"安慰剂按钮"的防线：申请接手要挂在一张单上才有人处理，
// 留痕也要有单可写。给一个点不下去的按钮，比不给更糟 ——
// 研发会以为自己申请过了。
func TestActionsForSubscriberNothingWithoutTicket(t *testing.T) {
	a := ActionsForSubscriber(true, false, true)
	if a.CanComment || a.CanFollow || a.CanClaim {
		t.Fatalf("没有可操作的单时不该给动作（否则是安慰剂按钮），得到 %+v", a)
	}
}

// 调用者本人没有写权限时，同样不给按钮 —— 这是"安慰剂按钮"的第三维。
//
// 真实缺陷（2026-12-10 收尾时抓到）：只读角色（readonly）有 ticket:read，
// 能进订阅视图、能看到行；而前面两维只描述"这一行是什么"，推不出"他能不能动手"。
// 结果 readonly 拿到一个「申请接手」按钮，点下去 403 —— 正是本函数要防的东西。
func TestActionsForSubscriberNothingWithoutWritePermission(t *testing.T) {
	a := ActionsForSubscriber(true, true, false)
	if a.CanComment || a.CanClaim {
		t.Fatalf("本人没有写权限时不该给按钮（否则点了 403），得到 %+v", a)
	}
}

// ---- "为什么没有按钮"的理由（三种情况必须区分开）----
//
// 不能操作有三种完全不同的原因，而它们在界面上长得一模一样（一排空格子）。
// 留白会让人以为页面坏了；把"你没有权限"说成"与你无关"更糟 ——
// 后者会让人放弃去申请权限。
func TestActionsNoteExplainsEachReason(t *testing.T) {
	if got := ActionsNote(true, true, true); got != "" {
		t.Fatalf("能操作时不该有解释文案，得到 %q", got)
	}
	notes := map[string]string{
		"与我无关": ActionsNote(false, true, true),
		"没有落点": ActionsNote(true, false, true),
		"没有权限": ActionsNote(true, true, false),
	}
	for name, got := range notes {
		if got == "" {
			t.Fatalf("%s 必须给出理由（留白会让人以为页面坏了）", name)
		}
	}
	// 三种理由必须互不相同，否则"区分"就没做到
	uniq := map[string]bool{}
	for _, v := range notes {
		if uniq[v] {
			t.Fatalf("三种不能操作的原因给出了同一句话 %q，等于没区分", v)
		}
		uniq[v] = true
	}
}

// 权限不足的理由里必须出现"权限"二字：用户看到它才知道该去找管理员，
// 而不是以为"这个故障跟我没关系"。
func TestActionsNotePermissionReasonMentionsPermission(t *testing.T) {
	got := ActionsNote(true, true, false)
	if !strings.Contains(got, "权限") {
		t.Fatalf("权限不足的理由里要说清是权限问题，得到 %q", got)
	}
}

// ---- 通知档位（US-306：只收「受影响了 / 已恢复」）----
func TestNotifyLevelOnlyFiringAndResolved(t *testing.T) {
	if !NotifyLevel("firing") {
		t.Fatalf("firing（受影响了）必须发给订阅者")
	}
	if !NotifyLevel("resolved") {
		t.Fatalf("resolved（已恢复）必须发给订阅者")
	}
	// 根因层处置细节不进订阅者通知
	for _, k := range []string{"update", "escalated", "weird", ""} {
		if NotifyLevel(k) {
			t.Fatalf("%q 不该发给订阅者（US-306 只收受影响/已恢复）", k)
		}
	}
}

// ---- 我的受影响对象：只列我的 ----

func TestMyAffectedOnlyMine(t *testing.T) {
	nsTeam := map[string]string{"my-ns": "my-team", "other-ns": "other-team"}
	got := MyAffected(nsTeam, []string{"my-team"}, []string{"my-ns", "other-ns"}, nil)
	if len(got) != 1 || got[0].Value != "my-ns" {
		t.Fatalf("只该列出我的 namespace，得到 %+v", got)
	}
	// 把别人的也列出来，研发会以为自己受影响 —— 这正是"一次故障 10 个 app"最易被误解处
	for _, it := range got {
		if it.Value == "other-ns" {
			t.Fatalf("不该列出别人的受影响对象")
		}
	}
}

func TestMyAffectedDedupAndSort(t *testing.T) {
	nsTeam := map[string]string{"ns-b": "t", "ns-a": "t"}
	// 同一个 ns 在多条告警里重复出现 → 只列一次；且按 kind→value 稳定排序。
	// app 项要列出来，前提是 app_id 本身等于团队名（精确匹配，同上）。
	got := MyAffected(nsTeam, []string{"t"}, []string{"ns-b", "ns-a", "ns-b"}, []string{"t"})
	want := []AffectedItem{{Kind: "app", Value: "t"}, {Kind: "namespace", Value: "ns-a"}, {Kind: "namespace", Value: "ns-b"}}
	if len(got) != len(want) {
		t.Fatalf("去重后应有 %d 项，得到 %+v", len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 项应为 %+v，得到 %+v", i, want[i], got[i])
		}
	}
}

func TestMyAffectedEmptyWhenNoTeam(t *testing.T) {
	// 不属于任何团队 → 空的我的受影响对象（不是全部）
	got := MyAffected(map[string]string{"ns": "t"}, nil, []string{"ns"}, nil)
	if len(got) != 0 {
		t.Fatalf("不属于任何团队时应为空，得到 %+v", got)
	}
}

// ---- 持续时长：已恢复的算到恢复时刻为止 ----

func TestDurationTextHumanReadable(t *testing.T) {
	cases := map[int]string{
		30:     "刚发生",
		90:     "1 分钟",
		600:    "10 分钟",
		3600:   "1 小时",
		5400:   "1 小时 30 分",
		86400:  "1 天",
		90000:  "1 天 1 小时",
		259200: "3 天",
		0:      "刚发生",
	}
	for secs, want := range cases {
		if got := DurationText(secs); got != want {
			t.Fatalf("DurationText(%d) = %q，期望 %q", secs, got, want)
		}
	}
}

func TestDurationTextNegativeIsNotNonsense(t *testing.T) {
	// 时钟不同步时它是负数。不能显示成 "-3 分钟"（看着像系统坏了），
	// 也不能显示成 "0 分钟"（像刚发生，掩盖了数据问题）。
	got := DurationText(-120)
	if strings.Contains(got, "-") {
		t.Fatalf("负数不该显示成负数时长，得到 %q", got)
	}
	if got == "" {
		t.Fatalf("必须有一句话，不能留白")
	}
}

func TestDurationSecsStopsAtResolved(t *testing.T) {
	// ⚠️ 订阅视图最易弄错处：值班侧看"开了多久"（含恢复后未收口的尾巴），
	// 研发看"我被影响了多久"。一个昨天恢复的故障，今天不该显示成"持续 30 小时"——
	// 那会让研发以为它还在蔓延。
	opened := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	resolved := opened.Add(2 * time.Hour)
	now := opened.Add(30 * time.Hour)
	dur := durationSecs(opened, &resolved, now)
	if dur != 7200 {
		t.Fatalf("已恢复的应算到恢复时刻（7200 秒），得到 %d", dur)
	}
	// 未恢复的算到 now
	durNow := durationSecs(opened, nil, now)
	if durNow != 108000 {
		t.Fatalf("未恢复的应算到 now，得到 %d", durNow)
	}
}

func TestDurationSecsNeverNegative(t *testing.T) {
	// resolved_at 早于 opened_at（数据问题）时不能返回负数
	opened := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	resolved := opened.Add(-time.Hour)
	if got := durationSecs(opened, &resolved, opened); got != 0 {
		t.Fatalf("异常数据应夹到 0，得到 %d", got)
	}
}

// ---- 状态说法：研发关心"还在受影响吗" ----

func TestSubscriptionStatusLabel(t *testing.T) {
	cases := map[string]string{
		IncidentOpen:     "还在受影响",
		IncidentResolved: "已恢复",
		IncidentClosed:   "已结束",
	}
	for in, want := range cases {
		if got := SubscriptionStatusLabel(in); got != want {
			t.Fatalf("SubscriptionStatusLabel(%q) = %q，期望 %q", in, got, want)
		}
	}
	// 未知状态原样返回，不猜
	if got := SubscriptionStatusLabel("weird"); got != "weird" {
		t.Fatalf("未知状态应原样返回（不编一个像结论的词），得到 %q", got)
	}
}

// ---- 组装行：字段齐 + 下发权限结论 ----

func TestBuildSubscriptionRow(t *testing.T) {
	opened := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := opened.Add(90 * time.Minute)
	my := []AffectedItem{{Kind: "namespace", Value: "my-ns"}}
	r := BuildSubscriptionRow("i1", "dependency", "PG 连接数打满", IncidentOpen, "S1", opened, nil, now, my, "t1", "T-001", true)
	if r.AnchorRuleName != "PG 连接数打满" {
		t.Fatalf("应下发锚点规则名，得到 %q", r.AnchorRuleName)
	}
	if r.StatusLabel != "还在受影响" {
		t.Fatalf("应下发状态说法，得到 %q", r.StatusLabel)
	}
	if r.DurationText != "1 小时 30 分" {
		t.Fatalf("时长文案不对，得到 %q", r.DurationText)
	}
	if len(r.MyAffected) != 1 {
		t.Fatalf("应带上我的受影响对象，得到 %+v", r.MyAffected)
	}
	// 能进这一行就说明关他的事 → 权限按"我的"给
	if !r.Actions.CanComment || r.Actions.CanSplit {
		t.Fatalf("权限边界应是订阅者档，得到 %+v", r.Actions)
	}
	// 有按钮时不该有"为什么没有按钮"的解释
	if r.ActionsNote != "" {
		t.Fatalf("能操作时不该给解释文案，得到 %q", r.ActionsNote)
	}
	// AnchorRuleID 原始 id 也要留着
	if r.AnchorRuleID != "dependency" {
		t.Fatalf("应保留锚点规则 id，得到 %q", r.AnchorRuleID)
	}
	// 落点要下发：US-301 的时间线与 US-302 的申请接手都靠它
	if r.TicketID != "t1" || r.TicketCode != "T-001" {
		t.Fatalf("应下发动作落点单，得到 id=%q code=%q", r.TicketID, r.TicketCode)
	}
}

// 没有落点单时，行照样要出来（故障本身是事实），但按钮全关。
// 反过来（行没了）会让研发以为"我的 app 没受影响"。
func TestBuildSubscriptionRowWithoutTicketKeepsRow(t *testing.T) {
	opened := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	r := BuildSubscriptionRow("i1", "dependency", "PG 连接数打满", IncidentOpen, "S1",
		opened, nil, opened.Add(time.Minute), nil, "", "", true)
	if r.IncidentID != "i1" {
		t.Fatal("没有落点单时行仍要保留")
	}
	if r.Actions.CanClaim || r.Actions.CanComment {
		t.Fatalf("没有落点单时按钮必须全关（避免安慰剂按钮），得到 %+v", r.Actions)
	}
	// 必须说清是"没有落点单"，不是"与你无关"——两件事的处置方式完全不同
	if r.ActionsNote == "" {
		t.Fatal("按钮被关掉时必须给出理由，留白会让人以为页面坏了")
	}
}

// 本人没有写权限时（如只读角色），按钮必须全关**且**给出理由。
// 这是真实缺陷的回归防线：readonly 有 ticket:read 能进本页，
// 若不看这一维就会拿到一个点了 403 的按钮。
func TestBuildSubscriptionRowWithoutWritePermission(t *testing.T) {
	opened := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	r := BuildSubscriptionRow("i1", "dependency", "PG 连接数打满", IncidentOpen, "S1",
		opened, nil, opened.Add(time.Minute), nil, "t1", "T-001", false)
	if r.TicketID == "" {
		t.Fatal("行仍要保留落点（看时间线不需要写权限）")
	}
	if r.Actions.CanClaim || r.Actions.CanComment {
		t.Fatalf("没有写权限时不该给按钮（否则点了 403），得到 %+v", r.Actions)
	}
	if r.ActionsNote == "" {
		t.Fatal("必须说清是权限问题，而不是留白")
	}
}

// ---- 动作落点：挑一张**我团队的、还开着的**单 ----

func TestPickMyTicketPrefersMyTeam(t *testing.T) {
	raw := []byte(`[{"id":"t-a","code":"T-A","team":"other-team"},{"id":"t-b","code":"T-B","team":"my-team"}]`)
	id, code, team, err := pickMyTicket(raw, []string{"my-team"})
	if err != nil {
		t.Fatal(err)
	}
	// 必须挑我团队那张：运维收到申请要转的正是这张
	if id != "t-b" || code != "T-B" {
		t.Fatalf("应挑我团队的单，得到 id=%q code=%q", id, code)
	}
	// team 也要带出来：调用方要用它判"我在这张单的团队上有没有写权限"。
	// 不带的话只能按"我所属的任意团队"判，会给出点了 403 的按钮。
	if team != "my-team" {
		t.Fatalf("应返回落点单的团队名（后面判权限要用），得到 %q", team)
	}
}

func TestPickMyTicketEmptyWhenNoTeamMatch(t *testing.T) {
	raw := []byte(`[{"id":"t-a","code":"T-A","team":"other-team"}]`)
	id, code, team, err := pickMyTicket(raw, []string{"my-team"})
	if err != nil {
		t.Fatal(err)
	}
	if id != "" || code != "" || team != "" {
		t.Fatalf("没有我团队的单时应全部返回空（由按钮关闭兜住），得到 id=%q code=%q team=%q", id, code, team)
	}
}

// jsonb 解不开时要**报错**，不能返回空当"没有单" ——
// 那会把上游数据坏掉伪装成"这次故障与我无关"，而页面上完全看不出来。
func TestPickMyTicketReportsParseError(t *testing.T) {
	if _, _, _, err := pickMyTicket([]byte(`{not json`), []string{"my-team"}); err == nil {
		t.Fatal("非法 jsonb 必须报错，不能静默当成没有单")
	}
	// 空输入（没有开着的单）是正常情况，不是错误
	if _, _, _, err := pickMyTicket(nil, []string{"my-team"}); err != nil {
		t.Fatalf("没有开着的单是正常情况，不该报错：%v", err)
	}
}

// 空白团队名不能命中任何东西："" 会匹配上团队为空的单，
// 那就是"谁都看得见谁都接得了"。
func TestPickMyTicketIgnoresBlankTeam(t *testing.T) {
	raw := []byte(`[{"id":"t-a","code":"T-A","team":""}]`)
	if id, _, _, _ := pickMyTicket(raw, []string{"my-team"}); id != "" {
		t.Fatalf("团队为空的单不该被挑中，得到 %q", id)
	}
}
