package core

// 发布域执行器动作（PRD §4 / §5.2，v0.11 一次提交两次同步）。
//
//   - start：一次 commit 写两侧 key → 等根 gitops App 渲染 targetRevision → sync 小流量侧
//     → 等收敛（Synced + Healthy + 同步版本 == 目标版本）→ observing
//   - release：不写 git、不新 commit，只 sync 主侧 → 等收敛 → succeeded
//   - rollback：一次回滚 commit（恢复本单写过的 key）+ 只 sync 已同步过的侧 → rolled_back
//   - retry：failed 后按 current_leg 重新 sync / 等收敛（不重写 git）
//   - judge：写 L4 判据结论（PASS/FAIL/INCONCLUSIVE）；FAIL 转 failed；INCONCLUSIVE 停在 observing
//
// 依赖都经接口注入（gitWriter / argoClient），测试注入 fake；超时/轮询间隔用 Server 字段（测试调小）。

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/release"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// ---------- 小工具 ----------

func (s *Server) pollInterval() time.Duration {
	if s.argoPoll > 0 {
		return s.argoPoll
	}
	return 10 * time.Second
}

func (s *Server) convergeTimeout() time.Duration {
	if s.releaseConvergeTimeout > 0 {
		return s.releaseConvergeTimeout
	}
	return 10 * time.Minute
}

func (s *Server) observeWindow() time.Duration {
	if s.releaseObserveWindow > 0 {
		return s.releaseObserveWindow
	}
	return 30 * time.Minute
}

func (s *Server) nowFn() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// releaseOrderTarget 返回收敛判据要求的目标版本：单组件 = 该版本；多组件/独立暂不校验 revision 相等。
func releaseOrderTarget(o *release.Order) string {
	if len(o.Components) == 1 {
		return o.Components[0].Version
	}
	return ""
}

// sortedKeys 返回 map 的有序 key（稳定顺序，便于测试与日志）。
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// lockedKeySets 生成「点分 key → 目标值」：locked 应用一次写 next 与 main 两侧
// （单组件：<app>.chartVersion.{next,main}；多组件：模板展开成 2N 个 key；未在单里的组件不写）。
func lockedKeySets(app *release.ReleaseApp, o *release.Order) (map[string]string, error) {
	if app.VersionMode != release.VersionModeLocked {
		return nil, errors.New("independent 每组件独立放行：接口暂未实现")
	}
	if len(app.Components) == 0 || len(o.Components) == 0 {
		return nil, errors.New("应用或发布单没有组件")
	}
	want := map[string]string{}
	for _, c := range o.Components {
		want[c.Component] = c.Version
	}
	out := map[string]string{}
	if len(app.Components) == 1 {
		v := want[app.Components[0].ID]
		if v == "" {
			v = o.Components[0].Version
		}
		if app.Sides.Next.Key != "" {
			out[app.Sides.Next.Key] = v
		}
		if app.Sides.Main.Key != "" {
			out[app.Sides.Main.Key] = v
		}
	} else {
		for _, c := range app.Components {
			v, ok := want[c.ID]
			if !ok {
				continue
			}
			if k := release.ExpandKeyTemplate(app.Sides.Next.Key, c.ID); k != "" {
				out[k] = v
			}
			if k := release.ExpandKeyTemplate(app.Sides.Main.Key, c.ID); k != "" {
				out[k] = v
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("没有可写的 key（组件不在单里或两侧 key 为空）")
	}
	return out, nil
}

// releaseAppRepo 解析该应用的 gitops 仓库与凭据明文（envRef → 已存密文解密）。
func (s *Server) releaseAppRepo(ctx context.Context, app *release.ReleaseApp) (release.Repo, int, string) {
	repo := app.Repo
	secret, status, msg := s.releaseRepoSecret(ctx, app.ID, app.Repo.Auth)
	if status != 0 {
		return repo, status, msg
	}
	repo.Auth.Secret = secret
	return repo, 0, ""
}

func (s *Server) argoOrErr() (release.ArgoClient, error) {
	if s.argoClient == nil {
		return nil, errors.New("Argo CD 客户端未配置（ARGOCD_URL）")
	}
	return s.argoClient, nil
}

func argoConverged(st *release.ArgoAppStatus, expected string) bool {
	if st == nil {
		return false
	}
	if expected == "" {
		return st.SyncStatus == "Synced" && st.HealthStatus == "Healthy"
	}
	return release.Converged(st.SyncStatus, st.HealthStatus, st.Revision, expected)
}

// waitTargetRevision 等根 gitops Application 把子 Application 的 targetRevision 渲染成目标版本。
// （关自动同步的只有业务两侧；根 gitops 仍 automated，本函数只是等它把 values 渲染下来）
func (s *Server) waitTargetRevision(ctx context.Context, appName, expected string) (*release.ArgoAppStatus, error) {
	cli, err := s.argoOrErr()
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(s.convergeTimeout())
	for {
		st, err := cli.GetApp(ctx, appName)
		if err == nil && (expected == "" || st.TargetRevision == expected) {
			return st, nil
		}
		if time.Now().After(deadline) {
			return st, errors.New("等待 gitops 把 " + appName + " 的 targetRevision 渲染成目标版本超时")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.pollInterval()):
		}
	}
}

// syncAndWait 调一次 Argo CD sync（prune=true）并轮询到收敛。
func (s *Server) syncAndWait(ctx context.Context, appName, expected string) (*release.ArgoAppStatus, error) {
	cli, err := s.argoOrErr()
	if err != nil {
		return nil, err
	}
	if err := cli.Sync(ctx, appName, true); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(s.convergeTimeout())
	for {
		st, err := cli.GetApp(ctx, appName)
		if err == nil && argoConverged(st, expected) {
			return st, nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return st, errors.New("等待 " + appName + " 收敛超时: " + err.Error())
			}
			if st == nil {
				return nil, errors.New("等待 " + appName + " 收敛超时")
			}
			return st, errors.New("等待 " + appName + " 收敛超时（sync=" + st.SyncStatus + " health=" + st.HealthStatus + " revision=" + st.Revision + "）")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.pollInterval()):
		}
	}
}

// finishLeg 是 start / release / retry 共用的一段：按侧做（next 要等根 App 渲染；main 不用）→ sync → 收敛
// → 状态迁移（next 到 observing、main 到 succeeded）；失败把单转 failed 并记录执行失败。
func (s *Server) finishLeg(ctx context.Context, order *release.Order, app *release.ReleaseApp, leg, expected string, execID int64) error {
	argoApp := app.Sides.Next.ArgoApp
	from := release.StatePromotingNext
	actor := "system"
	if leg == release.LegMain {
		argoApp = app.Sides.Main.ArgoApp
		from = release.StatePromotingMain
	}
	fail := func(err error, st *release.ArgoAppStatus) error {
		msg := err.Error()
		if execID != 0 {
			rev, health := "", ""
			if st != nil {
				rev, health = st.Revision, st.HealthStatus
			}
			_ = s.relStore.FinishExecution(ctx, execID, "failed", msg, rev, health)
		}
		_ = s.relStore.TransitionOrder(ctx, release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: from, To: release.StateFailed,
			Action: release.ActionFail, Actor: actor, Detail: map[string]any{"error": msg},
		})
		return err
	}
	if leg == release.LegNext {
		if _, err := s.waitTargetRevision(ctx, argoApp, expected); err != nil {
			return fail(err, nil)
		}
	}
	st, err := s.syncAndWait(ctx, argoApp, expected)
	if err != nil {
		return fail(err, st)
	}
	if execID != 0 {
		_ = s.relStore.FinishExecution(ctx, execID, "succeeded", "", st.Revision, st.HealthStatus)
	}
	if leg == release.LegNext {
		until := s.nowFn().Add(s.observeWindow()).Format(time.RFC3339)
		return s.relStore.TransitionOrder(ctx, release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: release.StatePromotingNext,
			To: release.StateObserving, Action: release.ActionNextConverged, Actor: actor,
			ObservingUntil: until,
		})
	}
	return s.relStore.TransitionOrder(ctx, release.OrderTransition{
		OrderID: order.ID, AppID: order.AppID, From: release.StatePromotingMain,
		To: release.StateSucceeded, Action: release.ActionMainConverged, Actor: actor,
	})
}

// ---------- handlers ----------

func (s *Server) handleReleaseStart(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseCreate) {
			writeErr(w, http.StatusForbidden, "需要 release:create")
			return
		}
		order, app, ok := s.loadReleaseForIdentity(r.Context(), id, r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "发布单不存在")
			return
		}
		if _, ok := release.NextState(order.State, release.ActionStart); !ok {
			writeErr(w, http.StatusConflict, "当前状态 "+order.State+" 不允许 start")
			return
		}
		sets, err := lockedKeySets(app, order)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		repo, status, msg := s.releaseAppRepo(r.Context(), app)
		if status != 0 {
			writeErr(w, status, msg)
			return
		}
		// 只写有新值的 key（Q10）：先读当前值，过滤掉已经等于目标版本的
		keys := sortedKeys(sets)
		cur, err := s.gitWriter.ReadValues(r.Context(), repo, keys)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "读 gitops 失败: "+err.Error())
			return
		}
		newsets := map[string]string{}
		for k, v := range sets {
			if cur[k] != v {
				newsets[k] = v
			}
		}
		if len(newsets) == 0 {
			writeErr(w, http.StatusConflict, "没有 key 需要更新（gitops 已是目标版本）")
			return
		}
		msgVer := ""
		if len(order.Components) == 1 {
			msgVer = order.Components[0].Version
		} else {
			msgVer = "整组锁版"
		}
		res, err := s.gitWriter.CommitKeys(r.Context(), repo, newsets,
			release.CommitMessage(app.ID, msgVer, order.ID), id.DisplayName(), id.Email)
		if err != nil {
			logx.Ctx(r.Context()).Error("发布 start 写 gitops 失败", "order", order.ID, "err", err)
			writeErr(w, http.StatusBadGateway, "写 gitops 失败: "+err.Error())
			return
		}
		if err := s.relStore.TransitionOrder(r.Context(), release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: order.State, To: release.StatePromotingNext,
			Action: release.ActionStart, Actor: id.Email, CommitSHA: res.CommitSHA,
			Detail: map[string]any{"before": res.Before, "commitBefore": res.BeforeSHA, "keys": keys},
		}); err != nil {
			if errors.Is(err, release.ErrStateConflict) {
				writeErr(w, http.StatusConflict, "状态已变化，请刷新")
				return
			}
			writeErr(w, http.StatusInternalServerError, "更新发布单失败")
			return
		}
		execID, _ := s.relStore.AddExecution(r.Context(), release.Execution{
			OrderID: order.ID, Action: "next", CommitBefore: res.BeforeSHA, CommitSHA: res.CommitSHA,
			ArgoApp: app.Sides.Next.ArgoApp, Status: "running",
		})
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.order.start", "release_order", order.ID, map[string]any{
			"commit": res.CommitSHA,
		})
		if err := s.finishLeg(r.Context(), order, app, release.LegNext, releaseOrderTarget(order), execID); err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": release.StateObserving, "commitSha": res.CommitSHA})
	})(w, r)
}

func (s *Server) handleReleaseRelease(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseApprove) {
			writeErr(w, http.StatusForbidden, "需要 release:approve")
			return
		}
		order, app, ok := s.loadReleaseForIdentity(r.Context(), id, r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "发布单不存在")
			return
		}
		if _, ok := release.NextState(order.State, release.ActionRelease); !ok {
			writeErr(w, http.StatusConflict, "当前状态 "+order.State+" 不允许 release")
			return
		}
		if order.Verdict != release.VerdictPass {
			writeErr(w, http.StatusConflict, "判据未 PASS（当前："+order.Verdict+"），请先重判")
			return
		}
		if err := s.relStore.TransitionOrder(r.Context(), release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: order.State, To: release.StatePromotingMain,
			Action: release.ActionRelease, Actor: id.Email,
		}); err != nil {
			if errors.Is(err, release.ErrStateConflict) {
				writeErr(w, http.StatusConflict, "状态已变化，请刷新")
				return
			}
			writeErr(w, http.StatusInternalServerError, "更新发布单失败")
			return
		}
		execID, _ := s.relStore.AddExecution(r.Context(), release.Execution{
			OrderID: order.ID, Action: "main", CommitSHA: order.CommitSHA,
			ArgoApp: app.Sides.Main.ArgoApp, Status: "running",
		})
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.order.release", "release_order", order.ID, nil)
		if err := s.finishLeg(r.Context(), order, app, release.LegMain, releaseOrderTarget(order), execID); err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": release.StateSucceeded})
	})(w, r)
}

func (s *Server) handleReleaseRollback(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseRollback) {
			writeErr(w, http.StatusForbidden, "需要 release:rollback")
			return
		}
		order, app, ok := s.loadReleaseForIdentity(r.Context(), id, r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "发布单不存在")
			return
		}
		if _, ok := release.NextState(order.State, release.ActionRollback); !ok {
			writeErr(w, http.StatusConflict, "当前状态 "+order.State+" 不允许 rollback")
			return
		}
		// 从 start 事件的 detail.before 取「本单写过的 key 的旧值」
		events, _ := s.relStore.ListEvents(r.Context(), order.ID)
		before := map[string]string{}
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Action != release.ActionStart {
				continue
			}
			if bm, ok := events[i].Detail["before"].(map[string]any); ok {
				for k, v := range bm {
					if s, ok := v.(string); ok {
						before[k] = s
					}
				}
			}
			break
		}
		if len(before) == 0 {
			writeErr(w, http.StatusConflict, "找不到本单写入前的旧值，无法回滚")
			return
		}
		sets := map[string]string{}
		for k, v := range before {
			if v != "" {
				sets[k] = v
			}
		}
		repo, status, msg := s.releaseAppRepo(r.Context(), app)
		if status != 0 {
			writeErr(w, status, msg)
			return
		}
		prevVer := "上一版"
		if len(order.Components) == 1 {
			if v := before[app.Sides.Next.Key]; v != "" {
				prevVer = v
			}
		}
		res, err := s.gitWriter.CommitKeys(r.Context(), repo, sets,
			release.RollbackMessage(app.ID, prevVer, order.ID), id.DisplayName(), id.Email)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "写 gitops 失败: "+err.Error())
			return
		}
		if err := s.relStore.TransitionOrder(r.Context(), release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: order.State, To: release.StateRollingBack,
			Action: release.ActionRollback, Actor: id.Email, RollbackCommit: res.CommitSHA,
			Detail: map[string]any{"restore": sets},
		}); err != nil {
			if errors.Is(err, release.ErrStateConflict) {
				writeErr(w, http.StatusConflict, "状态已变化，请刷新")
				return
			}
			writeErr(w, http.StatusInternalServerError, "更新发布单失败")
			return
		}
		// 只 sync 已同步过的侧：observing（或 failed@next）只退小流量侧；promoting_main/succeeded/failed@main 两侧
		sides := []string{release.LegNext}
		if order.State != release.StateObserving &&
			!(order.State == release.StateFailed && order.CurrentLeg == release.LegNext) {
			sides = append(sides, release.LegMain)
		}
		for _, leg := range sides {
			argoApp := app.Sides.Next.ArgoApp
			expected := before[app.Sides.Next.Key]
			if leg == release.LegMain {
				argoApp = app.Sides.Main.ArgoApp
				expected = before[app.Sides.Main.Key]
			}
			if len(order.Components) > 1 {
				expected = "" // 多组件不校验 revision 相等
			}
			if _, err := s.syncAndWait(r.Context(), argoApp, expected); err != nil {
				_ = s.relStore.TransitionOrder(r.Context(), release.OrderTransition{
					OrderID: order.ID, AppID: order.AppID, From: release.StateRollingBack,
					To: release.StateFailed, Action: release.ActionFail, Actor: "system",
					Detail: map[string]any{"error": err.Error()},
				})
				writeErr(w, http.StatusBadGateway, err.Error())
				return
			}
		}
		_ = s.relStore.TransitionOrder(r.Context(), release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: release.StateRollingBack,
			To: release.StateRolledBack, Action: release.ActionRollbackDone, Actor: "system",
		})
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.order.rollback", "release_order", order.ID, map[string]any{
			"rollbackCommit": res.CommitSHA,
		})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": release.StateRolledBack, "rollbackCommit": res.CommitSHA})
	})(w, r)
}

func (s *Server) handleReleaseRetry(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseCreate) {
			writeErr(w, http.StatusForbidden, "需要 release:create")
			return
		}
		order, app, ok := s.loadReleaseForIdentity(r.Context(), id, r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "发布单不存在")
			return
		}
		action := release.RetryAction(order.CurrentLeg)
		to, ok := release.NextState(order.State, action)
		if !ok {
			writeErr(w, http.StatusConflict, "当前状态 "+order.State+" 不允许 retry")
			return
		}
		if err := s.relStore.TransitionOrder(r.Context(), release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: order.State, To: to,
			Action: action, Actor: id.Email,
		}); err != nil {
			if errors.Is(err, release.ErrStateConflict) {
				writeErr(w, http.StatusConflict, "状态已变化，请刷新")
				return
			}
			writeErr(w, http.StatusInternalServerError, "更新发布单失败")
			return
		}
		leg := release.LegNext
		argoApp := app.Sides.Next.ArgoApp
		execAction := "next"
		if order.CurrentLeg == release.LegMain {
			leg = release.LegMain
			argoApp = app.Sides.Main.ArgoApp
			execAction = "main"
		}
		execID, _ := s.relStore.AddExecution(r.Context(), release.Execution{
			OrderID: order.ID, Action: execAction, CommitSHA: order.CommitSHA,
			ArgoApp: argoApp, Status: "running",
		})
		if err := s.finishLeg(r.Context(), order, app, leg, releaseOrderTarget(order), execID); err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		nextState := release.StateObserving
		if leg == release.LegMain {
			nextState = release.StateSucceeded
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": nextState})
	})(w, r)
}

type releaseJudgeBody struct {
	Verdict string `json:"verdict"`
}

func (s *Server) handleReleaseJudge(w http.ResponseWriter, r *http.Request) {
	s.requireIdentity(func(w http.ResponseWriter, r *http.Request, id *Identity) {
		if !id.Can(authz.ReleaseApprove) {
			writeErr(w, http.StatusForbidden, "需要 release:approve")
			return
		}
		order, _, ok := s.loadReleaseForIdentity(r.Context(), id, r.PathValue("id"))
		if !ok {
			writeErr(w, http.StatusNotFound, "发布单不存在")
			return
		}
		if order.State != release.StateObserving {
			writeErr(w, http.StatusConflict, "只有观察中的单可以重判（当前 "+order.State+"）")
			return
		}
		var body releaseJudgeBody
		if err := readJSON(r, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不合法")
			return
		}
		if !release.ValidVerdict(body.Verdict) {
			writeErr(w, http.StatusBadRequest, "verdict 只能是 PASS / FAIL / INCONCLUSIVE")
			return
		}
		tr := release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: release.StateObserving,
			Action: "judge", Actor: id.Email, Verdict: body.Verdict,
		}
		state := release.StateObserving
		if body.Verdict == release.VerdictFail {
			tr.To = release.StateFailed
			tr.Action = release.ActionVerdictFail
			state = release.StateFailed
		} else {
			// PASS / INCONCLUSIVE：状态留在 observing（同态迁移只写 verdict + 事件）
			tr.To = release.StateObserving
		}
		if err := s.relStore.TransitionOrder(r.Context(), tr); err != nil {
			if errors.Is(err, release.ErrStateConflict) {
				writeErr(w, http.StatusConflict, "状态已变化，请刷新")
				return
			}
			writeErr(w, http.StatusInternalServerError, "更新发布单失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "verdict": body.Verdict, "state": state})
	})(w, r)
}

// parseCommitter 解析 "name <email>" 或只有 email 的 committer 配置（缺省 ops-hub / release-bot@ss-vip.cn）。
func parseCommitter(s string) (string, string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "ops-hub", "release-bot@ss-vip.cn"
	}
	if i := strings.Index(s, "<"); i >= 0 && strings.HasSuffix(s, ">") {
		name := strings.TrimSpace(s[:i])
		email := strings.TrimSpace(s[i+1 : len(s)-1])
		if name == "" {
			name = "ops-hub"
		}
		if email == "" {
			email = "release-bot@ss-vip.cn"
		}
		return name, email
	}
	if strings.Contains(s, "@") {
		return "ops-hub", s
	}
	return s, "release-bot@ss-vip.cn"
}
