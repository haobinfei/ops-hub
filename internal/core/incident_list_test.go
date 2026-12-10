package core

import "testing"

// ---- status 过滤：非法值必须报错，不能静默当成不过滤 ----

func TestIncidentStatusFilterValid(t *testing.T) {
	cases := map[string]string{
		"":          "",
		"open":      "open",
		"OPEN":      "open", // 大小写不敏感
		" resolved": "resolved",
		"closed":    "closed",
		"Closed  ":  "closed",
	}
	for in, want := range cases {
		got, ok := IncidentStatusFilter(in)
		if !ok {
			t.Fatalf("%q 应当是合法值", in)
		}
		if got != want {
			t.Fatalf("IncidentStatusFilter(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestIncidentStatusFilterRejectsTypo(t *testing.T) {
	// 这一条是核心：拼错时必须报错。
	// 若静默按"不过滤"处理，用户以为筛的是"未恢复"、实际拿到全部，
	// 而列表上闭着眼看不出区别 —— 这类错误最难发现。
	for _, bad := range []string{"opne", "opened", "active", "resovled", "all", "1"} {
		if _, ok := IncidentStatusFilter(bad); ok {
			t.Fatalf("%q 不该被判为合法（静默当成不过滤会让筛选假装在工作）", bad)
		}
	}
}

// ---- limit：非法回落到默认，但必须夹上限 ----

func TestIncidentLimit(t *testing.T) {
	if got := IncidentLimit(""); got != IncidentLimitDefault {
		t.Fatalf("空值应回落到默认 %d，得到 %d", IncidentLimitDefault, got)
	}
	if got := IncidentLimit("20"); got != 20 {
		t.Fatalf("合法值应原样，得到 %d", got)
	}
	// 非法与负数回落（limit 是"显示多少条"，为它报错会让人翻页时莫名失败）
	for _, bad := range []string{"abc", "0", "-5", " ", "1e3"} {
		if got := IncidentLimit(bad); got != IncidentLimitDefault {
			t.Fatalf("%q 应回落到默认，得到 %d", bad, got)
		}
	}
	// 越界必须夹住：不夹的话 ?limit=100000000 会让数据库和前端一起卡死
	if got := IncidentLimit("100000000"); got != IncidentLimitMax {
		t.Fatalf("超大值应夹到 %d，得到 %d", IncidentLimitMax, got)
	}
	if got := IncidentLimit("501"); got != IncidentLimitMax {
		t.Fatalf("超过上限应夹住，得到 %d", got)
	}
	if got := IncidentLimit("500"); got != 500 {
		t.Fatalf("恰好等于上限应通过，得到 %d", got)
	}
}

// ---- 锚点标签：弱兜底与"无锚点"都必须显式说出来 ----

func TestAnchorLabel(t *testing.T) {
	strong := []string{"cluster", "node", "service", "dep"}
	for _, lv := range strong {
		name, weak := AnchorLabel(lv)
		if name == "" {
			t.Fatalf("%q 必须有显示名，空白看起来像没问题", lv)
		}
		if weak {
			t.Fatalf("%q 是硬边界，不该被判为弱兜底", lv)
		}
	}
	// namespace 是弱兜底：最容易"同 namespace 就当同故障"
	if name, weak := AnchorLabel("namespace"); !weak || name == "" {
		t.Fatalf("namespace 必须标为弱兜底，得到 name=%q weak=%v", name, weak)
	}
	// 空锚点 = 建的时候没拿到任何维度。**必须说出来**，
	// 不能显示成空白 —— 空白看起来像"没问题"，实际是"没依据"。
	if name, weak := AnchorLabel(""); name == "" || !weak {
		t.Fatalf("空锚点应有明确的显示名且算弱，得到 name=%q weak=%v", name, weak)
	}
	// 未知层级原样返回，但按弱处理（宁可多提醒）
	if name, weak := AnchorLabel("pod"); name != "pod" || !weak {
		t.Fatalf("未知层级应原样返回并按弱处理，得到 name=%q weak=%v", name, weak)
	}
}

// ---- 排序：该先看哪个 ----

func TestSortIncidentsUrgentFirst(t *testing.T) {
	// calm 告警最多，但 escalated 的必须排在它前面 ——
	// 值班第一眼该看到的是"没人在管"，不是"最吵的"
	rows := []IncidentRow{
		{ID: "calm", AlertCount: 100, Acked: true, Severity: "S3"},
		{ID: "esc", AlertCount: 1, Escalated: true, Severity: "S1"},
		{ID: "mid", AlertCount: 50, Acked: true, Severity: "S2"},
	}
	SortIncidents(rows)
	if rows[0].ID != "esc" {
		t.Fatalf("已升级的实例必须排第一，得到 %q（顺序 %v）", rows[0].ID, ids(rows))
	}
	// 剩下的按告警数降序
	if rows[1].ID != "calm" || rows[2].ID != "mid" {
		t.Fatalf("其余按告警数降序，得到 %v", ids(rows))
	}
}

func TestSortIncidentsOverdueCountsAsUrgent(t *testing.T) {
	// 未确认 + 倒计时已到（Remaining<=0）= 马上要升级 → 算急
	rows := []IncidentRow{
		{ID: "quiet", AlertCount: 10, Acked: true, Severity: "S2"},
		{ID: "due", AlertCount: 1, Acked: false, Remaining: 0, Severity: "S1", EscalationAfterMin: 5},
	}
	SortIncidents(rows)
	if rows[0].ID != "due" {
		t.Fatalf("升级倒计时已到期的应算急，得到 %v", ids(rows))
	}
}

func TestSortIncidentsNoEscalationPolicyIsNotUrgent(t *testing.T) {
	// ⚠️ 这是收尾时抓到的真实缺陷：
	// escalationView 在某级别"不升级"（After=0，如 S3）时会把 Remaining 强制成 0，
	// 与"倒计时跑完"完全同形。只看 Remaining<=0 的话，所有 S3 未确认实例
	// 都会被判成"需处理"，列表顶部堆满**永远不会升级**的实例，
	// 真急的（S1 快到期）反而被挤到下面 —— 页面看起来排好了，实际排反了。
	rows := []IncidentRow{
		{ID: "s3-not-escalating", AlertCount: 1, Acked: false, Remaining: 0, Severity: "S3", EscalationAfterMin: 0},
		{ID: "s1-due", AlertCount: 1, Acked: false, Remaining: 0, Severity: "S1", EscalationAfterMin: 5},
	}
	SortIncidents(rows)
	if rows[0].ID != "s1-due" {
		t.Fatalf("永不升级的级别不该被判急，得到 %v", ids(rows))
	}
	// 单独确认：S3 那条的 Urgent() 必须是 false
	if rows[1].Urgent() {
		t.Fatalf("After=0 的级别（AfterMinutes=0）不该算急")
	}
}

func TestSortIncidentsNotUrgentWhenAcked(t *testing.T) {
	// 已确认接手 → 即使 Remaining<=0 也不急（升级判据就是"未确认"）
	rows := []IncidentRow{
		{ID: "big", AlertCount: 99, Acked: true, Severity: "S2"},
		{ID: "acked", AlertCount: 1, Acked: true, Remaining: 0, Severity: "S1", EscalationAfterMin: 5},
	}
	SortIncidents(rows)
	if rows[0].ID != "big" {
		t.Fatalf("已确认的不该因倒计时到期被判急，得到 %v", ids(rows))
	}
}

func TestSortIncidentsNoSeverityIsNotUrgent(t *testing.T) {
	// 没有严重度的实例（还没算出 severity）不该被当成"马上升级" ——
	// 否则一个空实例会一直排在列表最前面，把真急的挤下去
	rows := []IncidentRow{
		{ID: "real", AlertCount: 5, Acked: false, Remaining: 100, Severity: "S1"},
		{ID: "nosev", AlertCount: 1, Acked: false, Remaining: 0, Severity: ""},
	}
	SortIncidents(rows)
	if rows[0].ID != "real" {
		t.Fatalf("无严重度的不该被判急，得到 %v", ids(rows))
	}
}

func TestSortIncidentsAlertCountBeatsFiringCount(t *testing.T) {
	// 主键是告警数，"有工单在响"只是告警数相同时的次级判据。
	// 这两条顺序写反的话，一个响了 1 条的实例会排到告警 80 条的前面 ——
	// 列表上看起来仍然"排好了"，只有在真实数据里才露馅。
	rows := []IncidentRow{
		{ID: "wide", AlertCount: 80, FiringCount: 0, Acked: true, Severity: "S2"},
		{ID: "loud-now", AlertCount: 1, FiringCount: 3, Acked: true, Severity: "S2"},
	}
	SortIncidents(rows)
	if rows[0].ID != "wide" {
		t.Fatalf("告警多的应排前（告警数优先于在响数），得到 %v", ids(rows))
	}
	// 告警数相同时，才看"还在响"的
	tie := []IncidentRow{
		{ID: "quiet", AlertCount: 10, FiringCount: 0, Acked: true},
		{ID: "firing", AlertCount: 10, FiringCount: 2, Acked: true},
	}
	SortIncidents(tie)
	if tie[0].ID != "firing" {
		t.Fatalf("告警数相同时，还在响的应排前，得到 %v", ids(tie))
	}
}

func TestSortIncidentsStableOnTie(t *testing.T) {
	// 全等时按 ID 兜底，保证同样的输入两次渲染顺序一致
	rows := []IncidentRow{
		{ID: "b", AlertCount: 3, Acked: true},
		{ID: "a", AlertCount: 3, Acked: true},
	}
	SortIncidents(rows)
	if rows[0].ID != "a" || rows[1].ID != "b" {
		t.Fatalf("同分应按 ID 稳定排序，得到 %v", ids(rows))
	}
	// 再排一次结果不变（幂等）
	SortIncidents(rows)
	if rows[0].ID != "a" {
		t.Fatalf("排序应幂等，得到 %v", ids(rows))
	}
}

func TestSortIncidentsEmpty(t *testing.T) {
	if got := SortIncidents(nil); len(got) != 0 {
		t.Fatalf("空输入应安全返回，得到 %v", got)
	}
	if got := SortIncidents([]IncidentRow{}); len(got) != 0 {
		t.Fatalf("空切片应安全返回，得到 %v", got)
	}
}

// ---- 摘要 ----

func TestSummarizeIncidents(t *testing.T) {
	rows := []IncidentRow{
		{ID: "i1", AnchorLevel: "cluster", Escalated: true, Acked: true},
		{ID: "i2", AnchorLevel: "namespace", Acked: false},
		{ID: "i3", AnchorLevel: "", Acked: false},
	}
	statuses := map[string]string{"i1": IncidentOpen, "i2": IncidentOpen, "i3": IncidentClosed}
	s := SummarizeIncidents(rows, statuses)
	if s.Total != 3 {
		t.Fatalf("Total 应为 3，得到 %d", s.Total)
	}
	if s.Open != 2 {
		t.Fatalf("Open 应为 2，得到 %d", s.Open)
	}
	if s.Escalated != 1 {
		t.Fatalf("Escalated 应为 1，得到 %d", s.Escalated)
	}
	// 未确认且还是 open 的才数：i2 是（i3 已 closed 不算，i1 已确认不算）
	if s.Unacked != 1 {
		t.Fatalf("Unacked 应为 1，得到 %d", s.Unacked)
	}
	// namespace 与空锚点都算弱兜底
	if s.LowConf != 2 {
		t.Fatalf("低置信应为 2，得到 %d", s.LowConf)
	}
}

func TestSummarizeIncidentsEmpty(t *testing.T) {
	s := SummarizeIncidents(nil, nil)
	if s.Total != 0 || s.Open != 0 || s.Escalated != 0 {
		t.Fatalf("空输入应全零，得到 %+v", s)
	}
}

func ids(rows []IncidentRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}
