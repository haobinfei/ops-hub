package core

import (
	"strings"
	"testing"

	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

// ---- 类别中文名：唯一来源，未知 id 不许吞掉 ----

func TestFaultClassLabel(t *testing.T) {
	cases := map[string]string{
		"node":       "节点",
		"k8s":        "控制面",
		"dependency": "依赖",
		"service":    "服务",
		"traffic":    "流量与容量",
		"":           "",
	}
	for in, want := range cases {
		if got := FaultClassLabel(in); got != want {
			t.Fatalf("FaultClassLabel(%q) = %q，期望 %q", in, got, want)
		}
	}
	// 未知 id 原样返回 —— 显示成空白会让人以为"没类别"，
	// 实际是"有类别但我们不认识"。这两件事必须区分得出来。
	if got := FaultClassLabel("mystery"); got != "mystery" {
		t.Fatalf("未知类别应原样返回，得到 %q", got)
	}
	// 带空白的输入应当被修掉，不然列表上会出现 " 节点"
	if got := FaultClassLabel("  node "); got != "节点" {
		t.Fatalf("应忽略首尾空白，得到 %q", got)
	}
}

// ---- 实例标题：必须永远非空 ----

func TestInstanceTitleNeverEmpty(t *testing.T) {
	// 全部为空（历史单 / 没判定出任何东西）——标题仍要有字，
	// 否则列表上是一个没有文字的徽标，比不显示更糟。
	got := InstanceTitle("", "", nil)
	if got == "" {
		t.Fatalf("标题不能为空")
	}
	if !strings.Contains(got, "未判定类别") {
		t.Fatalf("没判定出类别时必须显式说出来，得到 %q", got)
	}
}

func TestInstanceTitleUsesStrongestDim(t *testing.T) {
	// cluster 比 namespace 硬（PRD 02 §0 #3），必须优先显示 cluster
	dims := map[string]string{"cluster": "prod-1", "namespace": "kube-system"}
	got := InstanceTitle("node", "namespace", dims)
	if !strings.Contains(got, "prod-1") {
		t.Fatalf("应先取 cluster（硬边界），得到 %q", got)
	}
	if strings.Contains(got, "kube-system") {
		t.Fatalf("不该取 namespace，得到 %q", got)
	}
	// 只有弱维度时就用弱的，但有字
	got2 := InstanceTitle("service", "", map[string]string{"namespace": "ns-a"})
	if !strings.Contains(got2, "ns-a") {
		t.Fatalf("只有 namespace 时应当用它，得到 %q", got2)
	}
}

func TestInstanceTitleSaysWhyNoDim(t *testing.T) {
	// 有类别但没有任何维度：不能只显示类别就完事 ——
	// 要说明"为什么它没有位置信息"（锚点是空的），否则看着像丢数据。
	got := InstanceTitle("k8s", "", nil)
	if !strings.Contains(got, "无维度") {
		t.Fatalf("无维度时必须说出来，得到 %q", got)
	}
	// 带锚点层级时把层级也算进去（表达"为什么没维度"）
	got2 := InstanceTitle("k8s", "namespace", nil)
	if !strings.Contains(got2, "命名空间") {
		t.Fatalf("应带出锚点层级名，得到 %q", got2)
	}
}

// ---- 徽标 Label：先说完在不在，再说还有没有别的单 ----

func TestBadgeLabelOrderStatusThenSiblings(t *testing.T) {
	b := NewIncidentBadge("i1", "T", "node", IncidentOpen, 2, "S1")
	parts := strings.Split(b.Label, " · ")
	if len(parts) != 2 {
		t.Fatalf("应有状态与兄弟单两段，得到 %q", b.Label)
	}
	if parts[0] != "S1 在响" {
		t.Fatalf("第一段应是状态（值班最关心故障结没结束），得到 %q", parts[0])
	}
	if parts[1] != "另有 2 张单" {
		t.Fatalf("第二段应是兄弟单数，得到 %q", parts[1])
	}
}

func TestBadgeLabelSiblingCountExcludesSelf(t *testing.T) {
	// SiblingCount 不含本单：0 时**不显示**"另有 0 张单" ——
	// 那是一句噪音，而且会让人以为"还有其他单但数不出来"。
	b := NewIncidentBadge("i1", "T", "node", IncidentOpen, 0, "S2")
	if strings.Contains(b.Label, "张单") {
		t.Fatalf("没有兄弟单时不该提张数，得到 %q", b.Label)
	}
}

func TestBadgeLabelResolvedNotSaidAsStillFiring(t *testing.T) {
	// 已恢复的实例不能显示成"在响" —— 那会让值班去处置一个已经好的故障
	b := NewIncidentBadge("i1", "T", "node", IncidentResolved, 1, "S1")
	if strings.Contains(b.Label, "在响") {
		t.Fatalf("已恢复的实例不该说在响，得到 %q", b.Label)
	}
	if !strings.Contains(b.Label, "已恢复") {
		t.Fatalf("应明确说已恢复，得到 %q", b.Label)
	}
}

func TestBadgeLabelClosedDistinctFromResolved(t *testing.T) {
	// closed（被拆空后收口）与 resolved（自己好了）是两件事 ——
	// 合并成一个说法会让"这实例被人工拆过"这件事在列表上消失
	closed := NewIncidentBadge("i1", "T", "node", IncidentClosed, 0, "")
	resolved := NewIncidentBadge("i2", "T", "node", IncidentResolved, 0, "")
	if closed.Label == resolved.Label {
		t.Fatalf("closed 与 resolved 不该是同一句话，得到 %q / %q", closed.Label, resolved.Label)
	}
	if !strings.Contains(closed.Label, "已收口") {
		t.Fatalf("closed 应说已收口，得到 %q", closed.Label)
	}
}

func TestBadgeLabelOpenWithoutFiringSeverity(t *testing.T) {
	// open 但没有任何在响的单（都被 ack/结束了）：说"进行中"，
	// 不能说"在响"（没有在响的），也不能什么都不说（看着像丢失状态）
	b := NewIncidentBadge("i1", "T", "node", IncidentOpen, 0, "")
	if b.Label != "进行中" {
		t.Fatalf("open 且没有在响级别时应说进行中，得到 %q", b.Label)
	}
}

func TestBadgeLabelUnknownStatusStaysSilent(t *testing.T) {
	// 未知状态：**不编**一个看起来像结论的词。
	// 返回空串，前端不渲染那句话 —— 空着看得到异常，编一个词就看不到了。
	b := NewIncidentBadge("i1", "T", "node", "weird", 0, "")
	if b.Label != "" {
		t.Fatalf("未知状态不该编造说明，得到 %q", b.Label)
	}
}

func TestBadgeCarriesClassLabel(t *testing.T) {
	// ClassLabel 也必须下发：前端不再自己维护一张中文名表（PRD 02 §0 #11）
	b := NewIncidentBadge("i1", "T", "dependency", IncidentOpen, 0, "")
	if b.ClassLabel != "依赖" {
		t.Fatalf("应当下发类别中文名，得到 %q", b.ClassLabel)
	}
}

// ---- badgeFrom：SQL 计数含本单，兄弟单数必须减 1 ----

func TestBadgeFromSiblingCountSubtractsSelf(t *testing.T) {
	// ⚠️ 收尾 bug 注入抓到的盲区：把 `-1` 去掉时没有任何测试变红。
	// SQL 那边 count 的是实例下**全部**工单（含本单），徽标要的是"还有别的单"。
	// 不减 1 的话，只有本单一张的实例会显示「另有 1 张单」——
	// 人会去找那张不存在的单，而且是完全没头绪地找。
	// 3 张单的实例：本单之外还有 2 张
	b := badgeFrom("i1", incidentBadgeInfo{Class: "node", Status: IncidentOpen, TicketCount: 3, Severity: "S1"})
	if !strings.Contains(b.Label, "另有 2 张单") {
		t.Fatalf("3 张单的实例应显示「另有 2 张单」，得到 %q", b.Label)
	}
	// 只有本单一张：不许出现"另有 N 张单"
	one := badgeFrom("i2", incidentBadgeInfo{Class: "node", Status: IncidentOpen, TicketCount: 1, Severity: "S1"})
	if strings.Contains(one.Label, "张单") {
		t.Fatalf("只有本单时不该提兄弟单，得到 %q", one.Label)
	}
}

func TestBadgeFromClampsNegativeSibling(t *testing.T) {
	// 异常数据：有单指向该实例，但实例下查不到任何单（TicketCount=0）。
	// 必须夹到 0，不能显示成「另有 -1 张单」——那看着像系统坏了，
	// 而它其实只表示"归属数据暂时对不上"。
	b := badgeFrom("i1", incidentBadgeInfo{Class: "node", Status: IncidentOpen, TicketCount: 0, Severity: "S2"})
	if strings.Contains(b.Label, "-1") {
		t.Fatalf("兄弟单数不该出现负数，得到 %q", b.Label)
	}
	if strings.Contains(b.Label, "张单") {
		t.Fatalf("夹到 0 后不该提兄弟单，得到 %q", b.Label)
	}
	if b.Label != "S2 在响" {
		t.Fatalf("应仍保留状态说明，得到 %q", b.Label)
	}
}

func TestBadgeFromBuildsTitleFromDims(t *testing.T) {
	// 徽标的 title 应当从类别 + 最强维度拼出来（点上去能看到"是哪个集群"）
	b := badgeFrom("i1", incidentBadgeInfo{
		Class: "node", AnchorLevel: "cluster",
		Dims:   map[string]string{"cluster": "prod-1"},
		Status: IncidentOpen, TicketCount: 2, Severity: "S1",
	})
	if !strings.Contains(b.Title, "prod-1") {
		t.Fatalf("title 应带出维度，得到 %q", b.Title)
	}
}

// ---- withIncidentBadges：挂载与"无归属"的处理 ----

func TestWithIncidentBadgesAttachesOnlyWhenIDPresent(t *testing.T) {
	// 人工建的单、迁移的历史单没有 incident_id —— 不该被硬塞一个徽标，
	// 否则列表上会显示一个指向不存在的实例的块。
	list := []*ticket.Ticket{
		{ID: "t1", IncidentID: "i1"},
		{ID: "t2", IncidentID: ""},
		{ID: "t3", IncidentID: "i-missing"}, // id 有但查不到（实例被清理）
	}
	badges := map[string]IncidentBadge{
		"i1": NewIncidentBadge("i1", "T", "node", IncidentOpen, 0, "S1"),
	}
	rows := withIncidentBadges(list, badges)
	if len(rows) != 3 {
		t.Fatalf("行数不该变，得到 %d", len(rows))
	}
	if rows[0].Incident == nil {
		t.Fatalf("有 incident_id 且有徽标时应当挂上")
	}
	if rows[1].Incident != nil {
		t.Fatalf("没有 incident_id 时不该挂徽标")
	}
	if rows[2].Incident != nil {
		t.Fatalf("查不到实例时不该挂一个空徽标")
	}
	// 原字段必须还在（内嵌是把字段平铺进 JSON 的前提）
	if rows[0].ID != "t1" {
		t.Fatalf("内嵌应保留原工单字段，得到 %q", rows[0].ID)
	}
}

func TestWithIncidentBadgesHandlesEmptyInput(t *testing.T) {
	// 空列表 / 空徽标都要安全（工单列表为空是常态，不是错误）
	rows := withIncidentBadges(nil, nil)
	if len(rows) != 0 {
		t.Fatalf("空输入应返回空切片，得到 %d 行", len(rows))
	}
	if got := withIncidentBadges(nil, map[string]IncidentBadge{"i1": {}}); len(got) != 0 {
		t.Fatalf("空列表配非空徽标应返回空，得到 %d 行", len(got))
	}
}

func TestWithIncidentBadgesCopiesPerRow(t *testing.T) {
	// 每行拿到的必须是自己那一份副本：若共用同一个指针，
	// 将来任何一处按行改写都会串到所有同实例的行上。
	shared := NewIncidentBadge("i1", "T", "node", IncidentOpen, 0, "S1")
	list := []*ticket.Ticket{{ID: "t1", IncidentID: "i1"}, {ID: "t2", IncidentID: "i1"}}
	rows := withIncidentBadges(list, map[string]IncidentBadge{"i1": shared})
	if rows[0].Incident == rows[1].Incident {
		t.Fatalf("同实例的不同行不该共用同一个徽标指针")
	}
}
