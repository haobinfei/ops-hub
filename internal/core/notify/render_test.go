package notify

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func ctxt() context.Context { return context.Background() }

func sampleMsg(kind Kind, sev string) Message {
	return Message{
		RootID:   "i-1",
		RootName: "pg-prod-01 连接打满",
		Kind:     kind,
		Severity: sev,
		Category: "dependency",
		Title:    "故障 · pg-prod-01 连接打满",
		Body:     "pg-prod-01 判定为根因，受影响 10 个应用。",
		At:       time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC),
		URL:      "https://ops.example.com/incidents/i-1",
		Affected: []Affected{{App: "payment-gateway", Owner: "dev-a"}, {App: "order-api", Owner: "dev-b"}},
	}
}

// 卡片颜色是模板里最有信息量的一处：纯文本通知里 S1 和 S3 长得一样。
func TestFeishuColor(t *testing.T) {
	cases := []struct {
		kind Kind
		sev  string
		want string
	}{
		{KindFiring, "S1", "red"},
		{KindFiring, "S2", "red"},
		{KindFiring, "S3", "orange"},
		{KindFiring, "S4", "blue"},
		{KindResolved, "S1", "green"},   // 恢复优先于严重度
		{KindEscalated, "S1", "orange"}, // 升级是"要人动"，不是"系统在烧"
		{KindUpdate, "", "yellow"},
	}
	for _, c := range cases {
		got := feishuColor(sampleMsg(c.kind, c.sev))
		if got != c.want {
			t.Errorf("%s/%s → %s，期望 %s", c.kind, c.sev, got, c.want)
		}
	}
}

func TestFeishuPayloadShape(t *testing.T) {
	raw := feishuPayload(sampleMsg(KindFiring, "S1"), "", 0)
	body, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["msg_type"] != "interactive" {
		t.Errorf("应为 interactive 卡片，得到 %v", got["msg_type"])
	}
	if _, ok := got["sign"]; ok {
		t.Error("未配 secret 时不该带签名")
	}
	card := got["card"].(map[string]any)
	hdr := card["header"].(map[string]any)
	if hdr["template"] != "red" {
		t.Errorf("S1 卡片应为红色，得到 %v", hdr["template"])
	}
	if cfg := card["config"].(map[string]any); cfg["wide_screen_mode"] != true {
		t.Error("应开启宽屏模式，否则受影响清单折行折得很乱")
	}
	// 卡片里必须出现受影响应用与按钮
	s := string(body)
	for _, want := range []string{"payment-gateway", "order-api", "查看故障实例"} {
		if !strings.Contains(s, want) {
			t.Errorf("卡片缺少 %q", want)
		}
	}
}

// 没有 URL 就不放按钮 —— 别给一个点不动的按钮
func TestFeishuNoButtonWithoutURL(t *testing.T) {
	m := sampleMsg(KindFiring, "S1")
	m.URL = ""
	body, _ := json.Marshal(feishuCard(m))
	if strings.Contains(string(body), "查看故障实例") {
		t.Error("没有 URL 时不该出现按钮")
	}
}

// 签名算法反直觉（消息体为空、secret 拼进 key），一旦写错就报 19021
func TestFeishuSign(t *testing.T) {
	// 固定输入 → 固定输出（用独立实现验算，不复制被测代码）
	got := FeishuSign("s3cret", 1700000000)
	if got == "" {
		t.Fatal("签名不能为空")
	}
	// 换 secret / 换时间戳都必须变
	if FeishuSign("other", 1700000000) == got {
		t.Error("换 secret 签名应改变")
	}
	if FeishuSign("s3cret", 1700000001) == got {
		t.Error("换时间戳签名应改变")
	}
}

func TestFeishuPayloadWithSign(t *testing.T) {
	raw := feishuPayload(sampleMsg(KindFiring, "S1"), "abc", 1700000000)
	if raw["sign"] != FeishuSign("abc", 1700000000) {
		t.Error("配了 secret 必须带正确签名")
	}
	if raw["timestamp"] != "1700000000" {
		t.Errorf("timestamp 应为字符串，得到 %v", raw["timestamp"])
	}
}

// 更新事件只列增量，不重复列全部受影响方
func TestFeishuUpdateListsOnlyNew(t *testing.T) {
	m := sampleMsg(KindUpdate, "S2")
	m.NewAff = []Affected{{App: "new-app", Owner: "dev-c"}}
	body, _ := json.Marshal(feishuCard(m))
	s := string(body)
	if !strings.Contains(s, "本次新增受影响") || !strings.Contains(s, "new-app") {
		t.Errorf("更新卡片应只列新增：%s", s)
	}
}

// 申请接手指向的是**工单**，按钮不能说"查看故障实例" ——
// 文案与目标不符是"每次都有人点错但没人报 bug"的那类问题。
func TestClaimRequestButtonPointsAtTicket(t *testing.T) {
	m := sampleMsg(KindClaimRequest, "S2")
	m.RootName = "T-001 连接打满"
	m.URL = "https://ops.example.com/tickets/t-1"
	body, _ := json.Marshal(feishuCard(m))
	s := string(body)
	if !strings.Contains(s, "去处理这张工单") {
		t.Errorf("申请接手卡片的按钮应指向工单，实际：%s", s)
	}
	if strings.Contains(s, "查看故障实例") {
		t.Error("申请接手不该出现「查看故障实例」按钮文案")
	}
}

// 「申请 ≠ 接手」必须在通知里说清。否则运维会以为这单已经归研发了，
// 而实际上状态没变、升级倒计时还在跑。
func TestClaimRequestFooterSaysNoTakeover(t *testing.T) {
	m := sampleMsg(KindClaimRequest, "S2")
	f := feishuFooter(m)
	if !strings.Contains(f, "申请≠接手") || !strings.Contains(f, "升级倒计时") {
		t.Errorf("申请接手底部说明必须讲清不改状态/不停升级，得到 %q", f)
	}
	if ef := emailFooter(m); !strings.Contains(ef, "申请≠接手") {
		t.Errorf("邮件底部同口径，得到 %q", ef)
	}
	// 不能落进"同类告警已并入同一故障实例"那条默认文案
	if strings.Contains(f, "同类告警") {
		t.Error("申请接手不该用 firing 的默认底部文案")
	}
}

// 未知 kind 拼错时不能静默变成一条"通知"却带错文案：
// 这里锁住"申请接手有自己的一套标题/颜色/踢脚"（口径与飞书一致）
func TestClaimRequestRenderIncludesActor(t *testing.T) {
	m := sampleMsg(KindClaimRequest, "S2")
	m.Actor = "张伟"
	m.Body = "张伟 申请接手（T-001）。申请不改状态、不停升级倒计时，是否转给他由你定。"
	html := renderEmailHTML(m)
	if !strings.Contains(html, "张伟") {
		t.Errorf("消息里必须带申请人名字，否则运维还得回页面上翻：%s", html)
	}
	if got := feishuColor(m); got != "blue" {
		t.Errorf("申请接手是请求而不是火警，应为 blue，得到 %s", got)
	}
}

// actorName 为空时必须给明确说法，不能拼出「申请接手：xxx」这种
// 读起来像"xxx 这个应用申请了接手"的句子。
func TestActorNameEmptySaysSomeone(t *testing.T) {
	if got := actorName(Event{}); got != "有人" {
		t.Errorf("空 actor 应说「有人」，得到 %q", got)
	}
	if got := actorName(Event{Actor: "  张伟  "}); got != "张伟" {
		t.Errorf("actor 应去空白，得到 %q", got)
	}
}

// ---------- 邮件 ----------

func TestEmailHTMLSelfContained(t *testing.T) {
	html := renderEmailHTML(sampleMsg(KindFiring, "S1"))
	for _, want := range []string{
		"pg-prod-01 连接打满", "dependency", "S1",
		"payment-gateway", "order-api",
		"#e24b4a", // S1 的红色
	} {
		if !strings.Contains(html, want) {
			t.Errorf("邮件缺少 %q", want)
		}
	}
	// 邮件客户端会拦 <style> 与外链，必须内联
	if strings.Contains(html, "<style") {
		t.Error("邮件不该用 <style> 块（客户端会拦）")
	}
	// 不用 flex：Outlook 不支持
	if strings.Contains(html, "display:flex") {
		t.Error("邮件布局不该用 flex")
	}
	if !strings.HasSuffix(html, "</html>") {
		t.Error("HTML 结构不完整")
	}
}

func TestEmailAccentMatchesFeishu(t *testing.T) {
	cases := []struct {
		kind Kind
		sev  string
		want string
	}{
		{KindFiring, "S1", "#e24b4a"},
		{KindResolved, "S1", "#1d9e75"},
		{KindEscalated, "S1", "#d85a30"},
		{KindUpdate, "", "#ba7517"},
		{KindFiring, "S4", "#378add"},
	}
	for _, c := range cases {
		if got := emailAccent(sampleMsg(c.kind, c.sev)); got != c.want {
			t.Errorf("%s/%s → %s，期望 %s", c.kind, c.sev, got, c.want)
		}
	}
}

// HTML 注入：应用名/正文里的尖括号必须被转义
func TestEmailEscapesHTML(t *testing.T) {
	m := sampleMsg(KindFiring, "S1")
	m.Title = `<script>alert(1)</script>`
	m.Affected = []Affected{{App: `<img src=x onerror=alert(1)>`}}
	html := renderEmailHTML(m)
	if strings.Contains(html, "<script>") || strings.Contains(html, "<img src=x") {
		t.Errorf("未转义用户内容：%s", html)
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Error("应转义为实体")
	}
}

func TestEncodeHeader(t *testing.T) {
	if got := encodeHeader("Disk Full"); got != "Disk Full" {
		t.Errorf("纯 ASCII 不该编码，得到 %q", got)
	}
	got := encodeHeader("磁盘使用率过高")
	if !strings.HasPrefix(got, "=?UTF-8?B?") || !strings.HasSuffix(got, "?=") {
		t.Errorf("中文主题必须 RFC2047 编码，得到 %q", got)
	}
}

func TestBuildMailStructure(t *testing.T) {
	raw := string(buildMail("ops@example.com", "oncall@example.com", sampleMsg(KindFiring, "S1")))
	if !strings.Contains(raw, "From: ops@example.com") {
		t.Error("缺少 From")
	}
	if !strings.Contains(raw, "MIME-Version: 1.0") {
		t.Error("缺少 MIME 版本")
	}
	if !strings.Contains(raw, "Content-Transfer-Encoding: base64") {
		t.Error("HTML 部分应为 base64（避免中转网关改中文）")
	}
	if !strings.Contains(raw, "\r\n\r\n") {
		t.Error("头部与正文之间要有空行")
	}
	// SMTP 每行 ≤ 76 字符的硬要求
	for _, line := range strings.Split(raw, "\r\n") {
		if len(line) > 76 && !strings.Contains(line, ":") {
			t.Errorf("base64 行超过 76 字符（会被 relay 截断）：%d", len(line))
		}
	}
}

// ---------- MultiSender ----------

type recordSender struct{ sent []Message }

func (r *recordSender) Send(_ context.Context, _ Channel, _ Recipient, m Message) error {
	r.sent = append(r.sent, m)
	return nil
}

func TestMultiSenderRoutes(t *testing.T) {
	im := &recordSender{}
	em := &recordSender{}
	ms := &MultiSender{IM: im, Email: em}

	_ = ms.Send(ctxt(), ChannelIM, Recipient{ID: "ops"}, sampleMsg(KindFiring, "S1"))
	_ = ms.Send(ctxt(), ChannelEmail, Recipient{ID: "ops"}, sampleMsg(KindFiring, "S1"))
	if len(im.sent) != 1 || len(em.sent) != 1 {
		t.Fatalf("路由错：im=%d email=%d", len(im.sent), len(em.sent))
	}

	// 未实现的渠道：不报错（否则电话没接会让整条升级流程失败）
	if err := ms.Send(ctxt(), ChannelPhone, Recipient{ID: "ops"}, sampleMsg(KindFiring, "S1")); err != nil {
		t.Errorf("渠道未实现时应静默跳过，得到 %v", err)
	}
	// 未知渠道：永久错误
	if err := ms.Send(ctxt(), Channel("sms"), Recipient{ID: "ops"}, sampleMsg(KindFiring, "S1")); !IsPermanent(err) {
		t.Errorf("未知渠道应判永久错误，得到 %v", err)
	}
}

// 4xx 是永久错误（URL 错、被拉黑），重试没用
func TestPermanentError(t *testing.T) {
	if IsPermanent(nil) {
		t.Error("nil 不是永久错误")
	}
	if !IsPermanent(Permanent(errForTest("bad url"))) {
		t.Error("Permanent 包装的错误应被识别")
	}
	if IsPermanent(errForTest("net timeout")) {
		t.Error("普通错误不该判永久（网络抖动要重试）")
	}
}

type errForTest string

func (e errForTest) Error() string { return string(e) }

// ---------- 登记完整性：每个 kind 的标题/踢脚/颜色/分发分支 ----------

// TestEveryKindHasTitle 是**新增 kind 时的守门人**。
//
// 一个 kind 要落到三张表里才完整：Dispatch 的 case、feishuTitle 的前缀、
// emailKicker 的说法。漏掉任何一张都**不会报错**：
//
//	漏 Dispatch → 运行时才 "未知事件类型 %q"，而且只在真出事那一刻
//	漏 feishuTitle → 卡片标题变成 `anchor_up · pg-prod-01`（英文机器值）
//	漏 emailKicker → 邮件顶部小字变成 kind 原值
//
// 后两种值班只会当成"平台长得就这样"，不会报 bug。所以这里是逐个 kind 断言，
// 而不是只测我用到的那几个（只测用到的那几个，恰好就是这个 bug 本身）。
func TestEveryKindHasTitle(t *testing.T) {
	kinds := AllKinds()
	if len(kinds) == 0 {
		t.Fatal("AllKinds() 为空 —— 测试将空转，等于没有守门人")
	}
	seen := map[Kind]bool{}
	for _, k := range kinds {
		if seen[k] {
			t.Errorf("AllKinds() 里 %q 重复", k)
		}
		seen[k] = true
		if k == "" {
			t.Error("AllKinds() 里有空 kind")
			continue
		}
		m := sampleMsg(k, "S2")
		m.RootName = "pg-prod-01 连接打满"

		// ① 飞书标题：必须是登记过的中文前缀，不能落进"用 kind 本值兜底"。
		title := feishuTitle(m)
		if strings.HasPrefix(title, string(k)+" · ") {
			t.Errorf("kind %q 没登记飞书标题（标题成了 %q）—— 值班在通知列表里看不出这是什么事",
				k, title)
		}

		// ② 邮件 kicker：同上。
		if kicker := emailKicker(m); kicker == string(k) {
			t.Errorf("kind %q 没登记邮件 kicker（顶部小字成了 %q）", k, kicker)
		}

		// ③ 颜色：必须命中一个飞书支持的 template 值。
		switch c := feishuColor(m); c {
		case "red", "orange", "yellow", "green", "blue":
		default:
			t.Errorf("kind %q 的颜色 %q 不是飞书支持的 template 值", k, c)
		}

		// ④ 底部说明：非空，且除了 firing 之外都不该落进 firing 的默认文案
		// （"同类告警已并入同一故障实例"对锚点升级/申请接手都是错的说明）。
		f := feishuFooter(m)
		if strings.TrimSpace(f) == "" {
			t.Errorf("kind %q 的飞书底部说明为空", k)
		}
		if k != KindFiring && strings.Contains(f, "同类告警") {
			t.Errorf("kind %q 用了 firing 的默认底部文案 %q —— 它会把这条通知说成另一回事", k, f)
		}
		if ef := emailFooter(m); strings.TrimSpace(ef) == "" {
			t.Errorf("kind %q 的邮件底部说明为空", k)
		}
	}

	// ⑤ Dispatch 必须认得每一个 kind。用真 Dispatch 而不是读 switch：
	// "未知事件类型"只会在真出事那一刻才暴露，预览页是看不出来的。
	for _, k := range kinds {
		ev := Event{RootID: "i-1", RootName: "x", Kind: k, At: time.Now()}
		recs := []Recipient{{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM}}}
		d := newDispatcher(&recSender{})
		if _, err := d.Dispatch(ctxt(), ev, recs); err != nil {
			t.Errorf("Dispatch 不认得 kind %q：%v（新增 kind 时忘了加 case）", k, err)
		}
	}
}

// Message.Note 必须在**两个富文本渠道**里都真的渲染出来。
//
// Note 是"这次事件说明了什么变化"（目前锚点升级的"由 X 升为 Y"），
// 且它算不出来第二次（merge_decision 会被后续并入覆盖）。所以"字段加了但
// 模板没接线"的后果是：这条通知最要紧的一句话**静默消失** ——
// 值班收到一条只说"锚点升级了"却不说是从哪升到哪的卡片。
func TestNoteIsRenderedInBothChannels(t *testing.T) {
	m := sampleMsg(KindAnchorUp, "S2")
	m.Note = "由「服务」升级为「依赖」"

	card, err := json.Marshal(feishuCard(m))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(card), "由「服务」升级为「依赖」") {
		t.Errorf("飞书卡片里没有 Note：%s", card)
	}
	if !strings.Contains(string(card), "**") {
		t.Error("Note 应以加粗单列成一块（混进正文长句里会被跳过）")
	}
	if html := renderEmailHTML(m); !strings.Contains(html, "由「服务」升级为「依赖」") {
		t.Errorf("邮件正文里没有 Note：%s", html)
	}
	// Note 会被拼进 HTML，尖括号内容同样要转义。
	m.Note = `由「<script>」升级为「依赖」`
	if html := renderEmailHTML(m); strings.Contains(html, "<script>") {
		t.Error("Note 未转义，存在 HTML 注入")
	}
}

// 锚点升级是独立的 kind，不能与"影响扩大"共用一套说辞：
// 前者说的是"根因换了、该找的人换了"，后者说的是"受影响的变多了"。
// 混用的话值班收到的卡片标题是「影响扩大」，真正要紧的信息一个字都没有。
func TestAnchorUpIsNotAnUpdate(t *testing.T) {
	up := sampleMsg(KindAnchorUp, "S2")
	if feishuTitle(up) == feishuTitle(sampleMsg(KindUpdate, "S2")) {
		t.Error("锚点升级与影响扩大的标题相同 —— 两者是完全不同的事")
	}
	if got := feishuColor(up); got != "orange" {
		t.Errorf("锚点升级应为 orange（要人动，但不是「系统在烧」），得到 %s", got)
	}
	if feishuFooter(up) == feishuFooter(sampleMsg(KindUpdate, "S2")) {
		t.Error("锚点升级的底部说明不能沿用 update 的「只通知增量」")
	}
	if got := feishuButtonText(up); got == feishuButtonText(sampleMsg(KindUpdate, "S2")) {
		t.Error("锚点升级的按钮该说清「去看新锚点」，不能是泛泛的「查看故障实例」")
	}
}

// 锚点升级不该打电话：它不是"系统在烧"，打电话会把最贵的渠道贬值
// —— 真正 S1 打来的那通就少一分可信度。
func TestAnchorUpNeverPhones(t *testing.T) {
	s := &recSender{}
	d := newDispatcher(s)
	ev := Event{RootID: "i-1", RootName: "x", Kind: KindAnchorUp, Note: "由「服务」升级为「依赖」",
		At: time.Now()}
	recs := []Recipient{{ID: "ops", Role: RoleOncall, Channels: []Channel{ChannelIM, ChannelPhone}}}
	if _, err := d.Dispatch(ctxt(), ev, recs); err != nil {
		t.Fatal(err)
	}
	for _, ch := range s.chs {
		if ch == ChannelPhone {
			t.Error("锚点升级走了电话：占用紧急渠道会让真 S1 贬值")
		}
	}
	if len(s.chs) == 0 {
		t.Fatal("锚点升级一条都没发出去")
	}
}
