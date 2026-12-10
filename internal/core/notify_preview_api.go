package core

// 通知模板预览（GET /api/v1/notify/preview）。
//
// 为什么必须做这个：模板错了只有真出事时才会发现 —— 而那时候你在救火，
// 没空看卡片好不好看。预览接口让人在配置阶段就能看到四种事件长什么样。
//
// 四种事件 × 三种严重度，覆盖所有颜色分支；返回飞书卡片 JSON（可直接粘贴
// 到机器人调试工具）与邮件 HTML（可直接在浏览器里打开）。

import (
	"net/http"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/notify"
)

func (s *Server) handleNotifyPreview(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		kind := notify.Kind(r.URL.Query().Get("kind"))
		if kind == "" {
			kind = notify.KindFiring
		}
		severity := r.URL.Query().Get("severity")
		if severity == "" {
			severity = "S1"
		}
		msg := sampleNotifyMessage(kind, severity)
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":     string(kind),
			"severity": severity,
			"feishu":   notify.FeishuCardJSON(msg),
			"email":    notify.EmailPreviewHTML(msg),
			"title":    msg.Title,
			"body":     msg.Body,
			// kinds 直接来自 notify.AllKinds()：写死一份列表的话，
			// 新增 kind 时预览页的下拉框会缺一项，而**前端不会报错** ——
			// 只是那一类通知永远没法在配置阶段被看到。
			"kinds": kindStrings(),
		})
	})(w, r)
}

func kindStrings() []string {
	ks := notify.AllKinds()
	out := make([]string, 0, len(ks))
	for _, k := range ks {
		out = append(out, string(k))
	}
	return out
}

// sampleNotifyMessage 造一条"看起来像真的"的样例。
// 用真实的类别名与 app 名：假名字（foo/bar）看不出排版问题。
func sampleNotifyMessage(kind notify.Kind, severity string) notify.Message {
	m := notify.Message{
		RootID:   "i-demo-0001",
		RootName: "pg-prod-01 连接打满",
		Kind:     kind,
		Severity: severity,
		Category: "dependency",
		At:       time.Now(),
		URL:      "https://ops.example.com/incidents/i-demo-0001",
		Affected: []notify.Affected{
			{App: "payment-gateway", Owner: "张伟"},
			{App: "order-api", Owner: "李娜"},
			{App: "user-center", Owner: "王强"},
		},
	}
	switch kind {
	case notify.KindFiring:
		m.Title = "故障 · pg-prod-01 连接打满"
		m.Body = "pg-prod-01 判定为根因，受影响 3 个应用。处置入口是根因实例的时间线。"
	case notify.KindUpdate:
		m.Title = "影响扩大 · pg-prod-01 连接打满"
		m.Body = "新增受影响应用：user-center（累计 3 个）。"
		m.NewAff = []notify.Affected{{App: "user-center", Owner: "王强"}}
	case notify.KindEscalated:
		m.Title = "研发介入 · pg-prod-01 连接打满"
		m.Body = "运维已确认需要研发介入。受影响应用：payment-gateway（张伟）、order-api（李娜）、user-center（王强）。"
	case notify.KindResolved:
		m.Title = "已恢复 · pg-prod-01 连接打满"
		m.Body = "pg-prod-01 已恢复，受影响的 3 个应用应随之恢复。"
	case notify.KindClaimRequest:
		// 申请接手是唯一一条发往**一线值班**的 研发 → 运维 通知：
		// RootName 是工单号 + 标题（不是实例名），URL 指向工单页。
		m.RootName = "T-20261210-001 pg-prod-01 连接打满"
		m.URL = "https://ops.example.com/tickets/t-demo-0001"
		m.Actor = "张伟"
		m.Title = "申请接手 · T-20261210-001 pg-prod-01 连接打满"
		m.Body = "张伟 申请接手（T-20261210-001 pg-prod-01 连接打满）。申请不改状态、不停升级倒计时，是否转给他由你定。"
		m.Affected = nil // 申请针对的是单，不列受影响应用清单
	case notify.KindQualityAlert:
		// 数据质量告警**没有实例、没有工单**：RootID 是指标名，
		// RootName 是判定结论，URL 指向告警页的度量区。
		// 样例按真实下发的字段来，这样按钮文案/标签对不对能一眼看出来。
		m.RootID = "missing_dim_rate"
		m.RootName = "缺 cluster 的触发事件占 43.2%，超过阈值 20.0%"
		m.URL = "https://ops.example.com/#/alert/active"
		m.Title = "数据质量 · 缺 cluster 的触发事件占 43.2%，超过阈值 20.0%"
		m.Body = m.RootName + "。这类问题不会自己好，也不会有人被在线告警叫来处理 —— 需要安排人补齐标签或调整阈值。"
		m.Affected = nil
	case notify.KindQualityRecover:
		m.RootID = "missing_dim_rate"
		m.RootName = "缺 cluster 的触发事件占 8.0%，未超阈值 20.0%"
		m.URL = "https://ops.example.com/#/alert/active"
		m.Title = "数据质量恢复 · 缺 cluster 的触发事件占 8.0%，未超阈值 20.0%"
		m.Body = m.RootName + "。如仍与实际不符，可能是这一轮样本不足、根本没做判定。"
		m.Affected = nil
	case notify.KindAnchorUp:
		// 锚点升级（US-103/304）：Note 是这条通知唯一的重点，
		// 样例必须带上它，否则预览页上看不出"由 X 升为 Y"到底渲染成什么样。
		m.RootName = "pg-prod-01 连接打满"
		m.Category = "dependency"
		m.Title = "锚点升级 · pg-prod-01 连接打满"
		m.Body = m.RootName + " 的锚点已上移：由「服务」升级为「依赖」。依据是根因层类别到了、" +
			"且同维度的下游症状在响 —— 处置方向与负责人应随之变化。"
		m.Note = "由「服务」升级为「依赖」"
	}
	return m
}
