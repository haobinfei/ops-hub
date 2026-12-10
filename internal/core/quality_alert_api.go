package core

// 数据质量阈值告警的配置接口（US-205）。
//
// 为什么要有写入口，而不是写死在迁移里：阈值因环境而异。标签规范做得好的
// 集群，10% 就该有人查；历史包袱重、老资源满地跑的集群，30% 是常态。
// 只有运维知道该定多少 —— 让他们改一次就走发版，结果就是没人调，
// 然后阈值永远停在种子值上（要么天天报红被静音，要么高得从不触发）。
//
// 判权用 alert:silence（与升级策略 PUT 一致）：能改"什么时候叫人"的人
// 才能改"什么时候报数据质量问题"，这两个是同一档。

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// QualityPolicyRow 是 core_quality_alert_policy 的一行（接口形状）。
type QualityPolicyRow struct {
	Metric          string  `json:"metric"`
	Label           string  `json:"label"`
	Enabled         bool    `json:"enabled"`
	Threshold       float64 `json:"threshold"`
	MinEvents       int     `json:"min_events"`
	WindowDays      int     `json:"window_days"`
	CooldownSeconds int     `json:"cooldown_seconds"`
	Note            string  `json:"note"`
	UpdatedAt       string  `json:"updated_at,omitempty"`
	UpdatedBy       string  `json:"updated_by,omitempty"`
}

func (s *Server) handleGetQualityPolicies(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		policies, err := s.qualityPolicies(r.Context())
		if err != nil {
			logx.Ctx(r.Context()).Error("读取数据质量告警配置失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		rows := make([]QualityPolicyRow, 0, len(policies))
		for _, p := range policies {
			rows = append(rows, qualityPolicyRow(p))
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"policies": rows,
			// 口径说明下发给页面：这些是"为什么这么判"的依据，
			// 页面直接展示，不让前端再拼一遍（拼错一处就自相矛盾）。
			"metric_notes": []string{
				"维度缺失率 = 窗口内触发事件里 cluster 标签为空的占比。cluster 是合并的硬边界。",
				"样本数少于门槛时**不判定**：3 条事件缺 1 条就是 33%，据此告警必然误报。",
				"样本不足时保持上一次状态不变 —— 不把「不知道」当成「已恢复」。",
				"冷却期 = 持续超阈值时的再提醒间隔；0 表示只在首次越界时告警一次。",
				"显示口径与触发口径是同一个数（都来自告警度量），不会出现页面与通知不一致。",
			},
			"metric_options": []map[string]string{
				{"metric": string(MetricMissingDimRate), "label": qualityMetricLabel(MetricMissingDimRate)},
			},
			"status": s.qualityStatusOrEmpty(r),
		})
	})(w, r)
}

// qualityStatusOrEmpty 取派生结论；度量接口不可用时返回空切片而不是报错。
//
// 配置页不该因为"度量查询失败"就打不开 —— 那会让运维在真正需要调阈值
// （比如系统已经出问题）的时候连配置都改不了。
func (s *Server) qualityStatusOrEmpty(r *http.Request) []QualityStatus {
	m, err := s.alertMetrics(r.Context(), 7)
	if err != nil {
		logx.Ctx(r.Context()).Warn("读取度量失败，配置页不显示当前结论", "err", err)
		return []QualityStatus{}
	}
	st := s.qualityStatus(r.Context(), m)
	if st == nil {
		return []QualityStatus{}
	}
	return st
}

func qualityPolicyRow(p QualityPolicy) QualityPolicyRow {
	return QualityPolicyRow{
		Metric: string(p.Metric), Label: qualityMetricLabel(p.Metric),
		Enabled: p.Enabled, Threshold: p.Threshold, MinEvents: p.MinEvents,
		WindowDays: p.WindowDays, CooldownSeconds: int(p.Cooldown.Seconds()),
		Note: p.Note, UpdatedAt: p.UpdatedAt, UpdatedBy: p.UpdatedBy,
	}
}

func (s *Server) handlePutQualityPolicies(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		var body struct {
			Policies []QualityPolicyRow `json:"policies"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		if len(body.Policies) == 0 {
			writeErr(w, http.StatusBadRequest, "policies 不能为空")
			return
		}
		for _, p := range body.Policies {
			if !validQualityMetric(p.Metric) {
				writeErr(w, http.StatusBadRequest, "不支持的指标: "+p.Metric)
				return
			}
			// 阈值范围校验必须与迁移 0049 的 CHECK 一致（0~1 的比例）。
			// 两边不一致的话，前端能提交、后端 500 —— 而 500 会被当成系统故障。
			if p.Threshold < 0 || p.Threshold > 1 {
				writeErr(w, http.StatusBadRequest, p.Metric+" 的阈值必须在 0~1 之间（比例，不是百分数）")
				return
			}
			if p.MinEvents < 0 {
				writeErr(w, http.StatusBadRequest, p.Metric+" 的样本门槛不能为负")
				return
			}
			if p.WindowDays < 1 || p.WindowDays > 90 {
				writeErr(w, http.StatusBadRequest, p.Metric+" 的统计窗口必须在 1~90 天之间")
				return
			}
			if p.CooldownSeconds < 0 {
				writeErr(w, http.StatusBadRequest, p.Metric+" 的冷却期不能为负")
				return
			}
		}

		tx, err := s.db.Begin(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		defer func() { _ = tx.Rollback(r.Context()) }()
		for _, p := range body.Policies {
			// ⚠️ 只更新 core_quality_alert_policy。
			// 绝不碰 core_quality_alert_state：那个表记着"现在是否在告警中"。
			// 改阈值时顺手重置状态，会让一条正在告警的问题**静默消失**
			// （状态被清成 ok，而它其实还在超阈值）——
			// 想让它停，正确做法是把阈值调上去或关掉规则，
			// 那时下一轮扫描会自然发一条恢复通知。
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO core_quality_alert_policy
				    (metric, enabled, threshold, min_events, window_days, cooldown_seconds, note, updated_at, updated_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7, now(), $8)
				ON CONFLICT (metric) DO UPDATE SET
				    enabled = EXCLUDED.enabled,
				    threshold = EXCLUDED.threshold,
				    min_events = EXCLUDED.min_events,
				    window_days = EXCLUDED.window_days,
				    cooldown_seconds = EXCLUDED.cooldown_seconds,
				    note = COALESCE(NULLIF(EXCLUDED.note, ''), core_quality_alert_policy.note),
				    updated_at = now(), updated_by = EXCLUDED.updated_by`,
				p.Metric, p.Enabled, p.Threshold, p.MinEvents, p.WindowDays,
				p.CooldownSeconds, p.Note, id.DisplayName()); err != nil {
				logx.Ctx(r.Context()).Errorf("保存数据质量告警配置失败 metric=%s: %v", p.Metric, err)
				writeErr(w, http.StatusInternalServerError, "保存失败")
				return
			}
		}
		if err := tx.Commit(r.Context()); err != nil {
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.DisplayName(), id.ID, "alert.quality_policy.update", "quality_alert_policy", "",
			map[string]any{"metrics": qualityMetricsOf(body.Policies)})

		policies, err := s.qualityPolicies(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "已保存但读取失败")
			return
		}
		rows := make([]QualityPolicyRow, 0, len(policies))
		for _, p := range policies {
			rows = append(rows, qualityPolicyRow(p))
		}
		writeJSON(w, http.StatusOK, map[string]any{"policies": rows})
	})(w, r)
}

// validQualityMetric 只允许已登记的指标。
//
// 存一个没人统计的指标名进去，结果不是报错而是**永远正常**：
// qualityMeasure 遇到未知指标会返回错误并记日志，运维看不到任何异常，
// 只会觉得"这个阈值配了但从来没响过"。入口就挡住，比事后排查便宜。
func validQualityMetric(m string) bool {
	return QualityMetric(m) == MetricMissingDimRate
}

func qualityMetricsOf(ps []QualityPolicyRow) string {
	parts := make([]string, 0, len(ps))
	for _, p := range ps {
		parts = append(parts, p.Metric)
	}
	return strings.Join(parts, ",")
}
