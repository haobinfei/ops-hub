package core

// 人工反馈的读写与拆分入口（PRD 02 · E7 / US-702、E1 / US-105 后半）。
//
// 三件事放一个文件，因为它们共享同一条不变量：**标记、拆分、统计
// 必须对同一条工单/实例状态说话**。拆开写很容易出现"拆分时记了排斥、
// 统计时读另一个表"的漂移，而漂移的表现就是数字对不上、没人再信它。
//
// 写入侧一律走事务：
//   - 标记：写 core_merge_feedback
//   - 拆分：置空 incident_id + 回退实例计数 + 写排斥记录 + 双份时间线
// 任一环节失败即整体回滚 —— 拆到一半（单出来了但排斥没记）比不拆更糟：
// 页面看着拆成功了，下一条告警又并回去，而人以为自己已经处理过了。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// Feedback 是一条人工标记（读出来的形态）。
type Feedback struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"`
	TicketID    string     `json:"ticket_id,omitempty"`
	IncidentID  string     `json:"incident_id,omitempty"`
	SilenceID   string     `json:"silence_id,omitempty"`
	RuleName    string     `json:"rule_name,omitempty"`
	Fingerprint string     `json:"fingerprint,omitempty"`
	Reason      string     `json:"reason"`
	Source      string     `json:"source"`
	ReportedBy  string     `json:"reported_by"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// ---- 排斥门实现（供 incident.RepelLookup） ----

// Repelled 实现 incident.RepelLookup：该指纹是否被明令不许并进这个实例。
//
// **错误一律吞掉返回 false**：排斥是"记忆"，不是"事实"。一次数据库抖动
// 不该让所有合并停摆（与证据门查不到就放行同一条原则）。但**必须记日志** ——
// 静默降级是原则 4 明令禁止的：降级了要看得见，否则"排斥没生效"
// 会被误判成"拆分按钮没用"。
func (s *Server) Repelled(ctx context.Context, fingerprint, incidentID string) bool {
	if fingerprint == "" || incidentID == "" {
		return false
	}
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM core_merge_feedback
			WHERE kind = 'split_off' AND revoked_at IS NULL
			  AND fingerprint = $1 AND incident_id = $2::uuid
		)`, fingerprint, incidentID).Scan(&exists)
	if err != nil {
		logx.Ctx(ctx).Warn("排斥表查询失败，按未排斥处理（降级）",
			"err", err, "fingerprint", fingerprint, "incident", incidentID)
		return false
	}
	return exists
}

// ---- HTTP 接口 ----

type feedbackReq struct {
	Kind        string `json:"kind"`
	TicketID    string `json:"ticket_id"`
	IncidentID  string `json:"incident_id"`
	SilenceID   string `json:"silence_id"`
	RuleName    string `json:"rule_name"`
	Fingerprint string `json:"fingerprint"`
	Reason      string `json:"reason"`
}

// handleCreateFeedback POST /api/v1/merge-feedback
//
// 标记「并错了」/「不该抑制」。需要 alert:read 之外的写权限：
// 标记会直接改变准确率数字，是**影响调参依据**的动作，
// 不能和只读混在一个能力里（只读用户不该能把准确率拉低）。
func (s *Server) handleCreateFeedback(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence（标记会影响合并准确率，属于写操作）")
			return
		}
		var req feedbackReq
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "请求格式错误")
			return
		}
		kind := NormalizeFeedbackKind(req.Kind)
		// split_off 只能由拆分接口写：它带"要动 incident_id"的副作用，
		// 从这个入口放进来会写出一条没有真正拆分的排斥记录 —— 页面显示
		// "已处理"，实际单还挂在原实例下，是最坏的一种不一致。
		if kind == FeedbackSplitOff {
			writeErr(w, http.StatusBadRequest, "拆分指令请用 POST /api/v1/tickets/{id}/split")
			return
		}
		in := FeedbackInput{
			Kind: kind, TicketID: req.TicketID, IncidentID: req.IncidentID,
			SilenceID: req.SilenceID, RuleName: req.RuleName,
			Fingerprint: req.Fingerprint, Reason: req.Reason, Source: "manual",
		}
		if msg := ValidateFeedback(in); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
		// id 形态先挡：非法 uuid 会让 PG 抛 22P02，被翻成 500（见 looksLikeUUID）
		if f := badIDField("ticket_id", req.TicketID, "incident_id", req.IncidentID,
			"silence_id", req.SilenceID); f != "" {
			writeErr(w, http.StatusBadRequest, f+" 不是合法的 id")
			return
		}

		fb, err := s.insertFeedback(r.Context(), in, id.Email)
		if err != nil {
			if errors.Is(err, errConflict) {
				writeErr(w, http.StatusConflict, "这条已经标记过了")
				return
			}
			logx.Ctx(r.Context()).Error("写人工标记失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "标记失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "merge_feedback."+kind,
			"ticket", req.TicketID, map[string]any{
				"incident_id": req.IncidentID, "silence_id": req.SilenceID,
				"reason": req.Reason,
			})
		writeJSON(w, http.StatusCreated, fb)
	})(w, r)
}

// errConflict 表示"已经标记过了"（唯一索引冲突）。
// 用哨兵而不是把 pg 错误码透出去：HTTP 层要把它翻成 409，
// 而不是 500 —— 重复标记是用户操作问题，不是服务故障。
var errConflict = errors.New("已存在")

// looksLikeUUID 粗校验 id 形态。
//
// 为什么需要它：这些 id 直接进 `NULLIF($2,空串)::uuid` 的转换，格式不对时
// Postgres 抛的是 22P02（invalid input syntax），当前代码会翻成
// **500** —— 而这是用户传错了参数，应当是 400。前端拿 500 会显示
// "服务异常"，运维就会来查平台而不是查自己传了什么。
//
// 只做形态判断（36 字符、连字符位置），不做版本位校验：
// 目的是把"明显不是 id"挡在 400，不是替数据库做严格校验。
func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
			if !isHex {
				return false
			}
		}
	}
	return true
}

// badIDField 返回第一个形态非法的非空 id 字段名（用于 400 的提示文案）。
func badIDField(pairs ...string) string {
	// pairs 是「字段名, 值」交替
	for i := 0; i+1 < len(pairs); i += 2 {
		v := strings.TrimSpace(pairs[i+1])
		if v != "" && !looksLikeUUID(v) {
			return pairs[i]
		}
	}
	return ""
}

func (s *Server) insertFeedback(ctx context.Context, in FeedbackInput, by string) (*Feedback, error) {
	kind := NormalizeFeedbackKind(in.Kind)
	var id string
	err := s.db.QueryRow(ctx, `
		INSERT INTO core_merge_feedback
			(kind, ticket_id, incident_id, silence_id, rule_name, fingerprint, reason, source, reported_by)
		VALUES ($1, NULLIF($2,'')::uuid, NULLIF($3,'')::uuid, NULLIF($4,'')::uuid,
		        $5, $6, $7, $8, $9)
		ON CONFLICT DO NOTHING
		RETURNING id::text`,
		kind, in.TicketID, in.IncidentID, in.SilenceID, in.RuleName,
		in.Fingerprint, strings.TrimSpace(in.Reason), in.Source, by).Scan(&id)
	if err != nil {
		// ON CONFLICT DO NOTHING 时不返回行 → 说明已存在
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errConflict
		}
		return nil, err
	}
	return &Feedback{
		ID: id, Kind: kind, TicketID: in.TicketID, IncidentID: in.IncidentID,
		SilenceID: in.SilenceID, RuleName: in.RuleName, Fingerprint: in.Fingerprint,
		Reason: strings.TrimSpace(in.Reason), Source: in.Source, ReportedBy: by,
	}, nil
}

// handleRevokeFeedback DELETE /api/v1/merge-feedback/{id}
//
// 撤销走软删：**"标错又改回来"本身就是信号**（说明判据不好用、或者
// 页面误导），硬删会让历史准确率凭空变好 —— 那正是这组数字最不该有的性质。
func (s *Server) handleRevokeFeedback(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		fid := r.PathValue("id")
		// 形态先挡（见 looksLikeUUID）：否则非法 id 会变成 500
		if !looksLikeUUID(fid) {
			writeErr(w, http.StatusBadRequest, "id 不是合法的 uuid")
			return
		}
		// split_off 不能单独撤销：它同时是"这张单不在该实例下"的依据。
		// 撤销了排斥但单已经拆走 → 下一条告警把它并回去，页面无痕。
		// 要撤销整个拆分，应当把单重新并回去（未来入口），而不是抹掉记忆。
		var kind string
		if err := s.db.QueryRow(r.Context(),
			`SELECT kind FROM core_merge_feedback WHERE id = $1::uuid AND revoked_at IS NULL`,
			fid).Scan(&kind); err != nil {
			writeErr(w, http.StatusNotFound, "没有这条标记")
			return
		}
		if kind == FeedbackSplitOff {
			writeErr(w, http.StatusConflict,
				"拆分产生的排斥不能在标记页单独撤销（否则单会静默并回去）；请改用重新并单")
			return
		}
		tag, err := s.db.Exec(r.Context(), `
			UPDATE core_merge_feedback SET revoked_at = now(), revoked_by = $2
			WHERE id = $1::uuid AND revoked_at IS NULL`, fid, id.Email)
		if err != nil {
			logx.Ctx(r.Context()).Error("撤销标记失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "撤销失败")
			return
		}
		if tag.RowsAffected() == 0 {
			writeErr(w, http.StatusNotFound, "没有这条标记")
			return
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "merge_feedback.revoke",
			"feedback", fid, map[string]any{"kind": kind})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})(w, r)
}

// handleListFeedback GET /api/v1/merge-feedback?kind=&ticket_id=&incident_id=
//
// 给工单详情与指标页用。默认只返回未撤销的 —— 撤销过的要看要显式传
// include_revoked=1，避免页面把"已撤销"也渲染成有效标记。
func (s *Server) handleListFeedback(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		q := r.URL.Query()
		rows, err := s.db.Query(r.Context(), `
			SELECT id::text, kind, COALESCE(ticket_id::text,''), COALESCE(incident_id::text,''),
			       COALESCE(silence_id::text,''), rule_name, fingerprint, reason, source,
			       reported_by, revoked_at, created_at
			FROM core_merge_feedback
			WHERE ($1 = '' OR kind = $1)
			  AND ($2 = '' OR ticket_id = $2::uuid)
			  AND ($3 = '' OR incident_id = $3::uuid)
			  AND ($4 = '1' OR revoked_at IS NULL)
			ORDER BY created_at DESC LIMIT 200`,
			q.Get("kind"), q.Get("ticket_id"), q.Get("incident_id"), q.Get("include_revoked"))
		if err != nil {
			logx.Ctx(r.Context()).Error("查询人工标记失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "查询失败")
			return
		}
		defer rows.Close()
		out := make([]Feedback, 0, 16)
		for rows.Next() {
			var f Feedback
			if err := rows.Scan(&f.ID, &f.Kind, &f.TicketID, &f.IncidentID, &f.SilenceID,
				&f.RuleName, &f.Fingerprint, &f.Reason, &f.Source, &f.ReportedBy,
				&f.RevokedAt, &f.CreatedAt); err != nil {
				logx.Ctx(r.Context()).Error("扫人工标记失败", "err", err)
				break
			}
			out = append(out, f)
		}
		writeJSON(w, http.StatusOK, map[string]any{"feedback": out})
	})(w, r)
}

// handleSplitTicket POST /api/v1/tickets/{id}/split
//
// 把一张单从它所属的故障实例里拆出来（US-105 后半）。四件事一个事务：
//
//  1. 清 incident_id（单不再属于该实例）
//  2. 回退实例的 alert_count / +split_count（它不再吸过这条）
//  3. 写 split_off 排斥记录（**同指纹不再并回这个实例**）
//  4. 双份时间线：单上说"被拆出"，实例下的其他单记一条"同伴被拆走"
//
// 第 3 步是**拆分与"只清字段"的全部区别**。没有它，下一条同指纹告警
// 会顺着 Ingest 的 COALESCE(incident_id, $4) 正好把这个孔填回去 ——
// 而且看起来完全合理（同一个 fingerprint，同一个实例）。人会觉得
// 这按钮坏了，却查不出为什么。
func (s *Server) handleSplitTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		var req struct {
			Reason string `json:"reason"`
		}
		_ = readJSON(r, &req) // 理由可选，但强烈建议写（见下）
		reason := strings.TrimSpace(req.Reason)

		t, err := s.tickets.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, http.StatusNotFound, "工单不存在")
			return
		}
		if !s.canWrite(r, id, t.TeamName) {
			writeErr(w, http.StatusForbidden, "缺少该团队的 ticket:write")
			return
		}
		if t.IncidentID == "" {
			writeErr(w, http.StatusBadRequest, "这张单不属于任何故障实例，无需拆分")
			return
		}

		res, err := s.splitTicket(r.Context(), t, reason, id.Email, id.Name)
		switch {
		case errors.Is(err, ticketNotInIncident):
			writeErr(w, http.StatusBadRequest, err.Error())
		case err != nil:
			logx.Ctx(r.Context()).Error("拆分失败", "err", err, "ticket", t.ID)
			writeErr(w, http.StatusInternalServerError, "拆分失败")
		default:
			_ = s.audit.Record(r.Context(), id.Email, id.ID, "ticket.split",
				"ticket", t.ID, map[string]any{
					"incident_id":    t.IncidentID,
					"close_incident": res.CloseIncident,
					"fingerprints":   len(res.Fingerprints),
					"reason":         reason,
				})
			writeJSON(w, http.StatusOK, res)
		}
	})(w, r)
}

var ticketNotInIncident = errors.New("工单已不属于任何实例")

// splitResult 是拆分的结果，直接回给前端。
type splitResult struct {
	TicketID      string   `json:"ticket_id"`
	IncidentID    string   `json:"incident_id"`
	Fingerprints  []string `json:"fingerprints"` // 记入排斥的告警指纹
	Remaining     int      `json:"remaining"`    // 拆完后原实例还剩几张活单
	CloseIncident bool     `json:"close_incident"`
	FeedbackID    string   `json:"feedback_id,omitempty"`
}

func (s *Server) splitTicket(ctx context.Context, t *ticket.Ticket, note, by, byName string) (*splitResult, error) {
	incID := t.IncidentID
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 行锁 + 复核：GET 与拆分之间可能有别的操作把单移走了（比如另一次拆分、
	// 或者自动重试把它并回另一个实例）。不锁的话会拿旧 incident_id 去动
	// 别人的实例计数。FOR UPDATE 保证同一张单同时只有一次拆分。
	var curInc string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(incident_id::text,'') FROM core_tickets WHERE id = $1::uuid FOR UPDATE`,
		t.ID).Scan(&curInc); err != nil {
		return nil, err
	}
	if curInc == "" {
		return nil, ticketNotInIncident
	}
	incID = curInc // 以库里的为准，不信 GET 时的快照

	// 这张单带的告警指纹 —— 排斥按指纹记，所以要先取出来。
	rows, err := tx.Query(ctx,
		`SELECT DISTINCT fingerprint FROM core_ticket_alerts WHERE ticket_id = $1::uuid`, t.ID)
	if err != nil {
		return nil, err
	}
	var fps []string
	for rows.Next() {
		var fp string
		if err := rows.Scan(&fp); err != nil {
			rows.Close()
			return nil, err
		}
		if strings.TrimSpace(fp) != "" {
			fps = append(fps, fp)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 1) 单脱离实例
	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets SET incident_id = NULL, updated_at = now()
		WHERE id = $1::uuid`, t.ID); err != nil {
		return nil, err
	}

	// 2) 实例计数回退。GREATEST(...,0) 防负数：alert_count 是累加值，
	//    历史数据可能对不上，减成负数页面会显示 "-3"，比不减更费解。
	if _, err := tx.Exec(ctx, `
		UPDATE core_incidents
		SET alert_count = GREATEST(alert_count - 1, 0),
		    split_count = split_count + 1,
		    updated_at = now()
		WHERE id = $1::uuid`, incID); err != nil {
		return nil, err
	}

	// 3) 排斥记录：每张单可能带多条告警（多个指纹），逐条记。
	//    带 fingerprint 是为了让唯一索引容纳多条（见 0046 的索引注释）。
	var fbID string
	for i, fp := range fps {
		var id string
		err := tx.QueryRow(ctx, `
			INSERT INTO core_merge_feedback
				(kind, ticket_id, incident_id, fingerprint, reason, source, reported_by)
			VALUES ('split_off', $1::uuid, $2::uuid, $3, $4, 'split', $5)
			ON CONFLICT DO NOTHING
			RETURNING id::text`,
			t.ID, incID, fp, SplitReason(note), by).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if i == 0 {
			fbID = id // 回给前端一个代表 id（后续撤销/查看用）
		}
	}

	// 4) 时间线：单上说被拆出
	if _, err := tx.Exec(ctx, `
		INSERT INTO core_ticket_events (ticket_id, kind, actor_email, actor_name, body)
		VALUES ($1::uuid, 'split', $2, $3, $4)`,
		t.ID, by, byName, SplitReason(note)+fmt.Sprintf("；原实例 id=%s", incID)); err != nil {
		return nil, err
	}

	// 5) 还剩几张活单？决定实例是否收口。
	var remaining int
	if err := tx.QueryRow(ctx, `
		SELECT count(*)::int FROM core_tickets
		WHERE incident_id = $1::uuid AND status IN ('open','in_progress')`, incID).Scan(&remaining); err != nil {
		return nil, err
	}
	plan := SplitPlanFor(t.ID, incID, remaining, len(fps))

	// 6) 拆空就收口。不收口不是"留一行数据"，而是**静默复发**：
	//    status='open' 的空实例对下一条同类告警正是最合适的宿主，
	//    人刚拆走又被并回去，而这次连"并错了"都标不了。
	//    用 closed 而不是 resolved：resolved 仍参与 live() 候选。
	//
	//    收口后发 KindClosed（ADR 0002 决定三 / ADR 0001 §4）：人工拆空
	//    也算"这件事结束了"，与关单是同一个终点的两条路。captured 用来
	//    在事务外拼实例名 —— 只查了 status='open' 的才真发生状态转换
	//    （已 resolved 的空实例被拆空同样是收口，下面一并接住）。
	var closedClass, closedAnchor string
	var closedDims []byte
	closedNow := false
	if plan.CloseIncident {
		err := tx.QueryRow(ctx, `
			UPDATE core_incidents SET status='closed', closed_at=now(), updated_at=now()
			WHERE id = $1::uuid AND status IN ('open','resolved')
			RETURNING fault_class, anchor_level, dims`, incID).Scan(&closedClass, &closedAnchor, &closedDims)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// 已经是 closed（并发拆/关）→ 不重复发
		case err != nil:
			return nil, err
		default:
			closedNow = true
		}
	}
	if !plan.CloseIncident {
		if _, err := tx.Exec(ctx, `
		-- 实例下其他单记一笔：这些单的"关联故障"里少了一个同伴，页面要能解释
		INSERT INTO core_ticket_events (ticket_id, kind, actor_email, actor_name, body)
		SELECT id, 'comment', $2, '告警系统',
		       $3
		FROM core_tickets
		WHERE incident_id = $1::uuid AND id <> $4::uuid
		  AND status IN ('open','in_progress')`,
			incID, by, fmt.Sprintf("同一实例下的工单已拆出（人工判定不属于本次故障），本单不再与它关联")); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if closedNow {
		// 事务已提交才发通知：通知失败不能把已拆出的单打回去。
		s.notifyClosed(ctx, incID, InstanceTitle(closedClass, closedAnchor, decodeDims(closedDims)), closedClass)
	}
	return &splitResult{
		TicketID: t.ID, IncidentID: incID, Fingerprints: fps,
		Remaining: remaining, CloseIncident: plan.CloseIncident, FeedbackID: fbID,
	}, nil
}

// ---- 重新并回（US-105 后半的反向入口）----

// handleMergeBackTicket POST /api/v1/tickets/{id}/merge-back
//
// 把一张**拆出去的单**重新并回故障实例（拆分是可逆的）。
//
// 为什么必须是一个事务、且必须包含"撤销排斥"这一步：
//
// 拆分写了 split_off 排斥记录，而排斥门在**建单之前**（Decide 阶段）查它。
// 只把 default 的 incident_id 设回去、不撤销那条记录，下一次同指纹告警
// 仍会被排斥门挡在这个实例外 —— 单看着并回去了，但这个实例从此
// 再也吸不到这条告警。页面毫无痕迹，且症状（"怎么又建了一张新单"）
// 离原因（"有个历史排斥记录还在"）隔了两层。
//
// 所以"并回"的定义就是**归属 + 撤销排斥一起做**，缺一不可。
func (s *Server) handleMergeBackTicket(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		var req struct {
			Reason string `json:"reason"`
			// TargetIncidentID 显式指定要并进去的实例（可选）。留空 = 平台
			// 按 PlanMergeBack 自动选（同键未关闭实例 → 原实例）；有值 = 人工
			// 点名目标，校验「存在 / 同 merge_key / 对目标实例有 ticket:write」
			// （ADR 0002 Q5 遗留项）。原实例被删（MergeBackRefuseOrigGone）
			// 或想并进同键的另一个实例时，这是唯一出路。
			TargetIncidentID string `json:"target_incident_id"`
		}
		_ = readJSON(r, &req) // 理由可选，但强烈建议写（见下）
		reason := strings.TrimSpace(req.Reason)
		targetID := strings.TrimSpace(req.TargetIncidentID)
		// id 形态先挡：非法 uuid 进 SQL 会被 PG 抛 22P02 → 500（见 looksLikeUUID）
		if f := badIDField("target_incident_id", targetID); f != "" {
			writeErr(w, http.StatusBadRequest, f+" 不是合法的 id")
			return
		}

		t, err := s.tickets.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, http.StatusNotFound, "工单不存在")
			return
		}
		if !s.canWrite(r, id, t.TeamName) {
			writeErr(w, http.StatusForbidden, "缺少该团队的 ticket:write")
			return
		}

		// 显式指定目标：先判存在性 + 对目标实例的写权限。
		// 权限按**目标实例下工单的团队**判（与实例级 RCA（rcaIncident）同一口径）——
		// 放宽成"能写自己这张单就行"等于让 A 团队的人把单塞进 B 团队的实例。
		if targetID != "" {
			var exists bool
			if err := s.db.QueryRow(r.Context(),
				`SELECT EXISTS (SELECT 1 FROM core_incidents WHERE id = $1::uuid)`,
				targetID).Scan(&exists); err != nil {
				writeErr(w, http.StatusBadRequest, "无效的目标实例 id")
				return
			}
			if !exists {
				writeErr(w, http.StatusNotFound, MergeBackRefuseTargetGone)
				return
			}
			ok, err := s.canWriteIncident(r, id, targetID)
			if err != nil {
				logx.Ctx(r.Context()).Error("判定目标实例权限失败", "err", err, "incident", targetID)
				writeErr(w, http.StatusInternalServerError, "判定权限失败")
				return
			}
			if !ok {
				writeErr(w, http.StatusForbidden, "缺少目标实例下工单的 ticket:write")
				return
			}
		}

		res, err := s.mergeBack(r.Context(), t, targetID, reason, id.Email, id.Name)
		switch {
		case errors.Is(err, errMergeBackRefused):
			// 拒绝是**用户操作问题**（单已经在实例里 / 没有拆分记录），
			// 必须回 400 + 具体中文原因，不能翻成 500。
			writeErr(w, http.StatusBadRequest, mergeBackRefuseMessage(err))
		case err != nil:
			logx.Ctx(r.Context()).Error("并回失败", "err", err, "ticket", t.ID)
			writeErr(w, http.StatusInternalServerError, "并回失败")
		default:
			_ = s.audit.Record(r.Context(), id.Email, id.ID, "ticket.merge_back",
				"ticket", t.ID, map[string]any{
					"orig_incident_id":   res.OrigIncidentID,
					"target_incident_id": res.TargetIncidentID,
					"target_is_orig":     res.TargetIsOrig,
					"reopened_orig":      res.ReopenedOrig,
					"reopened_target":    res.ReopenedTarget,
					"explicit_target":    res.ExplicitTarget,
					"revoked_marks":      res.RevokedMarks,
					"reason":             reason,
				})
			writeJSON(w, http.StatusOK, res)
		}
	})(w, r)
}

// errMergeBackRefused 是"这个动作的前提不成立"的哨兵错误。
// 用哨兵而不是把文案透出去：HTTP 层要把它翻成 400（用户操作问题），
// 而不是 500（服务故障）。文案由 mergeBackRefuseMessage 统一取。
var errMergeBackRefused = errors.New("并回被拒绝")

// mergeBackErr 把拒绝理由包成哨兵错误（保留具体文案给用户看）。
type mergeBackErr struct{ msg string }

func (e mergeBackErr) Error() string { return e.msg }
func (e mergeBackErr) Unwrap() error { return errMergeBackRefused }

// mergeBackRefuseMessage 从错误里取出给用户看的中文原因。
func mergeBackRefuseMessage(err error) string {
	var me mergeBackErr
	if errors.As(err, &me) {
		return me.msg
	}
	return errMergeBackRefused.Error()
}

// mergeBackResult 是并回的结果，直接回给前端。
type mergeBackResult struct {
	TicketID         string `json:"ticket_id"`
	OrigIncidentID   string `json:"orig_incident_id"`
	TargetIncidentID string `json:"target_incident_id"`
	// TargetIsOrig=false 时必须让页面照实显示"并进了另一个实例" ——
	// 否则人以为复原了，实际这单进了一个不同的实例（同一个 merge_key
	// 的新实例），两边的单从此分居。
	TargetIsOrig bool `json:"target_is_orig"`
	// ReopenedOrig 原实例被从 resolved/closed 重开为 open。
	ReopenedOrig bool `json:"reopened_orig"`
	// RevokedMarks 撤销掉的 split_off 排斥记录条数。0 说明**没有任何排斥被撤**，
	// 页面要能讲出来（否则"并回了但排斥没撤"这种半成品状态不可见）。
	RevokedMarks int `json:"revoked_marks"`
	// ReopenedTarget 目标实例（显式指定的那个）被从 resolved/closed 重开为 open。
	ReopenedTarget bool `json:"reopened_target"`
	// ExplicitTarget 目标由请求体显式指定（不是平台自动选的）。
	ExplicitTarget bool `json:"explicit_target"`
}

// canWriteIncident 判定「能不能把单并进这个实例」—— 实例级写权限。
//
// 与 rcaIncident 同一口径：实例层没有团队模型，取该实例下**全部**工单的
// 团队去重，任一命中即放行。取全部（含已关闭）而不是像 ack 那样只取
// open/in_progress：显式并回的目标常常是已收口的实例（要并回去就得重开它），
// 只取活单会让"没有活单的实例"团队集合为空 → 连管理员都被 403。
//
// 实例下**一张单都没有**（共享资源父实例、或空实例）：找不到任何团队归属，
// 此时要求全局 alert:silence（实例级资源没有团队边界可判）。不这样兜底
// 的话，这类实例对所有人都是 403，等于显式目标功能对它们不存在。
func (s *Server) canWriteIncident(r *http.Request, id *Identity, incidentID string) (bool, error) {
	rows, err := s.db.Query(r.Context(), `
		SELECT DISTINCT team_name FROM core_tickets WHERE incident_id = $1::uuid`, incidentID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var teams []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return false, err
		}
		teams = append(teams, t)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(teams) == 0 {
		return id.Can(authz.AlertSilence), nil
	}
	for _, team := range teams {
		if s.canWrite(r, id, team) {
			return true, nil
		}
	}
	return false, nil
}

// ticketMergeKeyTx 按**建单口径**重算一张工单的 merge_key。
//
// 为什么必须重算：工单表里没有 merge_key 列（工单可换实例、实例的键还会
// 随锚点升级变），而显式并回要校验「目标实例与这张单同键」。重算走
// ticket.IdentityOfRow + incident.MergeKeyOf —— 与 Ingest 建单时同一套
// 函数（dimsOf/depOf/scopeOf + MergeKey），**不是**另写一份判定。
//
// 取哪条告警：优先 role='root'（建单那条），多条时取 first_seen 最早的；
// root 的键算不出来（没有标签/规则名）再依次试其他告警。算不出来返回空串，
// 由调用方按 MergeBackRefuseNoTicketKey 拒绝 —— 不能"算不出来就放行"。
func (s *Server) ticketMergeKeyTx(ctx context.Context, tx pgx.Tx, ticketID string) (string, error) {
	rows, err := tx.Query(ctx, `
		SELECT rule_name, COALESCE(target, ''), COALESCE(labels::text, '{}'), COALESCE(fault_class, '')
		FROM core_ticket_alerts
		WHERE ticket_id = $1::uuid
		ORDER BY (role = 'root') DESC, first_seen ASC`, ticketID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var ruleName, target, labelsJSON, class string
		if err := rows.Scan(&ruleName, &target, &labelsJSON, &class); err != nil {
			return "", err
		}
		labels := map[string]string{}
		if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
			labels = map[string]string{}
		}
		// fault_class 落库时是 faulttree.Route 的结论；存量数据可能为空
		// （当时没配故障树），此时补查一次 Route，不要拿空 class 去算键。
		if strings.TrimSpace(class) == "" && s.faultTree != nil {
			class = s.faultTree.Classify(ctx, ruleName)
		}
		ident := ticket.IdentityOfRow(ticket.KeyedAlert{
			RuleName: ruleName, Target: target, Labels: labels, Class: class,
		})
		if key := incident.MergeKeyOf(incident.Alert{
			Class: ident.Class, Dims: ident.Dims, Scope: ident.Scope, Dep: ident.Dep,
		}); key != "" {
			return key, nil
		}
	}
	return "", rows.Err()
}

func (s *Server) mergeBack(ctx context.Context, t *ticket.Ticket, targetID, note, by, byName string) (*mergeBackResult, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 行锁 + 以库为准：GET 与本次操作之间可能有人刚并过 / 拆过。
	// 不锁的话会拿旧 incident_id 去判断"要不要拒绝"，可能重复并回。
	var curInc string
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(incident_id::text,'') FROM core_tickets WHERE id = $1::uuid FOR UPDATE`,
		t.ID).Scan(&curInc); err != nil {
		return nil, err
	}

	// 取一条未撤销的 split_off 记录（拿原实例 id）。多条时全都撤销，
	// 但目标实例按**最早那条**定 —— 一次拆分只针对一个实例，
	// 后续反复拆并之间原实例可能已变，最早那条才是"这张单原来属于谁"。
	var origInc string
	var hasRecord bool
	{
		rows, err := tx.Query(ctx, `
			SELECT COALESCE(incident_id::text,'') FROM core_merge_feedback
			WHERE kind = 'split_off' AND revoked_at IS NULL AND ticket_id = $1::uuid
			ORDER BY created_at ASC`, t.ID)
		if err != nil {
			return nil, err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			hasRecord = true
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		// 取第一条**非空**的原实例 id：一次拆分只针对一个实例，而
		// 记录里的 id 可能因实例被删而被 FK 置空（ON DELETE SET NULL）。
		for _, id := range ids {
			if strings.TrimSpace(id) != "" {
				origInc = id
				break
			}
		}
	}

	// 读原实例的状态与 merge_key；再查同键的未关闭实例。
	origStatus, origKey := "", ""
	if origInc != "" {
		err := tx.QueryRow(ctx,
			`SELECT status, merge_key FROM core_incidents WHERE id = $1::uuid`,
			origInc).Scan(&origStatus, &origKey)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}

	var plan MergeBackPlan
	if targetID != "" {
		// 显式指定目标（ADR 0002 Q5 遗留项）：不做"同键自动挑选"，
		// 按 PlanMergeBackTo 校验目标存在 + 与这张单同 merge_key。
		// 原实例不在了（hasRecord && origInc == ""）在这里**不是**拒绝理由 ——
		// MergeBackRefuseOrigGone 的文案就是"请手工指定目标实例"，显式分支
		// 正是它指的出路。
		var targetKey, targetStatus string
		err := tx.QueryRow(ctx,
			`SELECT status, merge_key FROM core_incidents WHERE id = $1::uuid`,
			targetID).Scan(&targetStatus, &targetKey)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		// 这张单自己的合并键：工单表里没有 merge_key 列（工单可换实例、
		// 实例的键还会随锚点升级变），只能按建单口径从告警标签重算。
		ticketKey, err := s.ticketMergeKeyTx(ctx, tx, t.ID)
		if err != nil {
			return nil, err
		}
		plan = PlanMergeBackTo(t.ID, curInc, origInc, origKey, ticketKey,
			targetID, targetKey, targetStatus)
	} else {
		// 自动分支：有记录但 id 全空 = 原实例已被删除。这与"从没拆过"是两件事，
		// 文案必须分开 —— 前者用户需要知道"去手工指定目标"，
		// 后者提示他"这单本来就不属于任何实例"。混成一句会让前一种
		// 情况的人反复点、始终失败而不知为什么。
		if hasRecord && origInc == "" {
			return nil, mergeBackErr{msg: MergeBackRefuseOrigGone}
		}
		var liveID string
		if origKey != "" {
			// 同 merge_key 的未关闭实例（ADR 0002 Q5 去掉了唯一索引，这里不再是「最多一个」，
			// 取最近更新的一条作为并回目标）。
			err := tx.QueryRow(ctx, `
				SELECT id::text FROM core_incidents
				WHERE merge_key = $1 AND status <> 'closed'
				ORDER BY updated_at DESC LIMIT 1`, origKey).Scan(&liveID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		plan = PlanMergeBack(t.ID, curInc, origInc, origStatus, liveID)
	}
	if !plan.OK {
		// 拒绝理由直接带给用户 —— 说清楚"为什么不能并回"，
		// 不要让他对着一个 400 猜。
		return nil, mergeBackErr{msg: plan.Refuse}
	}

	// 1) 单并回目标实例。
	if _, err := tx.Exec(ctx, `
		UPDATE core_tickets SET incident_id = $2::uuid, updated_at = now()
		WHERE id = $1::uuid`, t.ID, plan.TargetIncidentID); err != nil {
		return nil, err
	}

	// 2) 目标实例：alert_count +1（净量回退，与拆分的 -1 对称）；
	//    merge_back_count +1（累计事件计数，独立于 split_count —— 见 0052 注释）。
	if _, err := tx.Exec(ctx, `
		UPDATE core_incidents
		SET alert_count = alert_count + 1,
		    merge_back_count = merge_back_count + 1,
		    updated_at = now()
		WHERE id = $1::uuid`, plan.TargetIncidentID); err != nil {
		return nil, err
	}

	// 3) 目标实例被重开（只有目标不是 open 时才做）。
	//    status='open' + 清 resolved_at/closed_at，否则"重开"只是改了个状态
	//    却留着"已于 X 恢复"的时间戳，页面上看着自相矛盾。
	//    显式分支里目标可能是另一个实例（不是原实例）—— 同样要重开，
	//    否则单会挂在一个 resolved/closed 实例下，而 sweep 只看 open。
	if plan.ReopenOrig || plan.ReopenTarget {
		if _, err := tx.Exec(ctx, `
			UPDATE core_incidents
			SET status = 'open', resolved_at = NULL, closed_at = NULL, updated_at = now()
			WHERE id = $1::uuid`, plan.TargetIncidentID); err != nil {
			return nil, err
		}
	}

	// 4) **撤销排斥记录**（本功能最容易漏、且漏了会静默失效的一步）。
	//    直接置 revoked_at 而不是 DELETE：与人工标记同一条纪律 ——
	//    "撤销"本身是信号（说明当初拆错了），硬删会让"拆了又并回"这件事
	//    在数据里消失。撤的条数要回给前端并留在审计里。
	tag, err := tx.Exec(ctx, `
		UPDATE core_merge_feedback SET revoked_at = now(), revoked_by = $2
		WHERE kind = 'split_off' AND revoked_at IS NULL AND ticket_id = $1::uuid`,
		t.ID, by)
	if err != nil {
		return nil, err
	}
	revoked := int(tag.RowsAffected())

	// 5) 时间线：单上说被并回（kind=merge_back，迁移 0052 加的值）。
	body := MergeBackReason(note)
	switch {
	case plan.TargetIsOrig:
		body += fmt.Sprintf("；并回原实例 id=%s", plan.TargetIncidentID)
	case plan.ExplicitTarget:
		// 人工点名目标：这是人的决定（不是平台自动挑的），时间线必须
		// 写出"是谁点的/点哪去了"—— 否则复盘时说不清这张单为什么挂到这。
		body += fmt.Sprintf("；人工指定目标实例 id=%s", plan.TargetIncidentID)
		if plan.OrigIncidentID != "" {
			body += fmt.Sprintf("（原实例 id=%s）", plan.OrigIncidentID)
		}
	default:
		// 目标是新实例时**必须显式写出来**：人以为并回了原实例，
		// 时间线不说的话，整件事在事后复盘时是查不出来的。
		body += fmt.Sprintf("；原实例 %s 已收口，并回同合并键的实例 id=%s",
			plan.OrigIncidentID, plan.TargetIncidentID)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO core_ticket_events (ticket_id, kind, actor_email, actor_name, body)
		VALUES ($1::uuid, 'merge_back', $2, $3, $4)`,
		t.ID, by, byName, body); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &mergeBackResult{
		TicketID:         t.ID,
		OrigIncidentID:   plan.OrigIncidentID,
		TargetIncidentID: plan.TargetIncidentID,
		TargetIsOrig:     plan.TargetIsOrig,
		ReopenedOrig:     plan.ReopenOrig,
		RevokedMarks:     revoked,
		ReopenedTarget:   plan.ReopenTarget,
		ExplicitTarget:   plan.ExplicitTarget,
	}, nil
}
