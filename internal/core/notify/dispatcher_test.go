package notify

import (
	"context"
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
