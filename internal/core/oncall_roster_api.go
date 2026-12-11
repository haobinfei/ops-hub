package core

// 值班轮换规则的读接口与铺班接线（PRD 02 · E3 / US-305，实施计划 #7 后半）。
//
// 本文件只做三件事：**读**（规则 + 成员 + 已铺班数 + 当前/下一班）、
// **写**（保存规则）、**铺**（把规则按间隔展开成班次）。判定全部在
// oncall_roster.go 的纯函数里，这里一个时间比较都不写 —— 两处各算一遍
// 时间窗，迟早出现"页面说该张三、通知发给了李四"。
//
// 几处刻意的取舍：
//
//   - **保存规则与铺班在同一个事务里**。分开做的话，铺班失败（比如起止
//     时间算错）时规则已经存下来了，页面显示"保存成功"而班次一条没有 ——
//     规则看起来配好了、通知永远叫不到人。这是本项目最该避免的形态。
//
//   - **铺班用 ON CONFLICT DO NOTHING 而不是先查后插**。先查在不在、再插，
//     两个并发请求（用户在页面上连点两下"铺班"）会各自查到"不在"，
//     然后各插一条 —— 而此时部分唯一索引会把第二条挡成 500 错误。
//     交给索引判定，重复就是 0 行受影响，没有错误也没有重复。
//
//   - **删规则先清掉"未开始的生成班次"**。历史交接记录（"上个月 3 号谁
//     值班"）是审计事实，必须留；而未来的班次是规则的产物，规则没了它们
//     就是幽灵 —— 通知照旧会按它们叫人，但页面上再也找不到"这是哪条规则
//     排的"（roster_id 已被 ON DELETE SET NULL 清成 NULL）。

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// execer 是"能执行一条 SQL"的最小接口：`*pgxpool.Pool` 与 `pgx.Tx` 都满足。
//
// 铺班要能在**事务里**（保存规则时）与**事务外**（手动续铺）两处跑，用接口
// 把 SQL 写成一份 —— 两条路径各写一遍的话，迟早出现"保存时铺的班对、
// 手动铺的不对"（或反过来），而这种偏差只能靠比对两处代码发现。
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// listRosters 读全部规则（含成员、已铺班数、当前/下一班）。
//
// 成员与班数都用**批量查询**取，不在循环里逐条查：规则数量不多但页面每次
// 刷新都会调，N+1 会随规则数线性变慢（而这类问题在只有 1 条规则的开发环境
// 里完全看不出来）。
func (s *Server) listRosters(ctx context.Context, now time.Time) ([]OncallRoster, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text, role, name, unit_seconds, anchor_at, skip_dates,
		       horizon_days, enabled, note, created_by
		FROM core_oncall_rosters
		ORDER BY role, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OncallRoster, 0, 8)
	ids := make([]string, 0, 8)
	for rows.Next() {
		var r OncallRoster
		if err := rows.Scan(&r.ID, &r.Role, &r.Name, &r.UnitSeconds, &r.AnchorAt,
			&r.SkipDates, &r.HorizonDays, &r.Enabled, &r.Note, &r.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, r)
		ids = append(ids, r.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	members, err := s.rosterMembers(ctx, ids)
	if err != nil {
		return nil, err
	}
	counts, err := s.rosterSlotCounts(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Members = members[out[i].ID]
		out[i].SlotCount = counts[out[i].ID]
		// 当前/下一班由服务端算好下发（见 OncallRoster 的字段注释）。
		if v, ok := RosterNow(out[i], now); ok {
			out[i].Current = &v
		}
		if v, ok := RosterNext(out[i], now); ok {
			out[i].Next = &v
		}
	}
	return out, nil
}

// rosterMembers 批量取成员，按 roster_id 分组（组内按 idx 升序）。
func (s *Server) rosterMembers(ctx context.Context, ids []string) (map[string][]RosterMember, error) {
	rows, err := s.db.Query(ctx, `
		SELECT roster_id::text, idx, person, email, im_webhook, phone
		FROM core_oncall_roster_members
		WHERE roster_id = ANY($1::uuid[])
		ORDER BY roster_id, idx`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]RosterMember{}
	for rows.Next() {
		var rid string
		var m RosterMember
		if err := rows.Scan(&rid, &m.Idx, &m.Person, &m.Email, &m.IMWebhook, &m.Phone); err != nil {
			return nil, err
		}
		out[rid] = append(out[rid], m)
	}
	return out, rows.Err()
}

// rosterSlotCounts 批量取每条规则已铺的班次数。
//
// 只看**规则生成的**（roster_id 非空）：人工班次不算进"这条规则铺了多少"，
// 否则页面上那条数字会把别人手排的班也算到规则头上。
func (s *Server) rosterSlotCounts(ctx context.Context, ids []string) (map[string]int, error) {
	rows, err := s.db.Query(ctx, `
		SELECT roster_id::text, count(*)
		FROM core_oncall_shifts
		WHERE roster_id = ANY($1::uuid[])
		GROUP BY roster_id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var rid string
		var n int
		if err := rows.Scan(&rid, &n); err != nil {
			return nil, err
		}
		out[rid] = n
	}
	return out, rows.Err()
}

// normalizeroster 把成员的轮换顺序统一成**数组下标**。
//
// 「轮换顺序」只有一个事实来源：表单里成员的排列顺序。让前端同时传 idx
// 就是第二份判据 —— 两者不一致时（拖拽后忘了重排、或者只改了一个）没有人
// 能回答"到底按哪个轮"，而症状只是"排给了隔壁那个人"。
//
// 库里仍存 idx（成员行要能排序），但它由这里派生，不由调用方决定。
// 同时清掉空白渠道值：`" "` 与 `""` 在 validateRoster 眼里都是"没填"，
// 而存进去之后 `Channels()` 会把它当成有——一份判据两处口径。
func normalizeMemberIdx(members []RosterMember) []RosterMember {
	out := make([]RosterMember, len(members))
	for i, m := range members {
		m.Idx = i
		m.Person = strings.TrimSpace(m.Person)
		m.Email = strings.TrimSpace(m.Email)
		m.IMWebhook = strings.TrimSpace(m.IMWebhook)
		m.Phone = strings.TrimSpace(m.Phone)
		out[i] = m
	}
	return out
}

// ---------- 写 ----------

// upsertRoster 保存规则（含成员）并在**同一事务**里铺一次班。
//
// 返回：规则 id、新铺的班次数、以及一句提示（没有提示时为空串）。
// id 为空表示新建；否则更新（成员整组替换 —— 成员是"谁在第几轮"的完整
// 集合，把它当增量 PATCH 会让"删掉一个人"变成"不知道要删哪一行"）。
func (s *Server) upsertRoster(ctx context.Context, in OncallRoster, now time.Time) (string, int, string, error) {
	in.Members = normalizeMemberIdx(in.Members)
	if msg := ValidateRoster(in); msg != "" {
		return "", 0, "", fmt.Errorf("%s", msg)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", 0, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id string
	if strings.TrimSpace(in.ID) == "" {
		err = tx.QueryRow(ctx, `
			INSERT INTO core_oncall_rosters
				(role, name, unit_seconds, anchor_at, skip_dates, horizon_days, enabled, note, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING id::text`,
			in.Role, strings.TrimSpace(in.Name), in.UnitSeconds, in.AnchorAt, in.SkipDates,
			in.HorizonDays, in.Enabled, strings.TrimSpace(in.Note), strings.TrimSpace(in.CreatedBy)).Scan(&id)
		if err != nil {
			return "", 0, "", err
		}
	} else {
		id = in.ID
		tag, err := tx.Exec(ctx, `
			UPDATE core_oncall_rosters
			SET role = $2, name = $3, unit_seconds = $4, anchor_at = $5, skip_dates = $6,
			    horizon_days = $7, enabled = $8, note = $9, updated_at = now()
			WHERE id = $1`,
			id, in.Role, strings.TrimSpace(in.Name), in.UnitSeconds, in.AnchorAt, in.SkipDates,
			in.HorizonDays, in.Enabled, strings.TrimSpace(in.Note))
		if err != nil {
			return "", 0, "", err
		}
		if tag.RowsAffected() == 0 {
			return "", 0, "", errNotFound
		}
	}
	// 成员整组替换：先删后插在同一个事务里，中间态对外不可见。
	if _, err := tx.Exec(ctx, `DELETE FROM core_oncall_roster_members WHERE roster_id = $1`, id); err != nil {
		return "", 0, "", err
	}
	for _, m := range in.Members {
		if _, err := tx.Exec(ctx, `
			INSERT INTO core_oncall_roster_members (roster_id, idx, person, email, im_webhook, phone)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			id, m.Idx, m.Person, m.Email, m.IMWebhook, m.Phone); err != nil {
			return "", 0, "", err
		}
	}
	in.ID = id
	applied, warn := 0, ""
	if in.Enabled {
		// 在同一个事务里铺班：铺班失败（时间区间算错等）就整体回滚，
		// 不会留下"规则存下来了但一条班次都没有"的半成品 —— 那种状态下
		// 页面显示保存成功、通知永远叫不到人。
		applied, err = applyRosterSQL(ctx, tx, in, now)
		if err != nil {
			return "", 0, "", err
		}
	} else {
		// 没启用就明说，而不是静默不铺：用户点"保存"看到成功、去值班表却
		// 一条班次都没有，只能来问运维 —— 而原因就在这个开关上。
		warn = "规则已保存，但「启用」未打开，没有铺班"
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, "", err
	}
	return id, applied, warn, nil
}

// errNotFound 表示按 id 找不到目标（更新/删除时用来区分 404 与真错误）。
var errNotFound = fmt.Errorf("not found")

// ---------- 铺班 ----------

// applyRoster 把规则按固定间隔展开成班次，写入 core_oncall_shifts。
//
// 三条纪律：
//   - **只铺生成班次**（roster_id 非空）。人工排的班次 roster_id 为 NULL，
//     部分唯一索引不覆盖它们，本函数也从不 UPDATE 既有行 —— 铺班绝不修改
//     任何已存在的班次，只做"缺的补上"。
//   - **幂等**：ON CONFLICT (roster_id, starts_at) DO NOTHING。重复铺班
//     （用户连点、或定时任务重跑）不会产生重复行，也不会报错。
//   - **跳过日期不生成**（而不是"生成了再删"）：先写后删会在两步之间留下
//     一个真实生效的班次，那个瞬间的通知已经发出去了，收不回来。
func (s *Server) applyRoster(ctx context.Context, r OncallRoster, now time.Time) (int, error) {
	return applyRosterSQL(ctx, s.db, r, now)
}

// applyRosterSQL 是铺班的本体，对 Pool 与 Tx 都成立（见 execer 的注释）。
func applyRosterSQL(ctx context.Context, ex execer, r OncallRoster, now time.Time) (int, error) {
	if !r.Enabled {
		return 0, fmt.Errorf("规则未启用，不铺班（请先在规则上打开「启用」）")
	}
	from, to := RosterFetchRange(r, now)
	slots, err := PlanRoster(r, from, to)
	if err != nil {
		return 0, err
	}
	if len(slots) == 0 {
		return 0, nil
	}
	people := make([]string, 0, len(slots))
	emails := make([]string, 0, len(slots))
	imWebhooks := make([]string, 0, len(slots))
	phones := make([]string, 0, len(slots))
	starts := make([]time.Time, 0, len(slots))
	ends := make([]time.Time, 0, len(slots))
	for _, sl := range slots {
		people = append(people, sl.Member.Person)
		emails = append(emails, sl.Member.Email)
		imWebhooks = append(imWebhooks, sl.Member.IMWebhook)
		phones = append(phones, sl.Member.Phone)
		starts = append(starts, sl.StartsAt)
		ends = append(ends, sl.EndsAt)
	}
	// 一次 unnest 批量插：逐条 Exec 在 horizon=366 天、8 小时一班时是
	// 1098 次往返，页面会明显卡住。
	//
	// ON CONFLICT 必须带上部分索引的谓词（WHERE roster_id IS NOT NULL），
	// 否则 PostgreSQL 猜不出该用哪个唯一索引，直接报错。
	tag, err := ex.Exec(ctx, `
		INSERT INTO core_oncall_shifts
			(role, person, email, im_webhook, phone, starts_at, ends_at, note, created_by, roster_id, roster_name)
		SELECT $1, u.person, u.email, u.im, u.phone, u.st, u.en, $2, $3, $4::uuid, $5
		FROM unnest($6::text[], $7::text[], $8::text[], $9::text[], $10::timestamptz[], $11::timestamptz[])
		     AS u(person, email, im, phone, st, en)
		ON CONFLICT (roster_id, starts_at) WHERE roster_id IS NOT NULL DO NOTHING`,
		r.Role, rosterShiftNote(r), strings.TrimSpace(r.CreatedBy), r.ID, r.Name,
		people, emails, imWebhooks, phones, starts, ends)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// rosterShiftNote 是生成班次的备注。
//
// 与 roster_name 快照分开：那一列在"这班是哪个规则铺的"被问到时要能机器读
// （删规则后仍是唯一线索），这一列是给人看的、可自由改文案。两者都写，
// 是"一个事实两种用途"，不是两份判据。
func rosterShiftNote(r OncallRoster) string {
	return "轮换规则自动铺班"
}

// deleteRoster 删规则：清掉**未开始的**生成班次，保留历史。
//
// 顺序不能反：先删规则的话，ON DELETE SET NULL 会把 roster_id 清空，
// 之后就再也分不清"哪些班次是这条规则铺的、哪些是人手排的" —— 只能选择
// 全留（留下幽灵班次）或按时间全删（删掉人工班次）。必须在规则还在的时候
// 用 roster_id 定位。
//
// 只删 starts_at > now() 的：已经开始的班次"当时确实生效过"，通知已经
// 按它发过，删掉等于改写历史。
func (s *Server) deleteRoster(ctx context.Context, id string, now time.Time) (int64, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		DELETE FROM core_oncall_shifts
		WHERE roster_id = $1 AND starts_at > $2`, id, now)
	if err != nil {
		return 0, err
	}
	removed := tag.RowsAffected()
	del, err := tx.Exec(ctx, `DELETE FROM core_oncall_rosters WHERE id = $1`, id)
	if err != nil {
		return 0, err
	}
	if del.RowsAffected() == 0 {
		return 0, errNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return removed, nil
}

// ---------- API ----------

// handleListOncallRosters GET /api/v1/oncall-rosters
func (s *Server) handleListOncallRosters(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertRead) {
			writeErr(w, http.StatusForbidden, "需要 alert:read")
			return
		}
		now := time.Now()
		rows, err := s.listRosters(r.Context(), now)
		if err != nil {
			logx.Ctx(r.Context()).Error("读取轮换规则失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"rosters": rows,
			// now 一并下发：页面上的"交接倒计时"与后端算 current/next 用的是
			// 同一个时刻，浏览器时钟不准时不会出现"倒计时跑完了但值班人没换"。
			"now": now.Format(time.RFC3339),
		})
	})(w, r)
}

// handleUpsertOncallRoster POST /api/v1/oncall-rosters
//
// 保存后**自动铺一次班**：让"配好规则"与"班次真的在值班表里"成为同一个
// 动作。分两步（保存 → 再点铺班）的话，忘了第二步的人会得到一个看起来
// 配好、实际一条班次都没有的规则 —— 而症状（通知叫不到人）离原因很远。
func (s *Server) handleUpsertOncallRoster(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		var in OncallRoster
		// 用 readJSON（DisallowUnknownFields）：字段名写错时直接 400，
		// 而不是"那一项被静默忽略、保存成功但配置没生效"。
		if err := readJSON(r, &in); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		if strings.TrimSpace(in.CreatedBy) == "" {
			in.CreatedBy = id.DisplayName()
		}
		now := time.Now()
		rosterID, applied, warn, err := s.upsertRoster(r.Context(), in, now)
		if err != nil {
			if err == errNotFound {
				writeErr(w, http.StatusNotFound, "规则不存在")
				return
			}
			// 校验类的错误要原样回给用户（文案里已经说清为什么），
			// 不能统一成"保存失败"——那会让人去查日志而不是改配置。
			logx.Ctx(r.Context()).Warn("保存轮换规则被拒", "err", err, "name", in.Name)
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = s.audit.Record(r.Context(), id.DisplayName(), id.ID, "oncall.roster.save", "oncall", rosterID,
			map[string]any{"name": in.Name, "role": in.Role, "unit_seconds": in.UnitSeconds,
				"anchor_at": in.AnchorAt, "members": len(in.Members), "applied": applied})
		writeJSON(w, http.StatusOK, map[string]any{
			"id": rosterID, "applied": applied, "warning": warn,
			"now": now.Format(time.RFC3339),
		})
	})(w, r)
}

// handleApplyOncallRoster POST /api/v1/oncall-rosters/{id}/apply
//
// 手动续铺一次。与保存时的自动铺班走**同一个函数**：两条路径各写一遍的话，
// 迟早出现"保存时铺的班对、手动铺的不对"（或反过来）。
func (s *Server) handleApplyOncallRoster(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		rosterID := r.PathValue("id")
		if rosterID == "" {
			writeErr(w, http.StatusBadRequest, "缺少 id")
			return
		}
		now := time.Now()
		all, err := s.listRosters(r.Context(), now)
		if err != nil {
			logx.Ctx(r.Context()).Error("读取轮换规则失败", "err", err)
			writeErr(w, http.StatusInternalServerError, "读取失败")
			return
		}
		var target *OncallRoster
		for i := range all {
			if all[i].ID == rosterID {
				target = &all[i]
				break
			}
		}
		if target == nil {
			writeErr(w, http.StatusNotFound, "规则不存在")
			return
		}
		applied, err := s.applyRoster(r.Context(), *target, now)
		if err != nil {
			logx.Ctx(r.Context()).Warn("铺班失败", "err", err, "roster", rosterID)
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = s.audit.Record(r.Context(), id.DisplayName(), id.ID, "oncall.roster.apply", "oncall", rosterID,
			map[string]any{"applied": applied})
		writeJSON(w, http.StatusOK, map[string]any{"applied": applied, "now": now.Format(time.RFC3339)})
	})(w, r)
}

// handleDeleteOncallRoster DELETE /api/v1/oncall-rosters/{id}
func (s *Server) handleDeleteOncallRoster(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.AlertSilence) {
			writeErr(w, http.StatusForbidden, "需要 alert:silence")
			return
		}
		rosterID := r.PathValue("id")
		if rosterID == "" {
			writeErr(w, http.StatusBadRequest, "缺少 id")
			return
		}
		removed, err := s.deleteRoster(r.Context(), rosterID, time.Now())
		if err != nil {
			if err == errNotFound {
				writeErr(w, http.StatusNotFound, "规则不存在")
				return
			}
			logx.Ctx(r.Context()).Error("删除轮换规则失败", "err", err, "id", rosterID)
			writeErr(w, http.StatusInternalServerError, "删除失败")
			return
		}
		_ = s.audit.Record(r.Context(), id.DisplayName(), id.ID, "oncall.roster.delete", "oncall", rosterID,
			map[string]any{"removed_shifts": removed})
		// 把"清掉了几条未开始的班次"回给页面：删除是个有副作用的动作，
		// 静默删掉几十条班次会让人以为只是删了条配置。
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed_shifts": removed})
	})(w, r)
}
