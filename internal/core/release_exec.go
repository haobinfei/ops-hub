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

// observingExpired 报告观察窗是否已到点。observingUntil 是 DB 返回的 'YYYY-MM-DD HH:MM'（UTC，分钟精度）；
// 解析失败（空串等）按未到点处理（宁可不放行）。
func (s *Server) observingExpired(o *release.Order) bool {
	t, err := time.ParseInLocation("2006-01-02 15:04", o.ObservingUntil, time.UTC)
	if err != nil {
		return false
	}
	return !s.nowFn().UTC().Before(t)
}

// execTimeout 是一次执行段（后台等收敛）的上下文超时：
// 最坏路径 = waitTargetRevision(convergeTimeout) + syncAndWait(convergeTimeout)，再留 30s 收尾。
func (s *Server) execTimeout() time.Duration {
	return 2*s.convergeTimeout() + 30*time.Second
}

// releaseStaleAfter 是「僵死运行态单」的判定阈值：必须明显大于 execTimeout，
// 避免还在正常等待收敛的单被兜底扫描误杀。
func (s *Server) releaseStaleAfter() time.Duration {
	return s.execTimeout() + 2*time.Minute
}

// finalizeCtx 是收尾写库用的短上下文：不继承父 ctx 的取消（请求先断 / 执行段超时都
// 不能阻止把单转 failed、把执行记录收尾），只保留自己的 15s 超时。
//
// 历史教训（issue #5 端到端演练，2026-12-30）：fail() 曾直接用 HTTP 请求 ctx 写库，
// 网关 504 一断 r.Context() 被取消 → 写库失败（错误还被 `_ =` 吞了）→ 单永久卡在
// promoting_next，连 10 分钟超时转 failed 都不会发生。
func finalizeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

// goReleaseExec 在后台跑执行段（等根 App 渲染 + sync 等收敛，最长 execTimeout），立即返回。
//
// 为什么必须异步：等待收敛最长 convergeTimeout(10m)×2，远大于网关读超时（nginx 60s 就 504）。
// 同步阻塞在 handler 里，客户端先断开 → ctx 取消 → 连失败收尾都写不进去，单卡死中间态。
// 上下文用 WithoutCancel 派生：保留日志字段等 value，但不随请求取消。
func (s *Server) goReleaseExec(reqCtx context.Context, fn func(ctx context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), s.execTimeout())
	s.releaseWG.Add(1)
	go func() {
		defer s.releaseWG.Done()
		defer cancel()
		if err := fn(ctx); err != nil {
			logx.Ctx(ctx).Error("发布执行段未成功", "err", err)
		}
	}()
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

// releaseRootArgoApp 是根 gitops Application 名（自动同步：负责把 gitops 仓 values 渲染成各业务
// Application 的 spec）。业务侧 Application 关了自动同步（ADR 0007），所以调 sync 前必须先等根
// App 同步到我们刚 push 的 commit，否则会拿旧 spec 同步出「Synced+Healthy 的假收敛」。
const releaseRootArgoApp = "gitops"

// waitRootRender 等根 gitops Application 同步到指定 commit（status.sync.revision == commit）。
//
// 为什么必须等（2026-12-30 authsphere 回滚踩到）：回滚 commit 推完立刻调 sync 时根 App 还没同步，
// 子 Application 仍是旧 spec → 把旧版本又同步一遍并 Synced+Healthy「假收敛」→ 单判 rolled_back
// 但集群没回滚；随后根 App 才把 spec 改回去 → OutOfSync（autoSync 关着，没人再 sync）。
func (s *Server) waitRootRender(ctx context.Context, commit string) error {
	if commit == "" {
		return nil
	}
	cli, err := s.argoOrErr()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(s.convergeTimeout())
	for {
		st, gerr := cli.GetApp(ctx, releaseRootArgoApp)
		if gerr == nil && st != nil && st.Revision == commit {
			return nil
		}
		if time.Now().After(deadline) {
			if gerr != nil {
				return errors.New("等待根 " + releaseRootArgoApp + " 渲染 commit " + commit + " 超时: " + gerr.Error())
			}
			return errors.New("等待根 " + releaseRootArgoApp + " 渲染 commit " + commit + " 超时")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.pollInterval()):
		}
	}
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

// finishLeg 是 start / release / retry 共用的一段：等根 App 渲染 → sync → 收敛
// → 状态迁移（next 到 observing、main 到 succeeded）；失败把单转 failed 并记录执行失败。
//
// commit：刚 push 的新 commit sha（start 传 res.CommitSHA），非空时先等根 gitops App 渲染到该 commit
// 再 sync（防旧 spec 假收敛）；release / retry 不写 git，传空。
//
// 单侧应用（无 next 侧，ADR 0008）：start 直接进 promoting_main，finishLeg 用 leg=main 走 main 分支，
// 收敛后从 promoting_main 到 succeeded（不经过 observing）。
func (s *Server) finishLeg(ctx context.Context, order *release.Order, app *release.ReleaseApp, leg, expected, commit string, execID int64) error {
	argoApp := app.Sides.Next.ArgoApp
	from := release.StatePromotingNext
	actor := "system"
	if leg == release.LegMain {
		argoApp = app.Sides.Main.ArgoApp
		from = release.StatePromotingMain
	}
	fail := func(err error, st *release.ArgoAppStatus) error {
		msg := err.Error()
		// 收尾写库与父 ctx 的取消解耦（见 finalizeCtx 注释）
		fctx, cancel := finalizeCtx(ctx)
		defer cancel()
		if execID != 0 {
			rev, health := "", ""
			if st != nil {
				rev, health = st.Revision, st.HealthStatus
			}
			_ = s.relStore.FinishExecution(fctx, execID, "failed", msg, rev, health)
		}
		_ = s.relStore.TransitionOrder(fctx, release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: from, To: release.StateFailed,
			Action: release.ActionFail, Actor: actor, Detail: map[string]any{"error": msg},
		})
		return err
	}
	if commit != "" {
		// 刚写进 gitops 的 commit：等根 App 同步到它（子 Application spec 才是新的）再 sync
		if err := s.waitRootRender(ctx, commit); err != nil {
			return fail(err, nil)
		}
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
		single := release.IsSingleSide(app)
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
			release.CommitMessageForSide(single, app.ID, msgVer, order.ID), id.DisplayName(), id.Email)
		if err != nil {
			logx.Ctx(r.Context()).Error("发布 start 写 gitops 失败", "order", order.ID, "err", err)
			writeErr(w, http.StatusBadGateway, "写 gitops 失败: "+err.Error())
			return
		}
		// 两侧应用 start 进 promoting_next（先升小流量侧）；单侧应用直接进 promoting_main
		// （无 next 侧，ADR 0008：一次 commit 只写 main key + 一次 sync 主侧）。
		to := release.StartState(single)
		if err := s.relStore.TransitionOrder(r.Context(), release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: order.State, To: to,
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
		leg, execAction := release.LegNext, "next"
		if single {
			leg, execAction = release.LegMain, "main"
		}
		execApp := app.Sides.Next.ArgoApp
		if leg == release.LegMain {
			execApp = app.Sides.Main.ArgoApp
		}
		execID, _ := s.relStore.AddExecution(r.Context(), release.Execution{
			OrderID: order.ID, Action: execAction, CommitBefore: res.BeforeSHA, CommitSHA: res.CommitSHA,
			ArgoApp: execApp, Status: "running",
		})
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.order.start", "release_order", order.ID, map[string]any{
			"commit": res.CommitSHA, "singleSide": single,
		})
		// 写 git + 迁移状态同步完成；等根 App 渲染与 sync 收敛在后台跑（单侧直接走 main 分支）。
		s.goReleaseExec(r.Context(), func(ctx context.Context) error {
			return s.finishLeg(ctx, order, app, leg, releaseOrderTarget(order), res.CommitSHA, execID)
		})
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "state": to, "commitSha": res.CommitSHA})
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
		// 放行闸门：PASS 可放行；FAIL / INCONCLUSIVE 禁止放行（只能重判或回滚）；
		// L4 自动判据未接入前：观察窗到点后审批人可直接放行（verdict 留空，审批人确认即闸门）。
		if order.Verdict == release.VerdictFail || order.Verdict == release.VerdictInconclusive {
			writeErr(w, http.StatusConflict, "判据 "+order.Verdict+"，不放行主侧（只能重判或回滚）")
			return
		}
		if order.Verdict != release.VerdictPass && !s.observingExpired(order) {
			writeErr(w, http.StatusConflict, "判据未 PASS 且观察窗未到点（截止 "+order.ObservingUntil+"），到点后可直接放行")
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
		// 只 sync 主侧（不写 git）；等收敛在后台跑。
		s.goReleaseExec(r.Context(), func(ctx context.Context) error {
			return s.finishLeg(ctx, order, app, release.LegMain, releaseOrderTarget(order), "", execID)
		})
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "state": release.StatePromotingMain})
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
			// 单侧应用没有 next key（before 里也只有 main key）
			if v := before[app.Sides.Main.Key]; v != "" {
				prevVer = v
			}
		}
		single := release.IsSingleSide(app)
		res, err := s.gitWriter.CommitKeys(r.Context(), repo, sets,
			release.RollbackMessageForSide(single, app.ID, prevVer, order.ID), id.DisplayName(), id.Email)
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
		// 只 sync 已同步过的侧：observing（或 failed@next）只退小流量侧；promoting_main/succeeded/failed@main 两侧；
		// 单侧应用没有 next 侧 → 只有主侧（ADR 0008）。
		sides := []string{release.LegNext}
		if order.State != release.StateObserving &&
			!(order.State == release.StateFailed && order.CurrentLeg == release.LegNext) {
			sides = append(sides, release.LegMain)
		}
		if release.IsSingleSide(app) {
			sides = []string{release.LegMain}
		}
		_ = s.audit.Record(r.Context(), id.Email, id.ID, "release.order.rollback", "release_order", order.ID, map[string]any{
			"rollbackCommit": res.CommitSHA,
		})
		// 回滚 commit + 迁移（→ rolling_back）同步完成；只 sync 已同步过的侧、等收敛在后台跑。
		s.goReleaseExec(r.Context(), func(ctx context.Context) error {
			return s.finishRollback(ctx, order, app, before, sides, res.CommitSHA)
		})
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "state": release.StateRollingBack, "rollbackCommit": res.CommitSHA})
	})(w, r)
}

// finishRollback 等根 gitops App 渲染回滚 commit → 依次 sync 已同步过的侧并等收敛
// → rolling_back 收尾到 rolled_back / failed。在后台 goroutine 里跑（goReleaseExec）。
//
// commit（回滚 commit sha）非空时必须先等根 App 同步到它：不等会拿回滚前的旧 spec 再 sync 一遍，
// Synced+Healthy「假收敛」后判 rolled_back，但集群没回滚（2026-12-30 authsphere 回滚踩到）。
func (s *Server) finishRollback(ctx context.Context, order *release.Order, app *release.ReleaseApp, before map[string]string, sides []string, commit string) error {
	if err := s.waitRootRender(ctx, commit); err != nil {
		fctx, cancel := finalizeCtx(ctx)
		_ = s.relStore.TransitionOrder(fctx, release.OrderTransition{
			OrderID: order.ID, AppID: order.AppID, From: release.StateRollingBack,
			To: release.StateFailed, Action: release.ActionFail, Actor: "system",
			Detail: map[string]any{"error": err.Error()},
		})
		cancel()
		return err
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
		if _, err := s.syncAndWait(ctx, argoApp, expected); err != nil {
			fctx, cancel := finalizeCtx(ctx)
			_ = s.relStore.TransitionOrder(fctx, release.OrderTransition{
				OrderID: order.ID, AppID: order.AppID, From: release.StateRollingBack,
				To: release.StateFailed, Action: release.ActionFail, Actor: "system",
				Detail: map[string]any{"error": err.Error()},
			})
			cancel()
			return err
		}
	}
	return s.relStore.TransitionOrder(ctx, release.OrderTransition{
		OrderID: order.ID, AppID: order.AppID, From: release.StateRollingBack,
		To: release.StateRolledBack, Action: release.ActionRollbackDone, Actor: "system",
	})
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
		// 单侧应用只走主侧 leg（ADR 0008）：失败当前 leg 必是 main
		if release.IsSingleSide(app) {
			action = release.ActionRetryMain
		}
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
		if order.CurrentLeg == release.LegMain || release.IsSingleSide(app) {
			leg = release.LegMain
			argoApp = app.Sides.Main.ArgoApp
			execAction = "main"
		}
		execID, _ := s.relStore.AddExecution(r.Context(), release.Execution{
			OrderID: order.ID, Action: execAction, CommitSHA: order.CommitSHA,
			ArgoApp: argoApp, Status: "running",
		})
		// 重试不重写 git：只重新 sync 该侧 / 等收敛，在后台跑。
		s.goReleaseExec(r.Context(), func(ctx context.Context) error {
			return s.finishLeg(ctx, order, app, leg, releaseOrderTarget(order), "", execID)
		})
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "state": to})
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
