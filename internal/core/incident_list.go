package core

// 故障实例列表页的口径（PRD 02 · E1 / US-105 可视化的后半 + PRD 05 待办 #12）。
//
// 之前只有 GET /incidents/{id}（详情），列表接口存在但前端没人用 —— 因为
// 它只返回「有几张工单」这一个数字，看不出"这个实例严不严重、要不要现在管"。
// 列表页真正要回答的是**去哪儿、什么时候**：
//
//	哪个实例最急 → 升级倒计时（未确认 + 快到点）
//	哪个最闹     → 告警数 / 工单数
//	哪个能信     → 锚点层级（cluster 是硬边界，namespace 是弱兜底）
//
// 这些判断放在纯函数里，理由与 feedback.go 相同：口径必须能被反着推回去，
// 而且"筛选参数拼错 → 静默返回空列表"是本项目踩过的坑（空列表看起来像
// "没有故障"，比报错危险得多），所以过滤值要显式校验。

import (
	"strconv"
	"strings"
)

// 实例状态。与 0036 迁移的 CHECK 约束一致（open / resolved / closed）。
const (
	IncidentOpen     = "open"
	IncidentResolved = "resolved"
	IncidentClosed   = "closed"
)

// IncidentStatusFilter 校验 status 查询参数。
//
// 返回 (规范化状态, 是否合法)。空串表示"不过滤"，是合法的。
//
// **非法值必须报错而不是当成不过滤**：`?status=opne` 拼错时，
// 若静默按"不过滤"处理，用户以为自己筛的是"未恢复"，实际拿到全部 ——
// 而列表上闭着眼看不出区别。这类"看起来在工作"的错误最难发现。
func IncidentStatusFilter(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "":
		return "", true
	case IncidentOpen, IncidentResolved, IncidentClosed:
		return s, true
	}
	return "", false
}

// 列表分页上限。列表页一次最多看这么多 —— 故障实例不该有几百个，
// 真到了那个量级，问题不在分页而在合并彻底失效，那时更该看的是准确率。
const (
	IncidentLimitDefault = 100
	IncidentLimitMax     = 500
)

// IncidentLimit 解析 limit= 参数。非法/越界一律回落到默认值而不是报错 ——
// limit 是"显示多少条"，与 status 不同：它不影响"看到了什么范围的事"，
// 只影响一页多长。为它报错会让人在翻页时莫名其妙地失败。
//
// 但**必须夹上限**：不夹的话 ?limit=100000000 会让数据库和前端一起卡死。
func IncidentLimit(raw string) int {
	if strings.TrimSpace(raw) == "" {
		return IncidentLimitDefault
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return IncidentLimitDefault
	}
	if n > IncidentLimitMax {
		return IncidentLimitMax
	}
	return n
}

// AnchorLabel 把锚点层级翻成"这个实例的定位有多硬"。
//
// 为什么要在列表上显式说：锚点是 namespace 时是**弱兜底**（"同 namespace
// 就算同故障"最容易误判），而层级是 cluster 时几乎不会误并。
// 列表页把两者一视同仁的话，值班看不出哪条需要多留个心眼 ——
// 这正是低置信合并（US-703 的 low_confidence）在列表上的可见化。
//
// 返回 (显示名, 是否弱兜底)。
func AnchorLabel(level string) (string, bool) {
	switch strings.TrimSpace(level) {
	case "cluster":
		return "集群", false
	case "node":
		return "节点", false
	case "service":
		return "服务", false
	case "namespace":
		return "命名空间（弱）", true
	case "dep":
		return "共享依赖", false
	case "":
		// 空锚点 = 建的时候没拿到任何维度。**必须说出来**，
		// 不能显示成空白 —— 空白看起来像"没问题"，实际是"没依据"。
		return "无锚点", true
	}
	return level, true
}

// IncidentRow 是列表页的一行（供纯函数排序/摘要，字段名与 JSON 一致）。
type IncidentRow struct {
	ID          string
	AnchorLevel string
	AlertCount  int
	TicketCount int
	FiringCount int
	Severity    string
	Acked       bool
	Escalated   bool
	// Remaining 是距离升级还剩多少秒。
	//
	// ⚠️ 0 有**两种**含义，光看它无法判断"是不是马上要被升级"：
	//   - 真的到期了（倒计时跑完）—— 急
	//   - 这个级别根本不升级（After=0，如 S3）—— 不急
	//   - 已确认 / 已升级 —— 不急
	// escalationView 把这三种都归一成 0，所以判急必须**同时**看
	// EscalationAfterMin，否则 S3 未确认实例会被误判成"需处理"，
	// 列表顶部堆满永远不会升级的实例，真急的被挤到下面。
	Remaining          int
	EscalationAfterMin int // 该级别"多久没确认就升级"（0 = 不升级）
}

// Urgent 判断这个实例是否"现在就该看"。
//
// 两种算急：已经升级了（说明没人在管）、升级倒计时已到（马上要升级）。
// **没有任何一条判据是"告警数多"** —— 那个数字大可能只是同一个探针刷得勤，
// 值班应该先看责任而不是看噪音量。
func (r IncidentRow) Urgent() bool {
	if r.Escalated {
		return true
	}
	// EscalationAfterMin > 0 是前提：该级别压根不升级时，倒计时永远是 0，
	// 那不是"马上要升级"而是"永远不会升级"。
	if r.EscalationAfterMin > 0 && !r.Acked && r.Remaining <= 0 && r.Severity != "" {
		return true
	}
	return false
}

// SortIncidents 按"该先看哪个"排序。
//
// 顺序：急的在前 → 告警多的在前 → 最近更新的在前。
// 与 tickets 列表的排序理由一致：值班打开页面第一眼看到的东西，
// 应该就是最该处理的那个。
//
// 排序是就地修改入参（调用方传的是自己刚构造的切片），返回同一个切片便于链式。
func SortIncidents(rows []IncidentRow) []IncidentRow {
	// 用插入排序而不是 sort.Slice：一是稳定，二是这里 N 很小（≤500），
	// 三是 sort.Slice 的 less 里写多级比较很容易把顺序写反 ——
	// 已经见过一次"先比时间再比严重度"把急件排到后面。
	for i := 1; i < len(rows); i++ {
		cur := rows[i]
		j := i - 1
		for j >= 0 && lessIncident(cur, rows[j]) {
			rows[j+1] = rows[j]
			j--
		}
		rows[j+1] = cur
	}
	return rows
}

// lessIncident 返回 a 是否应排在 b 前面。
func lessIncident(a, b IncidentRow) bool {
	if au, bu := a.Urgent(), b.Urgent(); au != bu {
		return au // 急的在前
	}
	if a.AlertCount != b.AlertCount {
		return a.AlertCount > b.AlertCount
	}
	// 告警数相同：有工单在响的在前（说明还在持续，不是历史堆积）
	if a.FiringCount != b.FiringCount {
		return a.FiringCount > b.FiringCount
	}
	return a.ID < b.ID // 兜底稳定
}

// IncidentSummary 是列表页顶部的一句话摘要。
//
// 写成纯函数是因为"3 个实例、其中 1 个已升级"这种话容易被各处
// 各写一遍，然后其中一处忘了算已升级的，页面自相矛盾。
type IncidentSummary struct {
	Total     int `json:"total"`
	Open      int `json:"open"`
	Escalated int `json:"escalated"`
	Unacked   int `json:"unacked"`
	LowConf   int `json:"low_confidence"` // 锚点是弱兜底的实例数
}

// SummarizeIncidents 统计摘要。
//
// 注意 Open 与 Escalated 可以重叠（已升级的必然是 open 的），
// 这里刻意**不做互斥**：三个数各自回答不同问题，硬凑成互斥的
// 分类反而要在页面上解释"为什么加起来不等于总数"。
func SummarizeIncidents(rows []IncidentRow, statuses map[string]string) IncidentSummary {
	var s IncidentSummary
	for _, r := range rows {
		s.Total++
		if statuses[r.ID] == IncidentOpen {
			s.Open++
		}
		if r.Escalated {
			s.Escalated++
		}
		if !r.Acked && statuses[r.ID] == IncidentOpen {
			s.Unacked++
		}
		if _, weak := AnchorLabel(r.AnchorLevel); weak {
			s.LowConf++
		}
	}
	return s
}
