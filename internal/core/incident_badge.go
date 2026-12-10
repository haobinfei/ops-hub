package core

// 工单列表上的「故障实例」徽标（PRD 05 #13：工单页显示 incident）。
//
// 之前只有工单详情页有「关联故障」块，列表上没有 —— 值班扫一屏时看不出
// "这几张单其实是同一次故障"，于是把它们当成三件事分别处置。
// 列表徽标要回答的是：**这张单属于哪一次故障、那次故障还在不在、重不重**。
//
// 口径放在纯函数里，理由与 incident_list.go / feedback.go 相同：
// ① 前后端各写一份一定漂移（12-10 刚踩过一次，见 PRD 02 §0 #11）；
// ② "同一实例有几张单"这种话写错了在页面上看不出来（不是报错，是数字悄悄不对）。

import (
	"strconv"
	"strings"
)

// FaultClassLabel 把故障类别 id 翻成中文名。
//
// **这里是唯一的来源**：此前 Alert.vue 与 Tickets.vue 各自硬编码了一张
// FAULT_CLASS 表，新增一个类别就得记得改两处，漏一处就出现
// "同一个类别在两个页面叫法不同"。改成后端下发，前端只管显示。
//
// 未知 id 原样返回（不猜、不吞）：显示成空白的话，人以为"没类别"，
// 实际是"有这个类别但我们不认识"——这两件事完全不同。
func FaultClassLabel(id string) string {
	switch strings.TrimSpace(id) {
	case "node":
		return "节点"
	case "k8s":
		return "控制面"
	case "dependency":
		return "依赖"
	case "service":
		return "服务"
	case "traffic":
		return "流量与容量"
	case "":
		// 空 = 归并时没判定出类别（或历史单没有归属）。
		// 必须是一个**看得见**的词，不能是空字符串 —— 留白看起来像加载失败。
		return ""
	}
	return strings.TrimSpace(id)
}

// IncidentBadge 是列表行上的实例徽标。
//
// 字段都是"已经想清楚了的结论"，前端不再二次判断 —— 同 PRD 02 §0 #11。
type IncidentBadge struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// ClassLabel 是类别中文名（FaultClassLabel 的结果）。
	ClassLabel string `json:"class_label"`
	// Status 是实例当前状态：open / resolved / closed。
	Status string `json:"status"`
	// SiblingCount 是**除本单之外**同实例的工单数。
	//
	// 故意不含本单：徽标要表达的是"还有别的单"，与人看"这次故障有几张单"
	// 的口径不同。若含本单，1 张单的实例和 3 张单的实例要让人做减法才知道区别。
	SiblingCount int `json:"sibling_count"`
	// Severity 是实例下仍在响的工单里最严重的级别（空 = 没有在响的）。
	Severity string `json:"severity,omitempty"`
	// Label 是给人看的一句话，由后端拼好。
	//
	// 不在前端拼是因为拼法牵涉"有没有兄弟单""响没响"两处判断，
	// 前端拼迟早出现"1 张单却写还有其他单"。
	Label string `json:"label"`
}

// InstanceTitle 是实例的显示标题。
//
// 实例本身没有 title 字段（它的"名字"是类别 + 维度构成的合并键），
// 所以从类别与维度拼一个。**必须兜底**：维度全空时拼出来会是空串，
// 列表上就是一个没有文字的徽标，比不显示更糟。
func InstanceTitle(class, anchorLevel string, dims map[string]string) string {
	cls := FaultClassLabel(class)
	if cls == "" {
		cls = "未判定类别"
	}
	// 取一个最有辨识度的维度做后缀：cluster > node > service > namespace。
	// 顺序与 PRD 02 §0 #3 的维度硬到弱一致 —— 先写硬边界，人一眼知道在哪。
	var tail string
	for _, k := range []string{"cluster", "node", "service", "namespace"} {
		if v := strings.TrimSpace(dims[k]); v != "" {
			tail = v
			break
		}
	}
	if tail == "" {
		// 没有任何维度：把锚点层级说出来，至少表达"为什么它没有位置信息"。
		if lbl, _ := AnchorLabel(anchorLevel); lbl != "" {
			return cls + "（" + lbl + "无维度）"
		}
		return cls
	}
	return cls + " · " + tail
}

// NewIncidentBadge 组装徽标（Label 在这里定稿，前端只显示）。
func NewIncidentBadge(id, title, class, status string, siblingCount int, severity string) IncidentBadge {
	b := IncidentBadge{
		ID: id, Title: title, ClassLabel: FaultClassLabel(class),
		Status: status, SiblingCount: siblingCount, Severity: severity,
	}
	b.Label = badgeLabel(siblingCount, status, severity)
	return b
}

// badgeLabel 是徽标右侧那句话。
//
// 顺序有意如此：**先说完还在不在，再说还有没有别的单**。
// 值班扫列表时最关心"这次故障结束了吗"，而不是"有几张单"。
func badgeLabel(siblingCount int, status, severity string) string {
	var parts []string
	switch status {
	case IncidentOpen:
		if severity != "" {
			parts = append(parts, severity+" 在响")
		} else {
			parts = append(parts, "进行中")
		}
	case IncidentResolved:
		parts = append(parts, "已恢复")
	case IncidentClosed:
		// closed = 被拆空后收口。与 resolved 不同，它表示"这次故障散了"。
		parts = append(parts, "已收口")
	}
	if siblingCount > 0 {
		parts = append(parts, "另有 "+strconv.Itoa(siblingCount)+" 张单")
	}
	if len(parts) == 0 {
		// 什么都不满足（例如未知状态的 open 实例、没有兄弟单）。
		// 返回空串让前端不渲染那句话，**不要编**一个看起来像结论的词。
		return ""
	}
	return strings.Join(parts, " · ")
}
