package core

// 执行器动作测试（start / release / rollback / retry / judge）：
// fakeGitWriter 模拟 commit（并在提交时把「根 gitops App 渲染 targetRevision」也模拟出来），
// fakeArgo 模拟 GetApp / Sync（Sync 后收敛）。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/authz"
	"github.com/haobinfei/ops-hub/internal/core/release"
)

type fakeCommit struct {
	sets        map[string]string
	msg         string
	authorName  string
	authorEmail string
}

type fakeGitWriter struct {
	values    map[string]string
	committed []fakeCommit
	readErr   error
	commitErr error
	onCommit  func(sets map[string]string)
}

func (f *fakeGitWriter) CommitKeys(_ context.Context, _ release.Repo, sets map[string]string, msg, authorName, authorEmail string) (release.CommitResult, error) {
	if f.commitErr != nil {
		return release.CommitResult{}, f.commitErr
	}
	before := map[string]string{}
	for k, v := range sets {
		before[k] = f.values[k]
		f.values[k] = v
	}
	f.committed = append(f.committed, fakeCommit{sets: sets, msg: msg, authorName: authorName, authorEmail: authorEmail})
	if f.onCommit != nil {
		f.onCommit(sets)
	}
	n := len(f.committed)
	return release.CommitResult{
		BeforeSHA: fmt.Sprintf("before-%d", n),
		CommitSHA: fmt.Sprintf("sha-%d", n),
		Before:    before,
	}, nil
}

func (f *fakeGitWriter) ReadValues(_ context.Context, _ release.Repo, keys []string) (map[string]string, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := map[string]string{}
	for _, k := range keys {
		out[k] = f.values[k]
	}
	return out, nil
}

type fakeArgo struct {
	apps     map[string]*release.ArgoAppStatus
	synced   []string
	syncErr  error
	getCalls int
	// listApps 显式指定 ListApps 返回值；nil 时按 apps 的 key 生成（名字升序）
	listApps []release.ArgoAppInfo
}

// ListApps 返回 Application 列表（给 /api/v1/delivery/argo-apps 用例）。
func (f *fakeArgo) ListApps(_ context.Context) ([]release.ArgoAppInfo, error) {
	if f.listApps != nil {
		return f.listApps, nil
	}
	names := make([]string, 0, len(f.apps))
	for n := range f.apps {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]release.ArgoAppInfo, 0, len(names))
	for _, n := range names {
		out = append(out, release.ArgoAppInfo{Name: n})
	}
	return out, nil
}

func (f *fakeArgo) GetApp(_ context.Context, name string) (*release.ArgoAppStatus, error) {
	f.getCalls++
	st, ok := f.apps[name]
	if !ok {
		return nil, fmt.Errorf("Application %s 不存在", name)
	}
	cp := *st
	return &cp, nil
}

func (f *fakeArgo) Sync(_ context.Context, name string, prune bool) error {
	if f.syncErr != nil {
		return f.syncErr
	}
	st, ok := f.apps[name]
	if !ok {
		return fmt.Errorf("Application %s 不存在", name)
	}
	f.synced = append(f.synced, name)
	st.SyncStatus = "Synced"
	st.HealthStatus = "Healthy"
	st.Revision = st.TargetRevision
	return nil
}

// newExecTestServer 构造带 fake gitWriter / argo 的 Server（超时调小，时钟固定）。
func newExecTestServer(t *testing.T) (*Server, *fakeReleaseStore, *fakeGitWriter, *fakeArgo) {
	t.Helper()
	t.Setenv("RELEASE_GITOPS_TOKEN", "env-secret")
	s, f := newRelServer(t, []string{
		authz.ReleaseRead, authz.ReleaseCreate, authz.ReleaseApprove, authz.ReleaseRollback, authz.ReleaseAdmin,
	}, nil)
	gw := &fakeGitWriter{values: map[string]string{
		"serving.chartVersion.next": "0.7.0",
		"serving.chartVersion.main": "0.7.0",
	}}
	ar := &fakeArgo{apps: map[string]*release.ArgoAppStatus{
		"test-serving-next": {Name: "test-serving-next", SyncStatus: "OutOfSync", HealthStatus: "Healthy", Revision: "0.7.0", TargetRevision: "0.7.0"},
		"test-serving":      {Name: "test-serving", SyncStatus: "OutOfSync", HealthStatus: "Healthy", Revision: "0.7.0", TargetRevision: "0.7.0"},
	}}
	// 模拟根 gitops App 渲染：commit 改了哪个 key，就把对应 Application 的 targetRevision 翻过去
	gw.onCommit = func(sets map[string]string) {
		if v, ok := sets["serving.chartVersion.next"]; ok {
			ar.apps["test-serving-next"].TargetRevision = v
		}
		if v, ok := sets["serving.chartVersion.main"]; ok {
			ar.apps["test-serving"].TargetRevision = v
		}
	}
	s.gitWriter = gw
	s.argoClient = ar
	s.argoPoll = time.Millisecond
	s.releaseConvergeTimeout = 80 * time.Millisecond
	s.releaseObserveWindow = 30 * time.Minute
	s.now = func() time.Time { return time.Date(2026, 12, 29, 21, 0, 0, 0, time.UTC) }
	seedServingApp(f)
	return s, f, gw, ar
}

func seedServingApp(f *fakeReleaseStore) {
	f.apps["serving"] = &release.ReleaseApp{
		ID: "serving", Name: "社区主站", Owner: "serving-team", VersionMode: release.VersionModeLocked, Enabled: true,
		Repo: release.Repo{URL: "github.com/haobinfei/gitops", Branch: "master", File: "values.yaml",
			Auth: release.RepoAuth{Mode: release.AuthModeSSH, Source: release.CredSourceEnv, EnvRef: "RELEASE_GITOPS_TOKEN"}},
		Components: []release.Component{{ID: "serving", VersionSource: release.VersionSource{Type: "helm", Chart: "serving"}}},
		Sides: release.Sides{
			Next: release.SideTarget{Key: "serving.chartVersion.next", ArgoApp: "test-serving-next"},
			Main: release.SideTarget{Key: "serving.chartVersion.main", ArgoApp: "test-serving"},
		},
	}
}

func seedOrder(f *fakeReleaseStore, id, state string) {
	f.orders[id] = &release.Order{
		ID: id, AppID: "serving", VersionMode: release.VersionModeLocked,
		Components:   []release.OrderComponent{{Component: "serving", Version: "0.8.0"}},
		VersionLabel: "0.8.0", State: state, CreatedBy: "wang@example.com",
	}
}

func TestReleaseStartCommitsBothSidesThenSyncsNext(t *testing.T) {
	s, f, gw, ar := newExecTestServer(t)
	seedOrder(f, "R-1", release.StateApproved)

	rec := relReq(t, s, "POST", "/api/v1/releases/R-1/start", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start 应 202（受理后后台等收敛），得到 %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["state"] != release.StatePromotingNext || body["commitSha"] != "sha-1" {
		t.Fatalf("start 返回不对：%v", body)
	}
	// 后台执行段完成后，单应到 observing
	s.releaseWG.Wait()
	if got := f.orders["R-1"].State; got != release.StateObserving {
		t.Fatalf("后台收尾后应 observing，实际 %s", got)
	}
	// 一次 commit 写两侧 key
	if len(gw.committed) != 1 {
		t.Fatalf("应只 commit 一次，实际 %d", len(gw.committed))
	}
	c := gw.committed[0]
	if len(c.sets) != 2 || c.sets["serving.chartVersion.next"] != "0.8.0" || c.sets["serving.chartVersion.main"] != "0.8.0" {
		t.Fatalf("commit 应写两侧 key：%v", c.sets)
	}
	if c.msg != "release(serving): next+main 0.8.0 (R-1)" || c.authorName != "王锐" || c.authorEmail != "wang@example.com" {
		t.Fatalf("commit 信息不对：%+v", c)
	}
	// 只 sync 了小流量侧
	if len(ar.synced) != 1 || ar.synced[0] != "test-serving-next" {
		t.Fatalf("start 只该 sync 小流量侧：%v", ar.synced)
	}
	o := f.orders["R-1"]
	if o.State != release.StateObserving || o.CommitSHA != "sha-1" || o.ObservingUntil == "" {
		t.Fatalf("单状态不对：%+v", o)
	}
	if o.CurrentLeg != release.LegMain {
		t.Fatalf("observing 时 current_leg 应为 main：%q", o.CurrentLeg)
	}
	ex := f.execs["R-1"]
	if len(ex) != 1 || ex[0].Action != "next" || ex[0].Status != "succeeded" || ex[0].ArgoRevision != "0.8.0" {
		t.Fatalf("执行记录不对：%+v", ex)
	}
}

func TestReleaseStartNoChangeConflict(t *testing.T) {
	s, f, gw, _ := newExecTestServer(t)
	seedOrder(f, "R-2", release.StateApproved)
	// gitops 里已经是 0.8.0 → 没有要写的 key → 409，不 commit
	gw.values["serving.chartVersion.next"] = "0.8.0"
	gw.values["serving.chartVersion.main"] = "0.8.0"
	rec := relReq(t, s, "POST", "/api/v1/releases/R-2/start", "")
	if rec.Code != 409 {
		t.Fatalf("无变更应 409，得到 %d: %s", rec.Code, rec.Body.String())
	}
	if len(gw.committed) != 0 {
		t.Fatal("不应产生 commit")
	}
}

func TestReleaseStartFailsWhenRootAppNotRendered(t *testing.T) {
	s, f, gw, _ := newExecTestServer(t)
	seedOrder(f, "R-3", release.StateApproved)
	gw.onCommit = nil // 不模拟根 gitops App 渲染 targetRevision
	s.releaseConvergeTimeout = 20 * time.Millisecond
	s.argoPoll = 2 * time.Millisecond
	rec := relReq(t, s, "POST", "/api/v1/releases/R-3/start", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start 受理应 202，得到 %d: %s", rec.Code, rec.Body.String())
	}
	s.releaseWG.Wait()
	if got := f.orders["R-3"].State; got != release.StateFailed {
		t.Fatalf("收敛超时应转 failed，实际 %s", got)
	}
	ex := f.execs["R-3"]
	if len(ex) != 1 || ex[0].Status != "failed" || ex[0].Message == "" {
		t.Fatalf("执行记录应 failed 且有原因：%+v", ex)
	}
}

func TestReleaseFlowJudgePassThenReleaseSyncsMainOnly(t *testing.T) {
	s, f, gw, ar := newExecTestServer(t)
	seedOrder(f, "R-10", release.StateApproved)
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-10/start", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	s.releaseWG.Wait()
	if f.orders["R-10"].State != release.StateObserving {
		t.Fatalf("start 后台收尾后应 observing：%s", f.orders["R-10"].State)
	}

	// 判据未 PASS 不能放行
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-10/release", ""); rec.Code != 409 {
		t.Fatalf("verdict 非 PASS 应 409，得到 %d", rec.Code)
	}
	// judge PASS（停在 observing）
	rec := relReq(t, s, "POST", "/api/v1/releases/R-10/judge", `{"verdict":"PASS"}`)
	if rec.Code != 200 {
		t.Fatalf("judge: %d %s", rec.Code, rec.Body.String())
	}
	if f.orders["R-10"].State != release.StateObserving || f.orders["R-10"].Verdict != release.VerdictPass {
		t.Fatalf("judge PASS 后状态/verdict 不对：%+v", f.orders["R-10"])
	}
	// 放行 → 只 sync 主侧、不新 commit（后台等收敛后转 succeeded）
	rec = relReq(t, s, "POST", "/api/v1/releases/R-10/release", "")
	if rec.Code != http.StatusAccepted || decodeBody(t, rec)["state"] != release.StatePromotingMain {
		t.Fatalf("release 应 202 promoting_main：%d %s", rec.Code, rec.Body.String())
	}
	s.releaseWG.Wait()
	if len(gw.committed) != 1 {
		t.Fatalf("release 不应产生新 commit，commit 次数=%d", len(gw.committed))
	}
	if len(ar.synced) != 2 || ar.synced[0] != "test-serving-next" || ar.synced[1] != "test-serving" {
		t.Fatalf("sync 顺序应为 next → main：%v", ar.synced)
	}
	o := f.orders["R-10"]
	if o.State != release.StateSucceeded {
		t.Fatalf("单应为 succeeded：%s", o.State)
	}
	ex := f.execs["R-10"]
	if len(ex) != 2 || ex[0].Action != "next" || ex[1].Action != "main" {
		t.Fatalf("应两条执行记录 next/main：%+v", ex)
	}
	if ex[1].CommitSHA != ex[0].CommitSHA {
		t.Fatalf("main 执行记录应照抄本单 commit：%+v", ex)
	}
}

// L4 自动判据未接入前：观察窗到点后审批人可直接放行（verdict 留空）；
// 未到点 409；FAIL / INCONCLUSIVE 即便到点也禁止（只能重判或回滚）。
func TestReleaseDirectNeedsObserveWindowOrPass(t *testing.T) {
	s, f, _, ar := newExecTestServer(t) // s.now 固定为 2026-12-29 21:00 UTC
	ar.apps["test-serving"].TargetRevision = "0.8.0"

	// 观察窗已到点（20:30）、verdict 未判 → 可直接放行（只 sync 主侧）
	seedOrder(f, "R-60", release.StateObserving)
	f.orders["R-60"].ObservingUntil = "2026-12-29 20:30"
	rec := relReq(t, s, "POST", "/api/v1/releases/R-60/release", "")
	if rec.Code != http.StatusAccepted || decodeBody(t, rec)["state"] != release.StatePromotingMain {
		t.Fatalf("到点后未判也可直接放行：%d %s", rec.Code, rec.Body.String())
	}
	s.releaseWG.Wait()
	if got := f.orders["R-60"].State; got != release.StateSucceeded {
		t.Fatalf("直接放行后应收敛到 succeeded，实际 %s", got)
	}
	if len(ar.synced) != 1 || ar.synced[0] != "test-serving" {
		t.Fatalf("放行应只 sync 主侧：%v", ar.synced)
	}

	// 观察窗未到点（21:30）、verdict 未判 → 409
	seedOrder(f, "R-61", release.StateObserving)
	f.orders["R-61"].ObservingUntil = "2026-12-29 21:30"
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-61/release", ""); rec.Code != http.StatusConflict {
		t.Fatalf("观察窗未到点应 409，得到 %d: %s", rec.Code, rec.Body.String())
	}

	// INCONCLUSIVE 即使到点也禁止放行
	seedOrder(f, "R-62", release.StateObserving)
	f.orders["R-62"].ObservingUntil = "2026-12-29 20:00"
	f.orders["R-62"].Verdict = release.VerdictInconclusive
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-62/release", ""); rec.Code != http.StatusConflict {
		t.Fatalf("INCONCLUSIVE 应 409，得到 %d", rec.Code)
	}
}

func TestReleaseJudgeFailMovesToFailedAndBlocksRelease(t *testing.T) {
	s, f, _, _ := newExecTestServer(t)
	seedOrder(f, "R-11", release.StateObserving)
	rec := relReq(t, s, "POST", "/api/v1/releases/R-11/judge", `{"verdict":"FAIL"}`)
	if rec.Code != 200 || decodeBody(t, rec)["state"] != release.StateFailed {
		t.Fatalf("judge FAIL 应转 failed：%d %s", rec.Code, rec.Body.String())
	}
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-11/release", ""); rec.Code != 409 {
		t.Fatalf("failed 单不允许 release：%d", rec.Code)
	}
	// 非法 verdict → 400；非 observing  judge → 409
	seedOrder(f, "R-12", release.StateObserving)
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-12/judge", `{"verdict":"OK"}`); rec.Code != 400 {
		t.Fatalf("非法 verdict 应 400，得到 %d", rec.Code)
	}
	seedOrder(f, "R-13", release.StateDraft)
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-13/judge", `{"verdict":"PASS"}`); rec.Code != 409 {
		t.Fatalf("非 observing judge 应 409，得到 %d", rec.Code)
	}
}

func TestReleaseRollbackFromObservingSyncsNextOnly(t *testing.T) {
	s, f, gw, ar := newExecTestServer(t)
	seedOrder(f, "R-20", release.StateObserving)
	f.orders["R-20"].CommitSHA = "sha-old"
	gw.values["serving.chartVersion.next"] = "0.8.0"
	gw.values["serving.chartVersion.main"] = "0.8.0"
	ar.apps["test-serving-next"].Revision = "0.8.0"
	ar.apps["test-serving"].Revision = "0.8.0"
	ar.apps["test-serving-next"].TargetRevision = "0.8.0"
	ar.apps["test-serving"].TargetRevision = "0.8.0"
	// 历史 start 事件里带着 commit 前旧值
	f.events["R-20"] = []release.Event{{
		OrderID: "R-20", Action: "start", Actor: "wang@example.com",
		Detail: map[string]any{"before": map[string]any{
			"serving.chartVersion.next": "0.7.0",
			"serving.chartVersion.main": "0.7.0",
		}},
	}}

	rec := relReq(t, s, "POST", "/api/v1/releases/R-20/rollback", "")
	if rec.Code != http.StatusAccepted || decodeBody(t, rec)["state"] != release.StateRollingBack {
		t.Fatalf("rollback 受理应 202 rolling_back：%d %s", rec.Code, rec.Body.String())
	}
	s.releaseWG.Wait()
	if got := f.orders["R-20"].State; got != release.StateRolledBack {
		t.Fatalf("回滚后台收尾后应 rolled_back，实际 %s", got)
	}
	if len(gw.committed) != 1 {
		t.Fatalf("回滚应产生 1 个 commit，实际 %d", len(gw.committed))
	}
	if sets := gw.committed[0].sets; sets["serving.chartVersion.next"] != "0.7.0" || sets["serving.chartVersion.main"] != "0.7.0" {
		t.Fatalf("回滚应恢复两侧旧值：%v", sets)
	}
	if gw.committed[0].msg != "rollback(serving): next+main 0.7.0 (R-20)" {
		t.Fatalf("回滚 message 不对：%s", gw.committed[0].msg)
	}
	// observing 期只 sync 过小流量侧 → 只退 next
	if len(ar.synced) != 1 || ar.synced[0] != "test-serving-next" {
		t.Fatalf("observing 回滚只该 sync next：%v", ar.synced)
	}
	o := f.orders["R-20"]
	if o.State != release.StateRolledBack || o.RollbackCommit != "sha-1" {
		t.Fatalf("单状态不对：%+v", o)
	}
}

func TestReleaseRollbackFromSucceededSyncsBothSides(t *testing.T) {
	s, f, gw, ar := newExecTestServer(t)
	seedOrder(f, "R-21", release.StateSucceeded)
	gw.values["serving.chartVersion.next"] = "0.8.0"
	gw.values["serving.chartVersion.main"] = "0.8.0"
	ar.apps["test-serving-next"].TargetRevision = "0.8.0"
	ar.apps["test-serving"].TargetRevision = "0.8.0"
	ar.apps["test-serving-next"].Revision = "0.8.0"
	ar.apps["test-serving"].Revision = "0.8.0"
	f.events["R-21"] = []release.Event{{
		OrderID: "R-21", Action: "start",
		Detail: map[string]any{"before": map[string]any{
			"serving.chartVersion.next": "0.7.0",
			"serving.chartVersion.main": "0.7.0",
		}},
	}}
	rec := relReq(t, s, "POST", "/api/v1/releases/R-21/rollback", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("rollback: %d %s", rec.Code, rec.Body.String())
	}
	s.releaseWG.Wait()
	if len(ar.synced) != 2 {
		t.Fatalf("succeeded 回滚应两侧都 sync：%v", ar.synced)
	}
	if f.orders["R-21"].State != release.StateRolledBack {
		t.Fatalf("状态应为 rolled_back：%s", f.orders["R-21"].State)
	}
}

func TestReleaseRetryFromFailedDoesNotReCommit(t *testing.T) {
	s, f, gw, ar := newExecTestServer(t)
	seedOrder(f, "R-30", release.StateFailed)
	f.orders["R-30"].CurrentLeg = release.LegNext
	f.orders["R-30"].CommitSHA = "sha-existing"
	ar.apps["test-serving-next"].TargetRevision = "0.8.0"

	rec := relReq(t, s, "POST", "/api/v1/releases/R-30/retry", "")
	if rec.Code != http.StatusAccepted || decodeBody(t, rec)["state"] != release.StatePromotingNext {
		t.Fatalf("retry 受理应 202 promoting_next：%d %s", rec.Code, rec.Body.String())
	}
	s.releaseWG.Wait()
	if got := f.orders["R-30"].State; got != release.StateObserving {
		t.Fatalf("retry 后台收尾后应 observing，实际 %s", got)
	}
	if len(gw.committed) != 0 {
		t.Fatalf("retry 不应重写 git：%d", len(gw.committed))
	}
	if len(ar.synced) != 1 || ar.synced[0] != "test-serving-next" {
		t.Fatalf("retry 应重新 sync next：%v", ar.synced)
	}
	if rec := relReq(t, s, "POST", "/api/v1/releases/R-30/retry", ""); rec.Code != 409 {
		t.Fatalf("非 failed 不能 retry：%d", rec.Code)
	}
}

// blockingArgo 的 GetApp 卡在 gate 上，模拟「后台还在等收敛，客户端/网关先断开」。
type blockingArgo struct {
	*fakeArgo
	gate chan struct{}
}

func (b *blockingArgo) GetApp(ctx context.Context, name string) (*release.ArgoAppStatus, error) {
	select {
	case <-b.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.fakeArgo.GetApp(ctx, name)
}

// 回归（issue #5 演练暴露的僵尸单）：网关 504 先断 → 请求 ctx 被取消。
// 执行段用 WithoutCancel 派生 ctx 在后台跑，不能被阻断，必须正常收尾到 observing。
func TestReleaseStartContinuesAfterClientCancel(t *testing.T) {
	s, f, _, ar := newExecTestServer(t)
	seedOrder(f, "R-40", release.StateApproved)
	gate := make(chan struct{})
	s.argoClient = &blockingArgo{fakeArgo: ar, gate: gate}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/api/v1/releases/R-40/start", nil)
	req = req.WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: "opshub_sid", Value: testCookie})
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start 受理应 202，得到 %d: %s", rec.Code, rec.Body.String())
	}
	// 模拟客户端/网关先断开：取消请求 ctx，再放行后台等待
	cancel()
	close(gate)
	s.releaseWG.Wait()
	if got := f.orders["R-40"].State; got != release.StateObserving {
		t.Fatalf("客户端断开不应影响后台收尾（应 observing），实际 %s", got)
	}
	if ex := f.execs["R-40"]; len(ex) != 1 || ex[0].Status != "succeeded" {
		t.Fatalf("执行记录应 succeeded：%+v", ex)
	}
}

// 向导「绑定 Argo CD 应用」：从 Argo CD 现查列表（不再手填猜名）。
func TestListArgoAppsForWizard(t *testing.T) {
	s, _, _, ar := newExecTestServer(t)
	ar.listApps = []release.ArgoAppInfo{
		{Name: "portal", Project: "default", Namespace: "portal"},
		{Name: "test-serving", Project: "gitops", Namespace: "serving", ReleaseUnit: "serving"},
		{Name: "test-serving-next", Project: "gitops", Namespace: "serving-next", ReleaseUnit: "serving"},
	}
	rec := relReq(t, s, "GET", "/api/v1/delivery/argo-apps", "")
	if rec.Code != 200 {
		t.Fatalf("应 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	apps, _ := decodeBody(t, rec)["apps"].([]any)
	if len(apps) != 3 {
		t.Fatalf("应返回 3 个 Application：%s", rec.Body.String())
	}
	// 按 releaseUnit 过滤（向导按应用 id 推荐同发布单元的两侧 Application）
	rec = relReq(t, s, "GET", "/api/v1/delivery/argo-apps?releaseUnit=serving", "")
	apps, _ = decodeBody(t, rec)["apps"].([]any)
	if len(apps) != 2 {
		t.Fatalf("releaseUnit=serving 应 2 个：%s", rec.Body.String())
	}
	// 非管理员 → 403
	s2, _ := newRelServer(t, []string{authz.ReleaseRead}, nil)
	if rec := relReq(t, s2, "GET", "/api/v1/delivery/argo-apps", ""); rec.Code != 403 {
		t.Fatalf("无 release:admin 应 403，得到 %d", rec.Code)
	}
}

func TestParseCommitter(t *testing.T) {
	cases := []struct{ in, name, email string }{
		{"", "ops-hub", "release-bot@ss-vip.cn"},
		{"ops-hub <release-bot@ss-vip.cn>", "ops-hub", "release-bot@ss-vip.cn"},
		{"发布机器人 <bot@x.cn>", "发布机器人", "bot@x.cn"},
		{"bot@x.cn", "ops-hub", "bot@x.cn"},
	}
	for _, c := range cases {
		n, e := parseCommitter(c.in)
		if n != c.name || e != c.email {
			t.Errorf("parseCommitter(%q) = %q,%q 期望 %q,%q", c.in, n, e, c.name, c.email)
		}
	}
}
