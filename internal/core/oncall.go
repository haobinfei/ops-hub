package core

// 值班表（PRD 02 · E3 / US-305、实施计划 #7）。
//
// 解决什么：通知的接收者现在是两行硬编码（notify_send.go 的 ops-oncall /
// dev-group），地址只从环境变量取。这够"往一个群发消息"，但出了问题不知道
// **现在是谁在当班**，升级通知也只是"又一个群消息"而不是"叫到具体的人"。
//
// 本文件负责：读取当班人（OnDutyAt 纯函数判定）、维护班次（CRUD）。
// 它**不做发送** —— 发送仍由 notify_send.go 的 dispatchNotify 负责，
// 只是接收者从"硬编码两条"变成"当班人 + 群兜底"。
//
// 为什么把"判定"抽成纯函数：时间窗比较是最容易写错、又最难在真库里复现的东西
// （要靠 SQL now()）。纯函数能在测试里把边界（正好边界、跨零点、窗口重叠）
// 全钉死，SQL 只负责把候选行捞出来。

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// OncallShift 是一班：某人在 [StartsAt, EndsAt) 期间值班。
//
// 时间字段用 time.Time 而不是 string：曾经用 to_char(..., 'OF') 取字符串，
// 但 PostgreSQL 的 OF 在分钟为 0 时输出 "+08"（不是 "+08:00"），而
// time.Parse(time.RFC3339, ...) 只认后者 —— 解析失败后被判定逻辑整行跳过，
// 表现是"值班表永远空、重叠提示永远不出现"，是静默失效。
// 直接扫 timestamptz 由 pgx 解析，从根上消掉这个格式耦合。
type OncallShift struct {
	ID        string    `json:"id"`
	Role      string    `json:"role"`
	Person    string    `json:"person"`
	Email     string    `json:"email,omitempty"`
	IMWebhook string    `json:"im_webhook,omitempty"`
	Phone     string    `json:"phone,omitempty"`
	StartsAt  time.Time `json:"starts_at"`
	EndsAt    time.Time `json:"ends_at"`
	Note      string    `json:"note,omitempty"`
	CreatedBy string    `json:"created_by,omitempty"`
	// ActiveNow 由服务端按当前时刻算好，页面不必自己比时间（时钟可能不同步）
	ActiveNow bool `json:"active_now"`
}

// OnDutyAt 返回窗口内当班的班次，按开始时间最早优先排序。
//
// 半开区间 [starts_at, ends_at)：与"交接"的直觉一致 —— 后一班在 ends_at
// 那一刻接手，不会出现"同一瞬间两人都算在班"或"都不在班"。
//
// 多个班次同时覆盖 t（双人值班 / 排班重叠）时全部返回，由调用方决定
// 怎么用（发送侧会全部通知；升级点名取 Person 最早的第一个）。不静默取一个。
func OnDutyAt(shifts []OncallShift, t time.Time) []OncallShift {
	var out []OncallShift
	for _, s := range shifts {
		// 零值时间（没写 / 库里是 NULL）跳过：宁可当"没人排班"（有群兜底），
		// 也不要因为一行脏数据让整张表判定不出来。
		if s.StartsAt.IsZero() || s.EndsAt.IsZero() {
			continue
		}
		if !t.Before(s.StartsAt) && t.Before(s.EndsAt) {
			out = append(out, s)
		}
	}
	// 稳定排序：先按开始时间，再按人名 —— 结果可预期，测试好钉
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].StartsAt.Equal(out[j].StartsAt) {
			return out[i].StartsAt.Before(out[j].StartsAt)
		}
		return out[i].Person < out[j].Person
	})
	return out
}

// OncallOverlaps 判断新班次是否与已有同角色班次时间重叠。
//
// 允许重叠（双人值班是合理需求），但要让页面能提示"这段时间已有人" ——
// 排班重叠往往是手滑（复制粘贴忘了改时间），静默接受会让人以为排好了。
func OncallOverlaps(a OncallShift, existing []OncallShift) bool {
	if a.StartsAt.IsZero() || a.EndsAt.IsZero() {
		return false
	}
	for _, b := range existing {
		if b.Role != a.Role || b.StartsAt.IsZero() || b.EndsAt.IsZero() {
			continue
		}
		// 两个半开区间相交：a.st < b.en && b.st < a.en
		if a.StartsAt.Before(b.EndsAt) && b.StartsAt.Before(a.EndsAt) {
			return true
		}
	}
	return false
}

// ---------- 读取 ----------

// onDutyShifts 取"此刻在班"的班次（按角色）。db 为空时返回 nil。
func (s *Server) onDutyShifts(ctx context.Context, role string) []OncallShift {
	if s.db == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT id::text, role, person, email, im_webhook, phone,
		       starts_at, ends_at, note, created_by
		FROM core_oncall_shifts
		WHERE role = $1 AND now() >= starts_at AND now() < ends_at
		ORDER BY starts_at`, role)
	if err != nil {
		logx.Ctx(ctx).Warn("读取值班表失败", "err", err, "role", role)
		return nil
	}
	defer rows.Close()
	var out []OncallShift
	for rows.Next() {
		var sh OncallShift
		if err := rows.Scan(&sh.ID, &sh.Role, &sh.Person, &sh.Email, &sh.IMWebhook, &sh.Phone,
			&sh.StartsAt, &sh.EndsAt, &sh.Note, &sh.CreatedBy); err != nil {
			continue
		}
		sh.ActiveNow = true
		out = append(out, sh)
	}
	return out
}

// ---------- API ----------

// handleListOncallShifts GET /api/v1/oncall-shifts
func (s *Server) handleListOncallShifts(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		rows, err := s.listOncallShifts(r)
		if err != nil {
			logx.Ctx(r.Context()).Error("读取值班表失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		now := time.Now()
		// 标出"现在在班"的 —— 页面要一眼看到当前值班人，别让人自己比时间
		for i := range rows {
			if !now.Before(rows[i].StartsAt) && now.Before(rows[i].EndsAt) {
				rows[i].ActiveNow = true
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"shifts": rows, "now": now.Format(time.RFC3339)})
	})(w, r)
}

// listOncallShifts 读全部班次（含历史），按开始时间倒序。
func (s *Server) listOncallShifts(r *http.Request) ([]OncallShift, error) {
	rows, err := s.db.Query(r.Context(), `
		SELECT id::text, role, person, email, im_webhook, phone,
		       starts_at, ends_at, note, created_by
		FROM core_oncall_shifts
		ORDER BY starts_at DESC
		LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OncallShift, 0, 16)
	for rows.Next() {
		var sh OncallShift
		if err := rows.Scan(&sh.ID, &sh.Role, &sh.Person, &sh.Email, &sh.IMWebhook, &sh.Phone,
			&sh.StartsAt, &sh.EndsAt, &sh.Note, &sh.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// handleCreateOncallShift POST /api/v1/oncall-shifts
func (s *Server) handleCreateOncallShift(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		var in OncallShift
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		if msg := validateShift(in); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
		// 与已有同角色班次比对：重叠是允许的（双人值班），但要回一个提示，
		// 因为排班重叠多数是手滑 —— 静默接受会让人以为只有一班。
		var warn string
		if existing, err := s.listOncallShifts(r); err == nil {
			if OncallOverlaps(in, existing) {
				warn = "该时段已有同角色值班，已保存（如需双人值班可忽略）"
			}
		}
		var newID string
		if err := s.db.QueryRow(r.Context(), `
			INSERT INTO core_oncall_shifts (role, person, email, im_webhook, phone, starts_at, ends_at, note, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING id::text`,
			in.Role, strings.TrimSpace(in.Person), strings.TrimSpace(in.Email),
			strings.TrimSpace(in.IMWebhook), strings.TrimSpace(in.Phone),
			in.StartsAt, in.EndsAt, strings.TrimSpace(in.Note), id.DisplayName()).Scan(&newID); err != nil {
			logx.Ctx(r.Context()).Error("保存值班班次失败", "err", err, "person", in.Person)
			writeErr(w, http.StatusInternalServerError, "保存失败（时间格式需为 RFC3339）")
			return
		}
		_ = s.audit.Record(r.Context(), id.DisplayName(), id.ID, "oncall.shift.create", "oncall", newID,
			map[string]any{"person": in.Person, "role": in.Role, "starts_at": in.StartsAt, "ends_at": in.EndsAt})
		writeJSON(w, http.StatusOK, map[string]any{"id": newID, "warning": warn})
	})(w, r)
}

// handleDeleteOncallShift DELETE /api/v1/oncall-shifts/{id}
func (s *Server) handleDeleteOncallShift(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		shiftID := r.PathValue("id")
		if shiftID == "" {
			writeErr(w, http.StatusBadRequest, "缺少 id")
			return
		}
		tag, err := s.db.Exec(r.Context(), `DELETE FROM core_oncall_shifts WHERE id = $1`, shiftID)
		if err != nil {
			logx.Ctx(r.Context()).Error("删除值班班次失败", "err", err, "id", shiftID)
			writeErr(w, http.StatusInternalServerError, "删除失败")
			return
		}
		if tag.RowsAffected() == 0 {
			writeErr(w, http.StatusNotFound, "班次不存在")
			return
		}
		_ = s.audit.Record(r.Context(), id.DisplayName(), id.ID, "oncall.shift.delete", "oncall", shiftID, nil)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// validateShift 校验一个班次。返回空串表示通过。
func validateShift(in OncallShift) string {
	if strings.TrimSpace(in.Person) == "" {
		return "值班人不能为空"
	}
	if in.Role != "oncall" && in.Role != "dev" {
		return "角色只能是 oncall / dev"
	}
	// 至少要有一个可送达的渠道，否则这一班等于没人 —— 静默失效
	if strings.TrimSpace(in.Email) == "" && strings.TrimSpace(in.IMWebhook) == "" &&
		strings.TrimSpace(in.Phone) == "" {
		return "至少要填一个联系方式（邮箱 / IM / 电话），否则这一班叫不到人"
	}
	if in.StartsAt.IsZero() || in.EndsAt.IsZero() {
		return "时间格式需为 RFC3339（如 2026-12-09T09:00:00+08:00）"
	}
	if !in.EndsAt.After(in.StartsAt) {
		return "结束时间必须晚于开始时间"
	}
	return ""
}
