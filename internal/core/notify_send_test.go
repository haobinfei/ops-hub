package core

import (
	"context"
	"strings"
	"testing"

	"github.com/haobinfei/ops-hub/internal/core/notify"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

// 归属回调只对"新建"发通知 —— 这正是"10 个 app 依赖一个 DB 只叫一次"的实现点。
func TestOnIncidentEventOnlyOnCreate(t *testing.T) {
	var firing int
	s := &Server{}
	d := &notify.Dispatcher{
		Sender: &countingSender{onSend: func() { firing++ }},
		Dedup:  newMemDedup(),
	}
	s.notifier = d

	// 新建 → 发
	s.onIncidentEvent(context.Background(), ticket.IncidentEvent{
		IncidentID: "i-1", Created: true, RuleID: "r-dependency", Title: "pg 打满", Severity: "S1",
	})
	if firing == 0 {
		t.Fatal("新建实例应发通知")
	}

	// 并入（Created=false）→ 不发
	before := firing
	s.onIncidentEvent(context.Background(), ticket.IncidentEvent{
		IncidentID: "i-1", Created: false, RuleID: "r-dependency", Title: "pg 打满",
	})
	if firing != before {
		t.Errorf("并入现有实例不该重复叫人，多发了 %d 次", firing-before)
	}
}

// 一线收 IM + 邮件；研发只在升级时收 IM（不给电话）
func TestRecipientsByKind(t *testing.T) {
	sent := map[string]int{}
	s := &Server{}
	s.notifier = &notify.Dispatcher{
		Sender: &countingSender{onSendCh: func(ch notify.Channel, to notify.Recipient) {
			sent[string(to.Role)+"/"+string(ch)]++
		}},
		Dedup:           newMemDedup(),
		PhoneOnlyOncall: true,
	}

	fake := notify.Event{RootID: "i-1", RootName: "pg", Kind: notify.KindFiring, Severity: "S1"}
	recips := []notify.Recipient{
		{ID: "ops", Role: notify.RoleOncall, Channels: []notify.Channel{notify.ChannelIM, notify.ChannelEmail}},
		{ID: "dev", Role: notify.RoleDev, Channels: []notify.Channel{notify.ChannelIM}},
	}
	_, _ = s.notifier.Dispatch(context.Background(), fake, recips)

	if sent["oncall/im"] != 1 {
		t.Errorf("一线应收 IM，得到 %v", sent)
	}
	if sent["oncall/email"] != 1 {
		t.Errorf("一线应收邮件，得到 %v", sent)
	}
	if sent["dev/im"] != 0 {
		t.Errorf("未升级时研发不该收到，得到 %v", sent)
	}
}

// 重复触发（同实例同接收者）：去重后不再发
func TestDuplicateNotifySuppressed(t *testing.T) {
	count := 0
	s := &Server{}
	s.notifier = &notify.Dispatcher{
		Sender: &countingSender{onSend: func() { count++ }},
		Dedup:  newMemDedup(),
	}
	ev := notify.Event{RootID: "i-1", RootName: "pg", Kind: notify.KindFiring, Severity: "S1"}
	recips := []notify.Recipient{{ID: "ops", Role: notify.RoleOncall, Channels: []notify.Channel{notify.ChannelIM}}}

	_, _ = s.notifier.Dispatch(context.Background(), ev, recips)
	first := count
	_, _ = s.notifier.Dispatch(context.Background(), ev, recips)
	if count != first {
		t.Errorf("同一事件重复分发应被去重，%d → %d", first, count)
	}
}

// 没有 notifier（渠道未配）时不能 panic —— 通知是可选能力
func TestNilNotifierSafe(t *testing.T) {
	s := &Server{}
	s.onIncidentEvent(context.Background(), ticket.IncidentEvent{IncidentID: "i-1", Created: true})
	s.dispatchNotify(context.Background(), notify.Event{RootID: "i-1", Kind: notify.KindFiring})
}

// base URL 为空时不拼链接（模板据此决定不放按钮）
func TestIncidentURL(t *testing.T) {
	s := &Server{}
	if got := s.incidentURL("i-1"); got != "" {
		t.Errorf("未配 base URL 应返回空，得到 %q", got)
	}
	s.cfg.NotifyBaseURL = "https://ops.example.com/"
	want := "https://ops.example.com/#/alert/incidents?inc=i-1"
	if got := s.incidentURL("i-1"); got != want {
		t.Errorf("URL 拼接错误（末尾斜杠应去掉、且必须带 hash 与子页路径）：\n得到 %q\n期望 %q", got, want)
	}
}

// 深链必须落在**前端真实存在的路由**上，否则 nginx try_files 回 index.html、
// Vue Router 匹配不上就落进 catch-all 重定向回「概览」——
// 用户在飞书点「查看故障实例」打开的是首页，通知的入口等于没做。
//
// 断言两条路径必须与 web/src/domains.js 的路由模式一致：
//
//	实例子页  pattern '/alert/:page?'  → /#/alert/incidents?inc=<id>
//	工单详情  pattern '/ticket/:id?'   → /#/ticket/<id>
//
// 曾经写错成 /incidents/<id> 与 /tickets/<id>（段名不对、且没有 #）。
func TestDeepLinksAreHashRoutes(t *testing.T) {
	// 用被公开的两个方法取值，测试不自己拼一遍 URL ——
	// 自己拼的话两边能一起错，测了等于没测。
	inc := &Server{}
	tk := &Server{}
	inc.cfg.NotifyBaseURL = "https://ops.example.com"
	tk.cfg.NotifyBaseURL = "https://ops.example.com"

	gotInc, gotTk := inc.incidentURL("i-1"), tk.ticketURL("t-1")
	if want := "https://ops.example.com/#/alert/incidents?inc=i-1"; gotInc != want {
		t.Errorf("实例深链:\n得到 %q\n期望 %q", gotInc, want)
	}
	if want := "https://ops.example.com/#/ticket/t-1"; gotTk != want {
		t.Errorf("工单深链:\n得到 %q\n期望 %q", gotTk, want)
	}
	// 明确挡住曾经写错的两种拼法
	for _, bad := range []string{"/incidents/", "/tickets/"} {
		if strings.Contains(gotInc, bad) || strings.Contains(gotTk, bad) {
			t.Errorf("深链里出现了 %q —— 前端没有这个路由，点开会落到概览页", bad)
		}
	}
	// hash 路由少了 # 解析不出来
	for _, u := range []string{gotInc, gotTk} {
		if !strings.Contains(u, "/#/") {
			t.Errorf("hash 路由的深链必须含 /#/，得到 %q", u)
		}
	}
}

type countingSender struct {
	onSend   func()
	onSendCh func(notify.Channel, notify.Recipient)
}

func (c *countingSender) Send(_ context.Context, ch notify.Channel, to notify.Recipient, _ notify.Message) error {
	if c.onSend != nil {
		c.onSend()
	}
	if c.onSendCh != nil {
		c.onSendCh(ch, to)
	}
	return nil
}

type memDedup struct{ seen map[string]bool }

func newMemDedup() *memDedup                                       { return &memDedup{seen: map[string]bool{}} }
func (m *memDedup) Seen(_ context.Context, k string) (bool, error) { return m.seen[k], nil }
func (m *memDedup) Mark(_ context.Context, k string) error         { m.seen[k] = true; return nil }
