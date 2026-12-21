package notify

// ADR 0001 / ADR 0002 决定三的通知出口契约测试。
//
// 补的是「通知说了什么」这一层的断言：此前只有「发了几条、发给谁」的测试，
// 而这次改动的核心恰恰是**正文要分两批**、**复发要说是复发**、**收口不能说已恢复**。
// 这些写错了没有任何报错 —— 值班只会照着错的话去处置。

import (
	"context"
	"strings"
	"testing"
	"time"
)

// captureSender 捕获实际发出的 Message（正文/标题都在里面）。
type captureSender struct{ msgs []Message }

func (s *captureSender) Send(_ context.Context, _ Channel, _ Recipient, m Message) error {
	s.msgs = append(s.msgs, m)
	return nil
}

func sendOne(t *testing.T, ev Event) Message {
	t.Helper()
	cs := &captureSender{}
	d := &Dispatcher{Sender: cs, Dedup: newDedup(), PhoneOnlyOncall: true}
	if _, err := d.Dispatch(context.Background(), ev, []Recipient{
		{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM}},
		{ID: "dev", Role: RoleDev, Channels: []Channel{ChannelIM}},
	}); err != nil {
		t.Fatalf("dispatch %s: %v", ev.Kind, err)
	}
	if len(cs.msgs) == 0 {
		t.Fatalf("%s 没有发出任何消息", ev.Kind)
	}
	return cs.msgs[0]
}

// TestResolvedSplitsStillFiring 钉住「父恢复、子仍在响」的正文必须分两批。
//
// 只说「已恢复」的后果：值班以为 10 个应用都好了，而 payment-gw 还在 5xx。
// 这是 ADR 0001 §1.2 专门拍板的场景，文案是它唯一的落地点。
func TestResolvedSplitsStillFiring(t *testing.T) {
	ev := Event{
		RootID: "i-1", RootName: "pg-prod-01 连接打满", Kind: KindResolved,
		At:          time.Now(),
		Affected:    []Affected{{App: "user-center"}, {App: "order-api"}},
		NewAffected: []Affected{{App: "payment-gw"}},
	}
	m := sendOne(t, ev)
	if !strings.Contains(m.Body, "仍在告警") {
		t.Errorf("父恢复、子仍在响时正文必须说清谁还在疼，实际：\n%s", m.Body)
	}
	if !strings.Contains(m.Body, "payment-gw") {
		t.Errorf("仍在告警的应用名必须出现在正文里，实际：\n%s", m.Body)
	}
	// 不能说"都好了"：已有"已恢复"前缀是事实（父自己的告警确实停了），
	// 但不能出现"都恢复"这种把子也包进去的说法
	if strings.Contains(m.Body, "都应随之恢复") {
		t.Errorf("还有子在响时不能说「都随之恢复」，实际：\n%s", m.Body)
	}
	if m.Kind != KindResolved {
		t.Errorf("Kind 不对：%q", m.Kind)
	}
}

// TestResolvedAllRecovered 全部恢复时不带"仍在告警"字样。
func TestResolvedAllRecovered(t *testing.T) {
	ev := Event{
		RootID: "i-1", RootName: "pg", Kind: KindResolved, At: time.Now(),
		Affected: []Affected{{App: "a"}, {App: "b"}},
	}
	m := sendOne(t, ev)
	if strings.Contains(m.Body, "仍在告警") {
		t.Errorf("没有子在响时不该出现「仍在告警」：\n%s", m.Body)
	}
	if !strings.Contains(m.Body, "2 个应用") {
		t.Errorf("应带上受影响应用数：\n%s", m.Body)
	}
}

// TestClosedSaysClosedNotResolved 钉住 KindClosed 的文案口径（ADR 0001 §4）。
//
// 「已恢复」与「已收口」是两个时刻。收口通知写成「已恢复」的话，
// 人会把「工单关了」当成「现象消失了」—— 而这两件事可能隔了几小时。
func TestClosedSaysClosedNotResolved(t *testing.T) {
	ev := Event{RootID: "i-1", RootName: "pg-prod-01 连接打满", Kind: KindClosed, At: time.Now()}
	m := sendOne(t, ev)
	if !strings.Contains(m.Body, "收口") {
		t.Errorf("收口通知正文必须说「收口」，实际：\n%s", m.Body)
	}
	if strings.Contains(m.Body, "已恢复") {
		t.Errorf("收口 ≠ 已恢复，正文不能写「已恢复」：\n%s", m.Body)
	}
	if !strings.Contains(m.Body, "复盘") {
		t.Errorf("收口通知要让人知道可以复盘了：\n%s", m.Body)
	}
	// 发研发、不给电话
	if m.Kind != KindClosed {
		t.Errorf("Kind 不对：%q", m.Kind)
	}
}

// TestClosedGoesToDevNotOncall 钉住收口的受众是研发（订阅者视角），且不打电闸。
func TestClosedGoesToDevNotOncall(t *testing.T) {
	ev := Event{RootID: "i-1", RootName: "x", Kind: KindClosed, At: time.Now()}
	res, err := newDispatcher(&recSender{}).Dispatch(context.Background(), ev, []Recipient{
		{ID: "ops-oncall", Role: RoleOncall, Channels: []Channel{ChannelIM, ChannelPhone}},
		{ID: "dev-group", Role: RoleDev, Channels: []Channel{ChannelIM}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ByRecip["dev-group"] != 1 {
		t.Errorf("收口要发研发，实际 %d 条", res.ByRecip["dev-group"])
	}
	if res.ByRecip["ops-oncall"] != 0 {
		t.Errorf("收口不该再叫一线（工单已经全关了），实际 %d 条", res.ByRecip["ops-oncall"])
	}
	if res.ByChannel[ChannelPhone] != 0 {
		t.Errorf("收口不给电话，实际 %d 条", res.ByChannel[ChannelPhone])
	}
}

// TestRecurIsNewRoundAndSaysRecur 钉住「复发」两件事：
//
//	① 新一轮（Round+1）必须真的发出 —— 去重键跨轮不同；
//	② 正文必须说「复发」，不能和全新的第一次故障长得一样。
//
// 只改 Round 不改文案的话，值班收到「故障：pg 打满」会以为是另一起事故
// （ADR 0001 §2：丢掉「上次没修好」这个最关键的信息）。
func TestRecurIsNewRoundAndSaysRecur(t *testing.T) {
	cs := &captureSender{}
	d := &Dispatcher{Sender: cs, Dedup: newDedup(), PhoneOnlyOncall: true}
	recs := []Recipient{{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM}}}
	ctx := context.Background()

	// 第 1 轮：正常 firing
	e1 := Event{RootID: "i-1", RootName: "pg", Kind: KindFiring, Round: 1, At: time.Now()}
	if r, _ := d.Dispatch(ctx, e1, recs); r.Sent != 1 {
		t.Fatalf("第 1 轮应发 1 条，得到 %d", r.Sent)
	}
	if len(cs.msgs) != 1 || strings.Contains(cs.msgs[0].Body, "复发") {
		t.Errorf("第 1 轮不该出现「复发」：%q", cs.msgs[0].Body)
	}

	// 第 2 轮：复发（Round=2，RootName 已经带【复发】前缀）
	e2 := Event{RootID: "i-1", RootName: "【复发】pg", Kind: KindFiring, Round: 2, At: time.Now()}
	if r, _ := d.Dispatch(ctx, e2, recs); r.Sent != 1 {
		t.Fatalf("复发的第 2 轮必须发得出去（去重键跨轮不同），得到 %d", r.Sent)
	}
	if len(cs.msgs) < 2 {
		t.Fatal("复发通知没有发出来")
	}
	m2 := cs.msgs[len(cs.msgs)-1]
	if !strings.Contains(m2.RootName, "复发") {
		t.Errorf("复发的 RootName 必须带「复发」：%q", m2.RootName)
	}
	if !strings.Contains(m2.Title, "复发") {
		t.Errorf("复发通知的标题必须带「复发」：%q", m2.Title)
	}
}

// TestRoundIsOnlyInKeyWhenPositive 已经由 TestDedupKeyShape 钉住，
// 这里补一条「三态」：Round=0 不带、Round=1 带、Round=2 带且不同。
// （新代际进键是本轮改动的核心，单测防回归。）
func TestRoundOnlyInKeyWhenPositive(t *testing.T) {
	base := Event{RootID: "i-1", Kind: KindFiring}
	if got := dedupKey(base, "ops", ChannelIM); got != "i-1|ops|im|firing" {
		t.Errorf("Round=0 时键不该带轮次：%q", got)
	}
	k1 := dedupKey(Event{RootID: "i-1", Kind: KindFiring, Round: 1}, "ops", ChannelIM)
	k2 := dedupKey(Event{RootID: "i-1", Kind: KindFiring, Round: 2}, "ops", ChannelIM)
	if k1 == k2 {
		t.Errorf("跨轮键相同：%q —— 复发会被当成重复而静默丢弃", k1)
	}
	if !strings.Contains(k1, "|1") || !strings.Contains(k2, "|2") {
		t.Errorf("轮次没进键：%q / %q", k1, k2)
	}
}

// TestUpdateListsOnlyNew 钉住 KindUpdate 的正文只说增量（不是把全部受影响列一遍）。
// 这是 Q3 里 KindUpdate「成员增加」的语义 —— 说成全部受影响就退化成第二条 firing。
func TestUpdateListsOnlyNew(t *testing.T) {
	ev := Event{
		RootID: "i-1", RootName: "pg", Kind: KindUpdate, At: time.Now(),
		Affected:    []Affected{{App: "a"}, {App: "b"}, {App: "c"}},
		NewAffected: []Affected{{App: "c"}},
	}
	m := sendOne(t, ev)
	if !strings.Contains(m.Body, "新增") {
		t.Errorf("update 正文必须说「新增」：\n%s", m.Body)
	}
	if !strings.Contains(m.Body, "c") {
		t.Errorf("新增的应用要列出来：\n%s", m.Body)
	}
	// 不能把 a/b 当成"新增"列进去
	if strings.Contains(m.Body, "a、b") {
		t.Errorf("不该把旧应用列成新增：\n%s", m.Body)
	}
}
