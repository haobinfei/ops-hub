package core

// 离线评估集的接口（PRD 05 §六.6：先回放后灰度）。
//
// 三步：导出候选（无需人工）→ 人工标注 → 统计一致率。
// 与建议接口一样，这一层只做判权 + 组装。

import (
	"net/http"
	"strings"

	"github.com/haobinfei/ops-hub/internal/model"
)

// handleListEvalCases GET /api/v1/model/eval-cases
func (s *Server) handleListEvalCases(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		q := r.URL.Query()
		list, err := s.model.EvalStore().ListCases(r.Context(),
			strings.TrimSpace(q.Get("source")),
			strings.TrimSpace(q.Get("labeled")),
			atoiDefault(q.Get("limit"), 0))
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "查询失败")
			return
		}
		stats, err := s.model.EvalStore().Stats(r.Context())
		if err != nil {
			// 统计挂了不能让列表也挂（与建议列表同口径）。
			stats = model.EvalStats{Confusion: map[string]map[string]int{}}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"cases": list,
			"stats": stats,
			// 三个标签由后端下发：前端写死一份的话，后端加标签时
			// 页面缺一项，而"少一个标签"看不出来。
			"labels": evalLabels(),
			"note": "起始集用历史工单回放（source=replay），灰度积累作持续补充（source=gray）；" +
				"未标注的 case 不进一致率分母",
		})
	})(w, r)
}

// evalLabels 三个标签及其中文说明。
//
// 说明必须给出**判据**而不是标签名的字面翻译：标注者要能按它做决定，
// 而"real_incident = 真实故障"等于没说。
func evalLabels() []map[string]string {
	return []map[string]string{
		{"value": "real_incident",
			"label": "真实故障",
			"hint":  "确实有异常且有实际影响（错误率/延迟/可用性真的变差），需要处理"},
		{"value": "threshold",
			"label": "阈值配错",
			"hint":  "指标确实越界，但没有实际影响（或异常在告警触发前很久就已存在）—— 该调阈值，不是故障"},
		{"value": "data_missing",
			"label": "数据缺失",
			"hint":  "证据不足以判断是上面哪一种（不要硬选一个）"},
	}
}

// handleSeedEvalCases POST /api/v1/model/eval-cases/seed
//
// 从历史单导出候选 case。**不覆盖已有标注** ——
// 覆盖的话每跑一次导出就把人标的标签清空，而页面上看不出区别
// （case 还在、只是标签没了），标注者的工作静默丢失。
func (s *Server) handleSeedEvalCases(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		n, err := s.model.EvalStore().SeedReplay(r.Context())
		if err != nil {
			writeErrCtx(r.Context(), w, http.StatusInternalServerError, "导出失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "added": n,
			// 回 0 是有意义的：它表示"没有新的可用 case"，
			// 而不是"操作失败"。页面按这个数说清是哪一种。
			"note": "只导出有模型 verdict 的历史单；已存在的 case 与已有标注不会被改动",
		})
	})(w, r)
}

// evalLabelBody 标注请求体。
type evalLabelBody struct {
	Label string `json:"label"`
	Note  string `json:"note"`
}

// handleLabelEvalCase PUT /api/v1/model/eval-cases/{ticketID}
func (s *Server) handleLabelEvalCase(w http.ResponseWriter, r *http.Request) {
	s.requireManage(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		var in evalLabelBody
		if err := readJSON(r, &in); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		n, err := s.model.EvalStore().LabelCase(r.Context(), r.PathValue("ticketID"), in.Label, in.Note, id.Email)
		if err != nil {
			// 标签越界是**用户输入问题**（400），不是服务端错误。
			// 报 500 会让人去翻日志，而原因就写在 err 里。
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if n == 0 {
			writeErr(w, http.StatusNotFound, "没有这个 ticket 的评估用例（先执行「导出候选」）")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}
