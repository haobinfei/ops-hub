package notify

import (
	"context"
	"testing"
	"time"
)

type recSender struct {
	got []struct {
		ch  Channel
		to  string
		key string
	}
}

func (s *recSender) Send(_ context.Context, ch Channel, to Recipient, _ Message) error {
	s.got = append(s.got, struct {
		ch  Channel
		to  string
		key string
	}{ch, to.ID, ""})
	return nil
}

type memDedup struct{ seen map[string]bool }

func newDedup() *memDedup { return &memDedup{seen: map[string]bool{}} }

func (m *memDedup) Seen(_ context.Context, key string) (bool, error) { return m.seen[key], nil }
func (m *memDedup) Mark(_ context.Context, key string) error         { m.seen[key] = true; return nil }

func tenApps(team string) []Affected {
	out := make([]Affected, 0, 10)
	for i := 0; i < 10; i++ {
		out = append(out, Affected{App: string(rune('a' + i)), Team: team})
	}
	return out
}

// 10 个 app 依赖同一个 DB（同属一个团队）：根因 1 次 + 该团队 1 条摘要 = 2 个接收人，
// 但根因值班配了电话，所以渠道次数是 3。
func TestTenAppsOneTeam(t *testing.T) {
	ev := Event{
		RootID: "root", RootTeam: "infra", RootName: "pg-prod-01 连接打满",
		Kind: KindFiring, Affected: tenApps("serving"),
		At: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
	}
	recs := []Recipient{
		{ID: "dba-oncall", Team: "infra", Channels: []Channel{ChannelIM, ChannelPhone}},
		{ID: "serving-oncall", Team: "serving", Channels: []Channel{ChannelIM, ChannelPhone}},
	}
	s := &recSender{}
	d := &Dispatcher{Sender: s, Dedup: newDedup(), PhoneOnlyForRoot: true}
	res, err := d.Dispatch(context.Background(), ev, recs)
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent != 3 {
		t.Fatalf("期望 3 次（根因 IM+电话、受影响 IM），得到 %d：%v", res.Sent, res.ByChannel)
	}
	if res.ByChannel[ChannelPhone] != 1 {
		t.Errorf("电话只应打给根因值班，实际 %d 通", res.ByChannel[ChannelPhone])
	}
	if res.ByRecip["serving-oncall"] != 1 {
		t.Errorf("受影响团队应收到 1 条（不给电话），实际 %d", res.ByRecip["serving-oncall"])
	}
}

// 10 个 app 分属 3 个团队：1 根因 + 3 摘要 = 4
func TestTenAppsThreeTeams(t *testing.T) {
	ev := Event{
		RootID: "root", RootTeam: "infra", RootName: "pg-prod-01",
		Kind: KindFiring,
		Affected: []Affected{
			{App: "a", Team: "t1"}, {App: "b", Team: "t1"}, {App: "c", Team: "t1"},
			{App: "d", Team: "t2"}, {App: "e", Team: "t2"},
			{App: "f", Team: "t3"},
		},
		At: time.Now(),
	}
	recs := []Recipient{
		{ID: "infra", Team: "infra", Channels: []Channel{ChannelIM}},
		{ID: "t1", Team: "t1", Channels: []Channel{ChannelIM}},
		{ID: "t2", Team: "t2", Channels: []Channel{ChannelIM}},
		{ID: "t3", Team: "t3", Channels: []Channel{ChannelIM}},
	}
	res, _ := (&Dispatcher{Sender: &recSender{}, Dedup: newDedup(), PhoneOnlyForRoot: true}).
		Dispatch(context.Background(), ev, recs)
	if res.Sent != 4 {
		t.Fatalf("期望 4 次（1 根因 + 3 团队摘要），得到 %d", res.Sent)
	}
}

// 抖动/重复触发：同一根因的 firing 只叫一次
func TestDuplicateFiringIsIdempotent(t *testing.T) {
	ev := Event{RootID: "root", RootTeam: "infra", RootName: "pg", Kind: KindFiring,
		Affected: tenApps("serving"), At: time.Now()}
	recs := []Recipient{
		{ID: "dba", Team: "infra", Channels: []Channel{ChannelIM}},
		{ID: "svc", Team: "serving", Channels: []Channel{ChannelIM}},
	}
	d := &Dispatcher{Sender: &recSender{}, Dedup: newDedup(), PhoneOnlyForRoot: true}
	first, _ := d.Dispatch(context.Background(), ev, recs)
	second, _ := d.Dispatch(context.Background(), ev, recs)
	if first.Sent != 2 {
		t.Fatalf("首次应发 2 次，得到 %d", first.Sent)
	}
	if second.Sent != 0 || second.Skipped != 2 {
		t.Fatalf("重复事件应全部跳过，得到 sent=%d skipped=%d", second.Sent, second.Skipped)
	}
}

// 影响面扩大：只通知新增的团队，不重叫老团队
func TestUpdateOnlyNewTeam(t *testing.T) {
	recs := []Recipient{
		{ID: "t1", Team: "t1", Channels: []Channel{ChannelIM}},
		{ID: "t4", Team: "t4", Channels: []Channel{ChannelIM}},
	}
	ev := Event{RootID: "root", RootTeam: "infra", RootName: "pg", Kind: KindUpdate,
		Affected:      []Affected{{App: "a", Team: "t1"}, {App: "x", Team: "t4"}},
		NewlyAffected: []Affected{{App: "x", Team: "t4"}}, At: time.Now()}
	res, _ := (&Dispatcher{Sender: &recSender{}, Dedup: newDedup(), PhoneOnlyForRoot: true}).
		Dispatch(context.Background(), ev, recs)
	if res.Sent != 1 || res.ByRecip["t1"] != 0 {
		t.Fatalf("新增只该通知 t4，得到 %v", res.ByRecip)
	}
}

// 恢复：之前被叫过的人要收到收尾，不能因为"同 key 已发"被吞掉
func TestResolvedNotifiesAgain(t *testing.T) {
	recs := []Recipient{
		{ID: "dba", Team: "infra", Channels: []Channel{ChannelIM}},
		{ID: "svc", Team: "serving", Channels: []Channel{ChannelIM}},
	}
	d := &Dispatcher{Sender: &recSender{}, Dedup: newDedup(), PhoneOnlyForRoot: true}
	base := Event{RootID: "root", RootTeam: "infra", RootName: "pg", Affected: tenApps("serving"), At: time.Now()}
	fire := base
	fire.Kind = KindFiring
	if r, _ := d.Dispatch(context.Background(), fire, recs); r.Sent != 2 {
		t.Fatalf("firing 应发 2 次，得到 %d", r.Sent)
	}
	done := base
	done.Kind = KindResolved
	res, _ := d.Dispatch(context.Background(), done, recs)
	if res.Sent != 2 {
		t.Fatalf("resolved 应再发 2 次（根因 + 受影响），得到 %d", res.Sent)
	}
}

func TestScopeChanged(t *testing.T) {
	as := tenApps("serving")
	h := scopeHash(as)
	if ScopeChanged(h, as) {
		t.Error("同一集合不应判为变化")
	}
	more := append(append([]Affected{}, as...), Affected{App: "z", Team: "serving"})
	if !ScopeChanged(h, more) {
		t.Error("新增应用应判为影响面变化")
	}
}
