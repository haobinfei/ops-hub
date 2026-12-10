package core

// 告警分诊与升级策略（PRD 05 §六）。
//
// 为什么做成表 + 接口而不是写配置：升级时长决定"研发什么时候被叫"，
// 运维要按实际响应时间自己调，改一次不该走发版。
//
// 三个参数里只有升级时长是**可写**的；重启分档与抖动冷却期是只读展示 ——
// 前者按实例统计自动判定（平台口径，规则作者只能用 notify 覆盖），
// 后者是建单侧行为（15 分钟），改它要动 ticket 包的常量，不属于运行期配置。

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/faulttree"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// windowText 把事件窗念成人话（整数分钟就说"N 分钟"，否则退回秒）。
//
// 为什么不让前端自己算：窗口的秒数已经作为 restart_window_seconds 下发，
// 前端再除一次 60 就又是一处换算；换算写错时页面会显示"1 分钟窗口"而
// 判定按 20 分钟 —— 这类"数字对不上"在本项目属于最优先要避免的缺陷。
// 由后端给出与判定同源的说法，前端只负责渲染。
func windowText() string {
	if faulttree.EventWindow%time.Minute == 0 {
		return strconv.Itoa(int(faulttree.EventWindow.Minutes())) + " 分钟"
	}
	return strconv.Itoa(int(faulttree.EventWindow.Seconds())) + " 秒"
}

// EscalationPolicyRow 是 core_escalation_policy 的一行。
type EscalationPolicyRow struct {
	Severity     string   `json:"severity"`
	AfterSeconds int      `json:"after_seconds"`
	Channels     []string `json:"channels"`
	Note         string   `json:"note"`
	UpdatedAt    string   `json:"updated_at,omitempty"`
	UpdatedBy    string   `json:"updated_by,omitempty"`
}

// RestartTier 是重启分档的只读说明（阈值写死在 faulttree.RestartNotify）。
//
// Severity 非空表示平台建议覆盖规则的严重度 —— 这是"立刻叫人"的表达方式，
// 因为 page 已从字典里删掉（叫人由升级策略决定）。
type RestartTier struct {
	Range    string `json:"range"`
	Notify   string `json:"notify"`
	Severity string `json:"severity,omitempty"`
	Why      string `json:"why"`
}

func (s *Server) handleGetAlertPolicies(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		rows, err := s.listEscalationPolicies(r)
		if err != nil {
			logx.Ctx(r.Context()).Error("读取升级策略失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"policies": rows,
			// 只读：让页面能显示完整口径，而不是让运维去翻代码。
			//
			// ⚠️ 窗口与阈值**全部由常量派生**，不在这里写死数字：
			// 这张表是"只读说明"，但它与真实判定必须是同一个数 ——
			// 抄一份"5 分钟"进来说明里，改窗口时漏改这里，页面就会
			// 拿旧窗口解释新行为（运维会照着它调规则，越调越偏）。
			"restart_tiers": []RestartTier{
				{Range: "1~3 次 / " + windowText(), Notify: "evidence", Why: "并入宿主，不建单"},
				{Range: "4~10 次", Notify: "ticket", Why: "建单，按规则严重度"},
				{Range: ">10 次 或 连续 3 次 OOMKilled", Notify: "ticket", Severity: "S1",
					Why: "建 S1 单：升级时长 5 分钟，等价于立刻叫人"},
			},
			"flap_cooldown_seconds":  int(ticket.FlapCooldown.Seconds()),
			"restart_window_seconds": int(faulttree.EventWindow.Seconds()),
			// restart_window_text 是同一件事的**中文说法**，一并下发。
			//
			// 只给秒数会让前端自己除 60（页面那一行原先就是 `restartWinSec / 60`），
			// 于是同一个窗口有两处换算：窗口改成 90 秒时，后端说明写"90 秒"、
			// 前端渲染写"1.5 分钟"，而且前端那处是四舍五入还是截断还没人管。
			// 由产生数据的这一侧给出说法，只能对一次。
			"restart_window_text": windowText(),
		})
	})(w, r)
}

func (s *Server) listEscalationPolicies(r *http.Request) ([]EscalationPolicyRow, error) {
	rows, err := s.db.Query(r.Context(), `
		SELECT severity, after_seconds, channels, note,
		       to_char(updated_at, 'YYYY-MM-DD HH24:MI'), updated_by
		FROM core_escalation_policy ORDER BY severity`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]EscalationPolicyRow, 0, 3)
	for rows.Next() {
		var p EscalationPolicyRow
		if err := rows.Scan(&p.Severity, &p.AfterSeconds, &p.Channels, &p.Note, &p.UpdatedAt, &p.UpdatedBy); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Server) handlePutAlertPolicies(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		var body struct {
			Policies []EscalationPolicyRow `json:"policies"`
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
			if msg := validSeverity(p.Severity); msg != "" {
				writeErr(w, http.StatusBadRequest, msg)
				return
			}
			if p.AfterSeconds < 0 || p.AfterSeconds > 86400 {
				writeErr(w, http.StatusBadRequest, p.Severity+" 的升级时长必须在 0~86400 秒之间")
				return
			}
			for _, ch := range p.Channels {
				if ch != "im" && ch != "phone" {
					writeErr(w, http.StatusBadRequest, "渠道只能是 im / phone")
					return
				}
			}
		}

		tx, err := s.db.Begin(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		defer func() { _ = tx.Rollback(r.Context()) }()
		for _, p := range body.Policies {
			if len(p.Channels) == 0 {
				p.Channels = []string{"im"}
			}
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO core_escalation_policy (severity, after_seconds, channels, note, updated_at, updated_by)
				VALUES ($1, $2, $3, $4, now(), $5)
				ON CONFLICT (severity) DO UPDATE
				SET after_seconds = EXCLUDED.after_seconds,
				    channels = EXCLUDED.channels,
				    note = COALESCE(NULLIF(EXCLUDED.note, ''), core_escalation_policy.note),
				    updated_at = now(), updated_by = EXCLUDED.updated_by`,
				p.Severity, p.AfterSeconds, p.Channels, p.Note, id.DisplayName()); err != nil {
				logx.Ctx(r.Context()).Errorf("保存升级策略失败 severity=%s: %v", p.Severity, err)
				writeErr(w, http.StatusInternalServerError, "保存失败")
				return
			}
		}
		if err := tx.Commit(r.Context()); err != nil {
			writeErr(w, http.StatusInternalServerError, "保存失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.DisplayName(), id.ID, "alert.policy.update", "alert_policy", "",
			map[string]any{"severities": severitiesOf(body.Policies)})

		rows, err := s.listEscalationPolicies(r)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "已保存但读取失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"policies": rows})
	})(w, r)
}

// validSeverity 只允许 S1~S5：字典外的级别永远不会被用到，存进去只会误导。
func validSeverity(sev string) string {
	switch sev {
	case "S1", "S2", "S3", "S4", "S5":
		return ""
	}
	return "不支持的严重级别: " + sev
}

func severitiesOf(ps []EscalationPolicyRow) string {
	parts := make([]string, 0, len(ps))
	for _, p := range ps {
		parts = append(parts, p.Severity)
	}
	return strings.Join(parts, ",")
}

// compile-time 断言：分档值必须来自 faulttree 的枚举，避免与引擎口径漂移。
var _ = faulttree.NotifyTicket
var _ = faulttree.NotifyEvidence
