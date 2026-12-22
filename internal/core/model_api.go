package core

// 模型建议的 HTTP 接口（PRD 05 #18 / US-801~809）。
//
// 三块能力：
//
//	GET    /api/v1/model/suggestions          列表（含派生出的采纳方式）
//	POST   /api/v1/model/suggestions/{id}/accept   一键采纳（只在放行时可用）
//	POST   /api/v1/model/suggestions/{id}/reject   驳回
//	POST   /api/v1/model/generate             触发生成（按 kind 分发）
//	GET    /api/v1/model/eval-cases           离线评估集列表
//	POST   /api/v1/model/eval-cases/seed      从历史单导出候选 case
//	PUT    /api/v1/model/eval-cases/{id}      人工标注
//	GET    /api/v1/model/eval-stats           评估统计（一致率 + 混淆矩阵）
//
// 这一层只做四件事：判权、把领域错误翻成 HTTP、组装响应、**守采纳纪律**。
// 生成/解析/校验全在 internal/model 里 —— 两处实现必然漂移。

import (
	"errors"
	"net/http"
	"strings"

	"github.com/haobinfei/ops-hub/internal/model"
	"github.com/haobinfei/ops-hub/internal/rca"
)

// ---------- 列表 ----------

// handleListSuggestions GET /api/v1/model/suggestions
//
// 下发的不只是建议本身，还有**采纳方式**（影子 / 可一键 / 永不自动）与
// **为什么**（adoption_note）。理由：页面按采纳方式决定显示哪个按钮，
// 而"这条为什么没有采纳按钮"必须能说清 —— 否则运维会当成权限问题，
// 去找管理员要权限（他要的是"改合并判据"，那个权限不存在也不该存在）。
func (s *Server) handleListSuggestions(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		q := r.URL.Query()
		status := strings.TrimSpace(q.Get("status"))
		kind := strings.TrimSpace(q.Get("kind"))
		limit := atoiDefault(q.Get("limit"), 0)

		list, err := s.model.SuggestionStore().ListSuggestions(r.Context(), status, kind, limit)
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询失败")
			return
		}
		agreement, err := s.model.SuggestionStore().AgreementByEffect(r.Context())
		if err != nil {
			// 统计挂了不能让列表也挂：列表是这个页面的主体，
			// 而一致率只是它顶部的一行说明。降级成空 map，页面显示「暂无标记」。
			agreement = map[string]model.Agreement{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"suggestions": list,
			"agreement":   agreement,
			// 页面可选的类型由后端下发：前端写死一份清单的话，
			// 后端加一类建议时页面会说"没有这个类型"。
			"kinds": kindList(),
			// 模型服务是否可用：不可用时"生成"按钮置灰并显示原因，
			// 而不是点了报 503（那会让人以为服务坏了）。
			"generate_ready": s.model.CanGenerate(),
			"gate_note": "建议默认处于**影子模式**：只入库展示，不改行为。" +
				"涉及合并/拆分/抑制/因果边的建议永远只能人工照做（PRD §六.5）",
		})
	})(w, r)
}

// kindList 给页面用的类型清单（值 + 中文名）。
func kindList() []map[string]string {
	out := make([]map[string]string, 0, len(model.AllKinds()))
	for _, k := range model.SortedKinds() {
		out = append(out, map[string]string{"value": string(k), "label": model.KindLabel(k)})
	}
	return out
}

// ---------- 采纳 / 驳回 ----------

// handleAcceptSuggestion POST /api/v1/model/suggestions/{id}/accept
//
// 两道门都要过，且都**在服务端判**：
//  1. AdoptionFor 必须给出 one_click（否则 403 并说明为什么）；
//  2. 采纳要真的把 payload 写进目标表（否则"采纳成功"而配置没变）。
//
// 第 2 条是本接口最容易做成安慰剂的地方：只改建议的 status 而没落地，
// 页面上按钮变成"已采纳"、一致率也涨了，而配置一行都没变。
func (s *Server) handleAcceptSuggestion(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		sg, ok, err := s.model.SuggestionStore().Get(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询失败")
			return
		}
		if !ok {
			writeErr(w, http.StatusNotFound, "没有这条建议")
			return
		}
		if sg.Status != model.StatusPending {
			writeErr(w, http.StatusConflict, "这条建议已经处理过了（"+string(sg.Status)+"）")
			return
		}
		// 纪律判定在服务端，且**每次采纳都重判**：
		// 一致率会随处置累积而变化，缓存一个"能不能采纳"的结论会让
		// 页面上的按钮与后端判据分叉。
		if sg.Adoption != model.AdoptionOneClick {
			writeErr(w, http.StatusForbidden, "这条建议不能一键采纳："+sg.AdoptionNote)
			return
		}
		ref, err := s.applySuggestion(r, sg, id.Email)
		if err != nil {
			// 落地失败必须让整次采纳失败（回 400 并带上原因）。
			// 先标 accepted 再落地的话，落地失败会留下一条"已采纳但没生效"
			// 的建议 —— 而它看起来和成功的一模一样。
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		n, err := s.model.SuggestionStore().Decide(r.Context(), sg.ID, true, id.Email, ref)
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "记录失败")
			return
		}
		if n == 0 {
			// 并发：另一个请求刚把它处理掉了。落地可能已经发生，
			// 所以要说清"配置已改、但状态被别人先改了"，不能只说"失败"。
			writeErr(w, http.StatusConflict, "这条建议已被其他人处理（配置可能已改动，请刷新查看）")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "applied_ref": ref})
	})(w, r)
}

// applySuggestion 把建议的 payload **真的写进目标表**，返回 applied_ref。
//
// 这是"采纳"这个词的实际含义。只改建议表而不碰目标表的实现能通过
// 一切接口测试 —— 而用户点了采纳、配置一行没变。
//
// adoptedBy 是点采纳的人：落地的每一处都要记下来源（"这份配置从哪来"）。
func (s *Server) applySuggestion(r *http.Request, sg model.Suggestion, adoptedBy string) (string, error) {
	ctx := r.Context()
	switch sg.Kind {
	case model.KindPlaybookDraft:
		p, err := playbookFromSuggestion(sg.Payload)
		if err != nil {
			return "", err
		}
		if err := s.rca.UpsertPlaybookFromSuggestion(ctx, p, adoptedBy); err != nil {
			return "", err
		}
		return "rca_playbook:" + p.Name, nil

	case model.KindRuleMapping, model.KindBranchCondition:
		// ADR 0003：模型建议输出空间改造是后置项。旧类别/分支目标表已删除，
		// 宁可明确报错，也不写一张不存在的表或静默成功。
		return "", errors.New("模型建议输出空间尚未适配规则中心（ADR 0003 后置项），请人工到规则中心编辑")
	}
	// 其余五类按 PRD §六.5 永不自动，走不到这里。
	// 兜底返回错误而不是静默成功：判断口径万一有漏，**宁可报错**。
	return "", errors.New("这类建议没有可自动落地的出口（只能人工照做）")
}

// handleRejectSuggestion POST /api/v1/model/suggestions/{id}/reject
//
// 驳回**必须留档**：一致率的分母就是它。没有驳回记录的话，
// "一致率"会变成"采纳数 / 采纳数" = 100%。
func (s *Server) handleRejectSuggestion(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		n, err := s.model.SuggestionStore().Decide(r.Context(), r.PathValue("id"), false, id.Email, "")
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if n == 0 {
			writeErr(w, http.StatusNotFound, "没有这条待处理的建议（可能已被其他人处理）")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// ---------- 生成 ----------

// genRequestHTTP 生成接口的请求体。
type genRequestHTTP struct {
	Kind string `json:"kind"`
	// 下面是各类生成器的可选输入。用一个结构体装全部而不是按 kind 分多个
	// 接口：生成入口只有一个（页面上的"生成建议"按钮），按 kind 分会在
	// 前端产生八条并行的调用路径，而它们失败时的提示文案会慢慢分叉。
	ClassID   string `json:"class_id"`
	ClassDesc string `json:"class_desc"`
	RuleName  string `json:"rule_name"`
	RuleExpr  string `json:"rule_expr"`
	RuleNote  string `json:"rule_note"`
	TicketID  string `json:"ticket_id"`
	OtherID   string `json:"other_ticket_id"`
}

// handleGenerateSuggestion POST /api/v1/model/generate
func (s *Server) handleGenerateSuggestion(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var in genRequestHTTP
		if err := readJSON(r, &in); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		kind, err := model.ParseKind(in.Kind)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if !s.model.CanGenerate() {
			writeErr(w, http.StatusServiceUnavailable, "未配置模型服务，无法生成建议（已生成的建议仍可查看与处置）")
			return
		}
		sgID, err := s.generate(r, kind, in)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": sgID})
	})(w, r)
}

// generate 按 kind 分发到具体生成器。
//
// 分发放在这里（core 层）而不是 model 包里：model 包不认识 core 的数据源
// （faultTree / rca / 工单表都在 core 侧），而**输入组装必须用真实数据**。
// 分发这一层很薄，是为了让"取数据"与"调模型"分工清楚。
func (s *Server) generate(r *http.Request, kind model.Kind, in genRequestHTTP) (string, error) {
	ctx := r.Context()
	gen := s.model

	switch kind {
	case model.KindPlaybookDraft:
		snap, _, err := s.rules.LoadActive(ctx)
		if err != nil {
			return "", err
		}
		var name, desc string
		names := []string{}
		for _, r := range snap.Rules {
			if r.ID == in.ClassID {
				name, desc = r.Name, r.Annotations["summary"]
			}
			if in.ClassID != "" && r.Team == in.ClassID {
				names = append(names, r.Name)
			}
		}
		if name == "" {
			name = in.ClassID
		}
		if desc == "" {
			desc = in.ClassDesc
		}
		return gen.GeneratePlaybook(ctx, model.PlaybookInput{
			ClassName:     in.ClassID,
			ClassLabel:    name,
			ClassDesc:     desc,
			RuleNames:     names,
			SupportedDeps: rca.SupportedComponents(),
		})

	case model.KindRuleMapping, model.KindBranchCondition:
		return "", errors.New("模型建议输出空间尚未适配规则中心（ADR 0003 后置项）")

	case model.KindDisambiguation:
		cands, alerts, err := s.disambiguationInput(ctx, in.TicketID)
		if err != nil {
			return "", err
		}
		return gen.GenerateDisambiguation(ctx, model.DisambigInput{
			TicketID: in.TicketID, Alerts: alerts, Candidates: cands,
		})

	case model.KindVerdictAction:
		vc, err := s.verdictInput(ctx, in.TicketID)
		if err != nil {
			return "", err
		}
		return gen.GenerateVerdictAction(ctx, vc)

	case model.KindFalsePositive:
		fp, err := s.falsePositiveInput(ctx, in.RuleName)
		if err != nil {
			return "", err
		}
		return gen.GenerateFalsePositive(ctx, fp)

	case model.KindEdgeMining:
		edges, err := s.edgeInput(ctx)
		if err != nil {
			return "", err
		}
		return gen.GenerateEdgeMining(ctx, edges)

	case model.KindCrossIncidentMerge:
		cm, err := s.crossMergeInput(ctx, in.TicketID, in.OtherID)
		if err != nil {
			return "", err
		}
		return gen.GenerateCrossMerge(ctx, cm)
	}
	return "", errors.New("未知的建议类型")
}
