package core

// 工单列表上的「故障实例」徽标（PRD 05 #13：工单页显示 incident）。
//
// 类别概念已删除（ADR 0003）：实例的显示标题由**锚点规则中文 name** + 维度拼出。
// 口径放在纯函数里，前后端不再各写一份。

import (
	"context"
	"strconv"
	"strings"
)

// IncidentBadge 是列表行上的实例徽标。
type IncidentBadge struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// RuleLabel 是锚点规则名（ruleNameOrID 的结果）。
	RuleLabel string `json:"rule_label"`
	Status    string `json:"status"`
	// SiblingCount 是除本单之外同实例的工单数。
	SiblingCount int    `json:"sibling_count"`
	Severity     string `json:"severity,omitempty"`
	Label        string `json:"label"`
}

// InstanceTitle 是实例的显示标题：锚点规则名 · 一个最有辨识度的维度。
func InstanceTitle(ruleLabel, anchorLevel string, dims map[string]string) string {
	cls := strings.TrimSpace(ruleLabel)
	if cls == "" {
		cls = "未判定规则"
	}
	var tail string
	for _, k := range []string{"cluster", "node", "service", "namespace"} {
		if v := strings.TrimSpace(dims[k]); v != "" {
			tail = v
			break
		}
	}
	if tail == "" {
		if lbl, _ := AnchorLabel(anchorLevel); lbl != "" {
			return cls + "（" + lbl + "无维度）"
		}
		return cls
	}
	return cls + " · " + tail
}

// NewIncidentBadge 组装徽标（Label 在这里定稿，前端只显示）。
func NewIncidentBadge(id, title, ruleLabel, status string, siblingCount int, severity string) IncidentBadge {
	b := IncidentBadge{
		ID: id, Title: title, RuleLabel: ruleLabel,
		Status: status, SiblingCount: siblingCount, Severity: severity,
	}
	b.Label = badgeLabel(siblingCount, status, severity)
	return b
}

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
		parts = append(parts, "已收口")
	}
	if siblingCount > 0 {
		parts = append(parts, "另有 "+strconv.Itoa(siblingCount)+" 张单")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// ruleNameOrID 把规则 id 解析成展示名（规则中心当前生效版本）；查不到退回 id。
func (s *Server) ruleNameOrID(ctx context.Context, ruleID string) string {
	ruleID = strings.TrimSpace(ruleID)
	if ruleID == "" {
		return ""
	}
	if s.ruleCatalog != nil {
		if r, ok := s.ruleCatalog.Rule(ctx, ruleID); ok && strings.TrimSpace(r.Name) != "" {
			return r.Name
		}
	}
	return ruleID
}

// instanceTitle 用当前规则名拼实例标题。
func (s *Server) instanceTitle(ctx context.Context, ruleID, anchorLevel string, dims map[string]string) string {
	return InstanceTitle(s.ruleNameOrID(ctx, ruleID), anchorLevel, dims)
}
