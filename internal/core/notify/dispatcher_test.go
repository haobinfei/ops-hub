package notify

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type recSender struct {
	chs  []Channel
	recs []string
}

func (s *recSender) Send(_ context.Context, ch Channel, to Recipient, _ Message) error {
	s.chs = append(s.chs, ch)
	s.recs = append(s.recs, to.ID)
	return nil
}

type memDedup struct{ seen map[string]bool }

func newDedup() *memDedup { return &memDedup{seen: map[string]bool{}} }

func (m *memDedup) Seen(_ context.Context, key string) (bool, error) { return m.seen[key], nil }
func (m *memDedup) Mark(_ context.Context, key string) error         { m.seen[key] = true; return nil }

func tenApps() []Affected {
	out := make([]Affected, 0, 10)
	for i := 0; i < 10; i++ {
		out = append(out, Affected{App: string(rune('a' + i)), Owner: "dev-" + string(rune('a'+i))})
	}
	return out
}

func newDispatcher(s Sender) *Dispatcher {
	return &Dispatcher{Sender: s, Dedup: newDedup(), PhoneOnlyOncall: true}
}

// 10 个 app 依赖同一个 DB：一线 1 个接收者，IM+电话 → 2 次；研发 0 次。
func TestTenAppsCallOncallOnce(t *testing.T) {
	ev := Event{RootID: "root", RootName: "pg-prod-01 连接打满", Kind: KindFiring,
		Affected: tenApps(), At: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	recs := []Recipient{
		{ID: "ops-oncall", Role: RoleOncall, Channels: []Channel{ChannelIM, ChannelPhone}},
		{ID: "dev-group", Role: RoleDev, Channels: []Channel{ChannelIM}},
	}
	res, err := newDispatcher(&recSender{}).Dispatch(context.Background(), ev, recs)
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent != 2 {
		t.Fatalf("期望 2 次（一线 IM + 电话），得到 %d：%v", res.Sent, res.ByChannel)
	}
	if res.ByRecip["dev-group"] != 0 {
		t.Errorf("未升级时研发不该收到通知，实际 %d 条", res.ByRecip["dev-group"])
	}
}

// 升级：研发收到 1 条，且只走 IM（不打电话）
func TestEscalationGoesToDevIMOnly(t *testing.T) {
	ev := Event{RootID: "root", RootName: "pg", Kind: KindEscalated,
		Affected: tenApps(), At: time.Now()}
	recs := []Recipient{
		{ID: "ops-oncall", Role: RoleOncall, Channels: []Channel{ChannelIM, ChannelPhone}},
		{ID: "dev-group", Role: RoleDev, Channels: []Channel{ChannelIM, ChannelPhone}},
	}
	res, _ := newDispatcher(&recSender{}).Dispatch(context.Background(), ev, recs)
	if res.Sent != 1 || res.ByChannel[ChannelPhone] != 0 {
		t.Fatalf("升级应只发 1 条 IM 给研发，得到 %d（电话 %d）", res.Sent, res.ByChannel[ChannelPhone])
	}
	if res.ByRecip["ops-oncall"] != 0 {
		t.Errorf("升级消息不该再发给一线值班")
	}
}

// 抖动/重复触发：同一根因只叫一次
func TestDuplicateFiringIsIdempotent(t *testing.T) {
	ev := Event{RootID: "root", RootName: "pg", Kind: KindFiring, Affected: tenApps(), At: time.Now()}
	recs := []Recipient{{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM}}}
	d := newDispatcher(&recSender{})
	first, _ := d.Dispatch(context.Background(), ev, recs)
	second, _ := d.Dispatch(context.Background(), ev, recs)
	if first.Sent != 1 || second.Sent != 0 || second.Skipped != 1 {
		t.Fatalf("重复事件应只发 1 次，得到 first=%d second=%d skipped=%d",
			first.Sent, second.Sent, second.Skipped)
	}
}

// 影响面扩大：只发一条 update 给一线，不惊动研发
func TestUpdateOnlyOncall(t *testing.T) {
	ev := Event{RootID: "root", RootName: "pg", Kind: KindUpdate,
		Affected:    []Affected{{App: "a"}, {App: "b"}},
		NewAffected: []Affected{{App: "b"}}, At: time.Now()}
	recs := []Recipient{
		{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM}},
		{ID: "dev", Role: RoleDev, Channels: []Channel{ChannelIM}},
	}
	res, _ := newDispatcher(&recSender{}).Dispatch(context.Background(), ev, recs)
	if res.Sent != 1 || res.ByRecip["dev"] != 0 {
		t.Fatalf("update 只该发一线，得到 %v", res.ByRecip)
	}
}

// 恢复：一线必须收到收尾，不能因为"同 key 已发"被吞掉
func TestResolvedNotifiesAgain(t *testing.T) {
	recs := []Recipient{{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM}}}
	d := newDispatcher(&recSender{})
	base := Event{RootID: "root", RootName: "pg", Affected: tenApps(), At: time.Now()}
	fire, done := base, base
	fire.Kind, done.Kind = KindFiring, KindResolved
	if r, _ := d.Dispatch(context.Background(), fire, recs); r.Sent != 1 {
		t.Fatalf("firing 应发 1 次，得到 %d", r.Sent)
	}
	if r, _ := d.Dispatch(context.Background(), done, recs); r.Sent != 1 {
		t.Fatalf("resolved 应再发 1 次，得到 %d", r.Sent)
	}
}

// 升级判据：按严重级别分档；未确认才升级；After=0 表示不升级
func TestPolicyDue(t *testing.T) {
	opened := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	p := PolicySet.For // 便捷别名
	_ = p
	set := DefaultPolicies()

	cases := []struct {
		name string
		sev  string
		ack  time.Time
		now  time.Time
		want bool
	}{
		{"S1 3 分钟未确认（窗内）", "S1", time.Time{}, opened.Add(3 * time.Minute), false},
		{"S1 6 分钟未确认（应升级）", "S1", time.Time{}, opened.Add(6 * time.Minute), true},
		{"S2 10 分钟未确认（窗内）", "S2", time.Time{}, opened.Add(10 * time.Minute), false},
		{"S2 20 分钟未确认（应升级）", "S2", time.Time{}, opened.Add(20 * time.Minute), true},
		{"S3 永不升级", "S3", time.Time{}, opened.Add(24 * time.Hour), false},
		{"已确认不升级", "S2", opened.Add(2 * time.Minute), opened.Add(30 * time.Minute), false},
	}
	for _, c := range cases {
		if got := set.For(c.sev).Due(opened, c.ack, c.now); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
		}
	}
	// 未知级别按 S2 兜底（15 分钟）
	if !set.For("S9").Due(opened, time.Time{}, opened.Add(16*time.Minute)) {
		t.Error("未知级别应按 15 分钟兜底升级")
	}
}

func TestScopeChanged(t *testing.T) {
	as := tenApps()
	h := scopeHash(as)
	if ScopeChanged(h, as) {
		t.Error("同一集合不应判为变化")
	}
	more := append(append([]Affected{}, as...), Affected{App: "z"})
	if !ScopeChanged(h, more) {
		t.Error("新增应用应判为影响面变化")
	}
}

// 值班表接入后：接收者从"2 个群"变成"群 + 当班人"。这条测试锁住
// 「当班人只有一个时，次数不会随受影响 app 数膨胀」——
// 这是 #7 最容易踩坏的地方：把按 incident 聚合的通知变成按人/按 app 发散。
func TestOnDutyPersonDoesNotExplodeCount(t *testing.T) {
	ev := Event{RootID: "root", RootName: "pg-prod-01 连接打满", Kind: KindFiring,
		Affected: tenApps(), At: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}
	// 一线：群 + 一个当班人（IM）；研发群不含（未升级）
	recs := []Recipient{
		{ID: "ops-oncall", Role: RoleOncall, Channels: []Channel{ChannelIM}},
		{ID: "oncall:张三", Role: RoleOncall, Address: "https://hook/person",
			Channels: []Channel{ChannelIM}},
		{ID: "dev-group", Role: RoleDev, Channels: []Channel{ChannelIM}},
	}
	res, err := newDispatcher(&recSender{}).Dispatch(context.Background(), ev, recs)
	if err != nil {
		t.Fatal(err)
	}
	// 群 1 + 当班人 1 = 2 条，10 个 app 不变
	if res.Sent != 2 {
		t.Fatalf("期望 2 条（群 + 当班人各 1），得到 %d：%v", res.Sent, res.ByChannel)
	}
	if res.ByRecip["oncall:张三"] != 1 {
		t.Errorf("当班人应收到 1 条，实际 %d", res.ByRecip["oncall:张三"])
	}
	if res.ByRecip["dev-group"] != 0 {
		t.Errorf("未升级时研发不该收到，实际 %d", res.ByRecip["dev-group"])
	}
}

// 换班后新当班人应重新收到 —— 验证"人名进去重键"这个设计：
// 用旧的群 id 做键的话，换班后新当班人会被前一位的行挡住。
func TestOnDutyChangeNewPersonStillNotified(t *testing.T) {
	d := newDispatcher(&recSender{})
	ctx := context.Background()
	ev := Event{RootID: "root", RootName: "x", Kind: KindFiring, At: time.Now()}
	// 张三当班（先发一次）
	_, _ = d.Dispatch(ctx, ev, []Recipient{
		{ID: "oncall:张三", Role: RoleOncall, Channels: []Channel{ChannelIM}},
	})
	// 换李四当班：不同接收者 id → 应能再发一次
	res, _ := d.Dispatch(ctx, ev, []Recipient{
		{ID: "oncall:李四", Role: RoleOncall, Channels: []Channel{ChannelIM}},
	})
	if res.ByRecip["oncall:李四"] != 1 {
		t.Errorf("换班后新当班人应收到 1 条，得到 %d", res.ByRecip["oncall:李四"])
	}
}

// 申请接手是唯一一条 研发 → 运维 的通知：接收面必须是**一线值班**，
// 而不是研发自己（研发发起的事不该再回给他），也不是电话。
//
// 这条测试锁住两件容易写反的事：
//
//	① role 写反 → 研发申请了、运维收不到、研发自己收到一条"你申请了接手"
//	② allowPhone 没关 → 一条"我想接手"会把电话叫醒
func TestClaimRequestGoesToOncallNotDevWithoutPhone(t *testing.T) {
	ev := Event{RootID: "t-1", RootName: "T-001 连接打满", Kind: KindClaimRequest,
		Actor: "张伟", At: time.Now(), URL: "https://ops.example.com/tickets/t-1"}
	recs := []Recipient{
		{ID: "ops-oncall", Role: RoleOncall, Channels: []Channel{ChannelIM, ChannelPhone}},
		{ID: "dev-group", Role: RoleDev, Channels: []Channel{ChannelIM}},
	}
	res, err := newDispatcher(&recSender{}).Dispatch(context.Background(), ev, recs)
	if err != nil {
		t.Fatal(err)
	}
	if res.ByRecip["ops-oncall"] != 1 {
		t.Errorf("申请接手必须叫到一线值班，实际 %d 条", res.ByRecip["ops-oncall"])
	}
	if res.ByRecip["dev-group"] != 0 {
		t.Errorf("研发是发起方，不该回头再收到这条，实际 %d 条", res.ByRecip["dev-group"])
	}
	if res.ByChannel[ChannelPhone] != 0 {
		t.Errorf("申请接手不该打电话（会把紧急渠道贬值），实际电话 %d 条", res.ByChannel[ChannelPhone])
	}
}

// 同一个人的重复申请幂等（连点两次按钮不该发两条）；
// 但**换一个人申请要能发出去** —— 否则李四的申请会被张三那条静默挡掉，
// 运维只看到一个人申请过。
func TestClaimRequestDedupPerActor(t *testing.T) {
	d := newDispatcher(&recSender{})
	ctx := context.Background()
	recs := []Recipient{{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM}}}

	byZhang := Event{RootID: "t-1", RootName: "T-001", Kind: KindClaimRequest, Actor: "张伟", At: time.Now()}
	if r, _ := d.Dispatch(ctx, byZhang, recs); r.Sent != 1 {
		t.Fatalf("张三的申请应发出 1 条，得到 %d", r.Sent)
	}
	// 张三再点一次：幂等
	if r, _ := d.Dispatch(ctx, byZhang, recs); r.Sent != 0 {
		t.Errorf("同一人重复申请应被去重，实际又发了 %d 条", r.Sent)
	}
	// 李四申请：不能被张三的行挡掉
	byLi := Event{RootID: "t-1", RootName: "T-001", Kind: KindClaimRequest, Actor: "李四", At: time.Now()}
	if r, _ := d.Dispatch(ctx, byLi, recs); r.Sent != 1 {
		t.Errorf("换人申请必须能发出去（否则运维只看到一个人申请过），实际 %d 条", r.Sent)
	}
}

// ---------- 去重键的形状（US-205 的数据质量告警依赖它）----------

// dedupKey 的三种形态必须**各自钉住**。它是"同一轮重试幂等"与
// "跨轮必发 / 换人必发"之间唯一的旋钮，而它的错误方式全都是静默的：
//
//	丢掉 Round   → 冷却到点后的再提醒被永久挡掉（再也不会响）
//	恒定带 Round → 第一轮的键变成 `...|0`，与升级前历史记录对不上，
//	               升级后同一条告警会重发一次
//	丢掉 Actor   → 张三申请之后李四再申请被当成重复
//
// 这三种都不会让任何"功能"报错 —— 只会让通知多一条或少一条。
// 所以必须直接断言键的字符串形态，而不是只测端到端的 Sent 次数
// （Sent 次数在"错的键恰好也不冲突"时会是绿的）。
func TestDedupKeyShape(t *testing.T) {
	base := Event{RootID: "i-1", Kind: KindFiring}

	// ① 不带 Actor、不带 Round：键里只有四段，**不能出现 `|0`**。
	got := dedupKey(base, "ops", ChannelIM)
	if want := "i-1|ops|im|firing"; got != want {
		t.Errorf("基础键 = %q，期望 %q（Round=0 时不该把 0 拼进去：\n"+
			"那会让升级后同一条告警因为键变了而重发一次）", got, want)
	}

	// ② 带 Round：轮次进键，且**跨轮不同键**。
	e1 := base
	e1.Kind, e1.Round = KindQualityAlert, 1
	e2 := base
	e2.Kind, e2.Round = KindQualityAlert, 2
	k1, k2 := dedupKey(e1, "ops", ChannelIM), dedupKey(e2, "ops", ChannelIM)
	if k1 == k2 {
		t.Fatalf("第 1 轮与第 2 轮的键相同（%q）—— 冷却到点后的再提醒会被去重表永久挡掉", k1)
	}
	if !strings.Contains(k1, "|1") {
		t.Errorf("轮次没进键：%q", k1)
	}
	// ③ 同一轮重复调用：键必须稳定（这是"重试幂等"的前提）。
	if dedupKey(e1, "ops", ChannelIM) != k1 {
		t.Error("同一轮的键不稳定 —— 重试会重复发送")
	}

	// ④ 带 Actor 时也进键（与既有 claim_request 行为一致，别被本轮改动带坏）。
	ca := base
	ca.Kind, ca.Actor = KindClaimRequest, "张伟"
	cb := base
	cb.Kind, cb.Actor = KindClaimRequest, "李四"
	if dedupKey(ca, "ops", ChannelIM) == dedupKey(cb, "ops", ChannelIM) {
		t.Error("不同申请人的键相同 —— 李四的申请会被张三那条挡掉")
	}
}

// TestQualityAlertReAlertsAcrossRounds 是去重键与轮次的**端到端**联测：
// 同一个指标、冷却到点后的第 2 轮，必须真的发出去。
//
// 单测里 Decide 已经断言了"再提醒要递增轮次"，但那只证明 round 变了；
// 若 dedupKey 不把 round 拼进去，Dispatch 依然会把它当成重复而跳过 ——
// 症状是"日志里 Sent=0、Skipped=1"，即"看着在跑、其实没发"。
func TestQualityAlertReAlertsAcrossRounds(t *testing.T) {
	s := &recSender{}
	d := newDispatcher(s)
	ctx := context.Background()
	recs := []Recipient{{ID: "ops-oncall", Role: RoleOncall, Channels: []Channel{ChannelIM}}}

	first := Event{RootID: "missing_dim_rate", RootName: "缺 cluster 占 43%",
		Kind: KindQualityAlert, Round: 1, At: time.Now()}
	if r, _ := d.Dispatch(ctx, first, recs); r.Sent != 1 {
		t.Fatalf("第 1 轮应发出 1 条，得到 %d", r.Sent)
	}
	// 同一轮重试：幂等（宁可少发，不可重复打扰）
	if r, _ := d.Dispatch(ctx, first, recs); r.Sent != 0 {
		t.Errorf("同一轮重试应被去重，实际又发了 %d 条", r.Sent)
	}
	// 第 2 轮（冷却到点后的再提醒）：必须发得出去
	second := Event{RootID: "missing_dim_rate", RootName: "缺 cluster 占 43%",
		Kind: KindQualityAlert, Round: 2, At: time.Now()}
	if r, _ := d.Dispatch(ctx, second, recs); r.Sent != 1 {
		t.Errorf("第 2 轮必须发得出去（否则冷却期形同虚设，问题再也不会被提醒），实际 %d 条", r.Sent)
	}
	// 恢复通知：与告警不是同一个键（kind 不同），必须发得出去
	rec := Event{RootID: "missing_dim_rate", RootName: "缺 cluster 占 8%",
		Kind: KindQualityRecover, Round: 1, At: time.Now()}
	if r, _ := d.Dispatch(ctx, rec, recs); r.Sent != 1 {
		t.Errorf("恢复通知必须发得出去，实际 %d 条", r.Sent)
	}
}

// TestQualityAlertNeverPhones 钉住"数据质量告警不给电话"。
//
// 这条不是美观问题：电话是这套系统里最贵的渠道，被非紧急的事占用一次，
// 真正 S1 打来的那通就少一分可信度。缺失率超阈值是"该安排人修"，
// 不是"系统在烧"。
func TestQualityAlertNeverPhones(t *testing.T) {
	for _, kind := range []Kind{KindQualityAlert, KindQualityRecover} {
		s := &recSender{}
		d := newDispatcher(s)
		ev := Event{RootID: "missing_dim_rate", RootName: "x", Kind: kind, At: time.Now()}
		recs := []Recipient{{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM, ChannelPhone}}}
		if _, err := d.Dispatch(context.Background(), ev, recs); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		for _, ch := range s.chs {
			if ch == ChannelPhone {
				t.Errorf("%s 不该走电话：它不紧急，用电话会把这个渠道贬值", kind)
			}
		}
	}
}

// ---------- 自愈终态的三条通知 ----------

// TestRemediationEscalatedGoesToDev 钉住"提级叫研发"。
//
// 写反（落到 RoleOncall）的后果很具体：自愈这条路已经走到头了，剩下的是
// "这个故障本身的机制问题"，正是研发该看的。叫给一线等于把一封已经说过
// "我处理不了"的信寄回给寄信人 —— 而研发那边**从来不知道有这回事**。
//
// 之所以要单独一条测试而不是靠 TestEveryKindHasTitle：那个守门人只断言
// "Dispatch 认得这个 kind"，它用的接收者里只有一线（RoleOncall），
// 所以 role 写反也照样全绿。
func TestRemediationEscalatedGoesToDev(t *testing.T) {
	ev := Event{RootID: "f-1", RootName: "T-001 连接打满",
		Kind: KindRemediationEscalated, At: time.Now(),
		Note: "重启后 30 秒内连接数再次打满"}
	recs := []Recipient{
		{ID: "ops-oncall", Role: RoleOncall, Channels: []Channel{ChannelIM, ChannelPhone}},
		{ID: "dev-group", Role: RoleDev, Channels: []Channel{ChannelIM}},
	}
	res, err := newDispatcher(&recSender{}).Dispatch(context.Background(), ev, recs)
	if err != nil {
		t.Fatal(err)
	}
	if res.ByRecip["dev-group"] != 1 {
		t.Errorf("自愈提级必须叫到研发（剩下的是机制问题，正该研发看），实际 %d 条",
			res.ByRecip["dev-group"])
	}
	if res.ByRecip["ops-oncall"] != 0 {
		t.Errorf("提级不该再叫一线（那封信已经说过「我处理不了」），实际 %d 条",
			res.ByRecip["ops-oncall"])
	}
	if res.ByChannel[ChannelPhone] != 0 {
		t.Errorf("提级不该打电话，实际电话 %d 条", res.ByChannel[ChannelPhone])
	}
}

// TestRemediationFailedAndRollbackGoToOncall 另两条**必须**留给一线。
//
// 与 escalated 分开的理由：动作没成 / 需要回滚，仍然是原来那条处置路径上的事
// （重批、按说明回滚），该由一线做。发给研发的话，一线会以为这事已经交出去了
// —— 而实际上没有任何动作在等研发。
func TestRemediationFailedAndRollbackGoToOncall(t *testing.T) {
	for _, kind := range []Kind{KindRemediationFailed, KindRemediationRolledBack} {
		ev := Event{RootID: "f-1", RootName: "T-001", Kind: kind,
			At: time.Now(), Note: "作业全部失败"}
		recs := []Recipient{
			{ID: "ops-oncall", Role: RoleOncall, Channels: []Channel{ChannelIM}},
			{ID: "dev-group", Role: RoleDev, Channels: []Channel{ChannelIM}},
		}
		res, _ := newDispatcher(&recSender{}).Dispatch(context.Background(), ev, recs)
		if res.ByRecip["ops-oncall"] != 1 {
			t.Errorf("%s 必须叫一线（重批/回滚仍在原处置路径上），实际 %d 条",
				kind, res.ByRecip["ops-oncall"])
		}
		if res.ByRecip["dev-group"] != 0 {
			t.Errorf("%s 不该叫研发 —— 会让一线以为这事已经交出去了，实际 %d 条",
				kind, res.ByRecip["dev-group"])
		}
	}
}

// TestRemediationNeverPhones 三条终态都不打电话。
//
// failed 与 rolled_back：动作已经结束了，没有正在恶化的东西需要立刻打断
// 一个人；而原故障早就用自己的电话叫过了。再占用一次电话只会把它贬值 ——
// 真正 S1 打来的那通就少一分可信度。
//
// escalated 本来就不打给研发（且 PhoneOnlyOncall 也会挡），但这条断言
// 同时钉住：将来有人改 PhoneOnlyOncall 的默认值，它不会静默地开始
// 打到研发手机上（那是要半夜把人叫起来的事）。
func TestRemediationNeverPhones(t *testing.T) {
	kinds := []Kind{KindRemediationFailed, KindRemediationRolledBack, KindRemediationEscalated}
	for _, kind := range kinds {
		s := &recSender{}
		d := newDispatcher(s)
		ev := Event{RootID: "f-1", RootName: "T-001", Kind: kind, At: time.Now()}
		// 一线与研发都给电话渠道 —— 两边都不该被拨出去。
		recs := []Recipient{
			{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM, ChannelPhone}},
			{ID: "dev", Role: RoleDev, Channels: []Channel{ChannelIM, ChannelPhone}},
		}
		if _, err := d.Dispatch(context.Background(), ev, recs); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		for _, ch := range s.chs {
			if ch == ChannelPhone {
				t.Errorf("%s 不该走电话：动作已经收口，占用紧急渠道会让真 S1 贬值", kind)
			}
		}
		if len(s.chs) == 0 {
			t.Fatalf("%s 一条都没发出去", kind)
		}
	}
}

// TestRemediationKindsAreDistinct 三条通知的标题/颜色/按钮必须互不相同。
//
// 合成一条「自愈终态」再带个状态字段的写法，会把三件完全不同的事
// （什么都没变 / 线上被动过且没变好 / 已换人接手）压进同一句话。
// 值班在通知列表里读标题就是全部信息 —— 分不出来就等于三条都没有价值。
//
// 断言的是"两两不同"，而不是具体文案：文案还会调，而"必须能分开"是设计约束。
func TestRemediationKindsAreDistinct(t *testing.T) {
	kinds := []Kind{KindRemediationFailed, KindRemediationRolledBack, KindRemediationEscalated}
	titles := map[string]Kind{}
	colors := map[string]Kind{}
	buttons := map[string]Kind{}
	for _, k := range kinds {
		m := sampleMsg(k, "S2")
		if prev, dup := titles[feishuTitle(m)]; dup {
			t.Errorf("%s 与 %s 的飞书标题相同（%q）—— 值班在通知列表里分不出这是哪一件事",
				k, prev, feishuTitle(m))
		}
		titles[feishuTitle(m)] = k
		if prev, dup := buttons[feishuButtonText(m)]; dup {
			t.Errorf("%s 与 %s 的按钮文案相同（%q）—— 两件事该点去的地方不同",
				k, prev, feishuButtonText(m))
		}
		buttons[feishuButtonText(m)] = k
		colors[feishuColor(m)] = k // 颜色允许重复，只是记录下来
	}
	// 邮箱 kicker 与飞书标题同理：邮件是隔几小时复盘时看的，
	// 顶部小字重复的话，收件箱列表里两条长得一样。
	kickers := map[string]Kind{}
	for _, k := range kinds {
		if got := emailKicker(sampleMsg(k, "S2")); got == string(k) {
			t.Errorf("%s 没登记邮件 kicker（顶部小字成了 kind 原值 %q）", k, got)
		} else if prev, dup := kickers[got]; dup {
			t.Errorf("%s 与 %s 的邮件 kicker 相同（%q）", k, prev, got)
		} else {
			kickers[got] = k
		}
	}
}

// TestRemediationNoteIsInBody 终态通知的 Note 必须进正文（两个渠道都要）。
//
// Note 带的是失败原因 / 验收摘要 —— 这条通知唯一的信息量所在。
// 字段加了但模板没接线的话，值班收到的是一条"自愈未完成"而**不说为什么**的
// 卡片，等于把最有价值的一句静默丢掉。
func TestRemediationNoteIsInBody(t *testing.T) {
	for _, k := range []Kind{KindRemediationFailed, KindRemediationRolledBack, KindRemediationEscalated} {
		m := sampleMsg(k, "S2")
		m.Note = "复查 6 个指标，磁盘仍低于 5%"
		card, err := json.Marshal(feishuCard(m))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(card), "复查 6 个指标") {
			t.Errorf("%s 的飞书卡片丢了 Note：%s", k, card)
		}
		if html := renderEmailHTML(m); !strings.Contains(html, "复查 6 个指标") {
			t.Errorf("%s 的邮件丢了 Note", k)
		}
	}
}
