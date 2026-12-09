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

// 升级判据：未确认且超过窗口才升级；确认过就不升级
func TestEscalationDue(t *testing.T) {
	opened := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		ack  time.Time
		now  time.Time
		want bool
	}{
		{"10 分钟内未确认", time.Time{}, opened.Add(10 * time.Minute), false},
		{"20 分钟未确认", time.Time{}, opened.Add(20 * time.Minute), true},
		{"已确认", opened.Add(2 * time.Minute), opened.Add(30 * time.Minute), false},
		{"窗口外没人管", time.Time{}, opened.Add(24 * time.Hour), true},
	}
	for _, c := range cases {
		if got := (EscalationPolicy{}).Due(opened, c.ack, c.now); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
		}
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
