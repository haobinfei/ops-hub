package exec

// Runner：抢任务 → 准备目录 → 跑 terraform → 回写结果。
//
// 它刻意不做的事：
//   - 不自动 apply 漂移（漂移说明有人绕过平台，自动收敛会把证据抹掉）；
//   - 不重试失败的 apply（state 可能已经写了一半，重试前必须人看）；
//   - 不向仓库目录写任何文件（backend 配置与 tfvars 都在仓库之外生成）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/haobinfei/ops-hub/internal/iac"
	"github.com/haobinfei/ops-hub/internal/iac/artifact"
)

type Config struct {
	Terraform     string
	WorkRoot      string
	GitToken      string
	GitUser       string
	Artifacts     artifact.Store
	Store         *iac.Store
	PlanTimeout   time.Duration
	ApplyTimeout  time.Duration
	ClaimInterval time.Duration
	QueueTimeout  time.Duration

	// 自建 OIDC 联邦（集群不是 ACK 时替代 RRSA）：客户端凭据换 token，
	// 再由 provider 拿 token 换云角色临时凭证。
	OIDCTokenURL     string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCProviderARN  string

	BackendBucket    string
	BackendEndpoint  string
	BackendRegion    string
	BackendAccessKey string
	BackendSecretKey string
}

type Runner struct {
	cfg Config

	// token 与 STS 凭据都按进程共享：一个 apply 可能跑几十分钟，
	// 中途不能因为过期而失败。
	tokenOnce sync.Once
	tokens    *tokenSource
	exchange  *oidcExchange
}

func New(cfg Config) *Runner {
	if cfg.Terraform == "" {
		cfg.Terraform = "terraform"
	}
	if cfg.PlanTimeout <= 0 {
		cfg.PlanTimeout = 20 * time.Minute
	}
	if cfg.ApplyTimeout <= 0 {
		cfg.ApplyTimeout = 60 * time.Minute
	}
	if cfg.ClaimInterval <= 0 {
		cfg.ClaimInterval = 3 * time.Second
	}
	if cfg.QueueTimeout <= 0 {
		cfg.QueueTimeout = 30 * time.Minute
	}
	return &Runner{cfg: cfg}
}

// Loop 一直跑到 ctx 取消。
//
// 单进程串行执行：terraform 是 IO 密集的，同一时刻跑两个只会互相抢云 API 配额。
// 要提吞吐就多起副本，每个副本仍一次只跑一个 run。
func (r *Runner) Loop(ctx context.Context) error {
	lastSweep := time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		id, err := r.cfg.Store.Claim(ctx)
		if err != nil {
			log.Printf("取任务失败: %v", err)
			if !sleep(ctx, r.cfg.ClaimInterval) {
				return ctx.Err()
			}
			continue
		}
		if id == "" {
			// 排队超时清扫：没有这一步，一个没有 runner 在线的环境会让「运行中」
			// 永远转圈，而用户以为是 terraform 慢。
			if time.Since(lastSweep) > time.Minute {
				if n, err := r.cfg.Store.MarkQueueTimeout(ctx, r.cfg.QueueTimeout); err == nil && n > 0 {
					log.Printf("清理排队超时 run %d 条", n)
				}
				lastSweep = time.Now()
			}
			if !sleep(ctx, r.cfg.ClaimInterval) {
				return ctx.Err()
			}
			continue
		}
		r.executeOne(ctx, id)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (r *Runner) executeOne(parent context.Context, runID string) {
	run, err := r.cfg.Store.Run(parent, runID)
	if err != nil {
		log.Printf("读取 run %s 失败: %v", runID, err)
		return
	}
	ws, err := r.cfg.Store.Workspace(parent, run.WorkspaceID)
	if err != nil {
		r.fail(parent, runID, "读取工作区失败: "+err.Error())
		return
	}
	log.Printf("开始 run %s（%s / %s）", runID, ws.Name, run.Kind)
	if err := r.execute(parent, run, ws); err != nil {
		log.Printf("run %s 未成功: %v", runID, err)
	}
}

func (r *Runner) execute(parent context.Context, run iac.Run, ws iac.Workspace) error {
	acct, err := r.cfg.Store.Account(parent, ws.AccountID)
	if err != nil {
		r.fail(parent, run.ID, "读取云账号失败: "+err.Error())
		return err
	}

	timeout := r.cfg.PlanTimeout
	if run.Kind == iac.KindApply || run.Kind == iac.KindDestroy {
		timeout = r.cfg.ApplyTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	// 取消：轮询数据库。不能只改 DB 状态 —— 不杀进程，它会继续 apply 并回写结果。
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				if v, err := r.cfg.Store.CancelRequested(context.Background(), run.ID); err == nil && v {
					cancel()
					return
				}
			}
		}
	}()

	work, err := os.MkdirTemp(r.cfg.WorkRoot, "iac-")
	if err != nil {
		r.fail(parent, run.ID, "创建临时目录失败: "+err.Error())
		return err
	}
	// 目录里有 tfvars（含密钥）与 plan 文件，必须清掉
	defer func() { _ = os.RemoveAll(work) }()

	repoDir := filepath.Join(work, "repo")
	logKey := ws.Name + "/" + run.ID + ".log"
	sink := newLogSink(r.cfg.Artifacts, logKey)
	stopSink := sink.runTicker(parent, 3*time.Second)
	defer stopSink()
	defer func() { _ = r.cfg.Store.SetLogKey(context.Background(), run.ID, logKey) }()

	ref := run.Ref
	if ref == "" {
		ref = ws.DefaultRef
	}
	wantSHA, planRun, err := r.resolveTarget(ctx, run, ws, &ref)
	if err != nil {
		// 漂移检测跑不起来时必须是 unknown，不能算 clean ——
		// 「监控自己坏了」和「没有漂移」是两个不同的结论。
		if run.Kind == iac.KindDrift {
			_ = r.cfg.Store.SetDriftResult(parent, ws.ID, iac.DriftUnknown, nil)
		}
		r.failWithLog(parent, run, sink, err.Error())
		return err
	}

	env, err := r.tfEnv(ctx, work, acct)
	if err != nil {
		r.failWithLog(parent, run, sink, err.Error())
		return err
	}
	tf := &tfRunner{bin: r.cfg.Terraform, dir: repoDir, env: env, out: sink}

	fmt.Fprintf(sink, "== 工作区 %s（%s/%s）\n", ws.Name, acct.Provider, ws.Env)
	fmt.Fprintf(sink, "== 仓库 %s  目录 %s  引用 %s\n", ws.RepoURL, orRoot(ws.Path), ref)

	depth := 1
	if wantSHA != "" {
		depth = 50 // 要 checkout 历史提交时必须多取一点
	}
	sha, err := checkout(ctx, checkoutOpts{
		RepoURL: ws.RepoURL, Ref: ref, SHA: wantSHA, Token: r.cfg.GitToken, User: r.cfg.GitUser,
		Dir: repoDir, Out: sink, Depth: depth,
	})
	if err != nil {
		r.failWithLog(parent, run, sink, "拉取代码失败: "+err.Error())
		return err
	}
	fmt.Fprintf(sink, "== 提交 %s\n\n", sha)
	if wantSHA != "" && sha != wantSHA && !strings.HasPrefix(sha, wantSHA) {
		// 悄悄在别的提交上 apply 是最坏的一种错：计划是 A，执行是 B，而日志看起来正常。
		msg := fmt.Sprintf("提交不一致：期望 %s，实际 %s。请确认该提交仍可拉取", short(wantSHA), short(sha))
		r.failWithLog(parent, run, sink, msg)
		return fmt.Errorf("%s", msg)
	}

	workDir := filepath.Join(repoDir, ws.Path)
	if _, err := os.Stat(workDir); err != nil {
		r.failWithLog(parent, run, sink, "仓库里没有目录 "+orRoot(ws.Path))
		return err
	}
	tf.dir = workDir

	// tfvars 写到工作目录之外，用 -var-file 传绝对路径：
	// 仓库目录里除了 Git 里的文件不该出现任何生成物，否则「本地与平台不一致」。
	varFiles, err := r.writeVars(work, ws)
	if err != nil {
		r.failWithLog(parent, run, sink, err.Error())
		return err
	}
	backendKey := ws.BackendKey
	if backendKey == "" {
		backendKey = iac.BackendKey(acct.Provider, ws.Env, ws.Name)
	}
	beFile, err := backendFile(work, backendOpts{
		Bucket: r.cfg.BackendBucket, Key: backendKey + "/terraform.tfstate",
		Region: r.cfg.BackendRegion, Endpoint: r.cfg.BackendEndpoint,
		AccessKey: r.cfg.BackendAccessKey, SecretKey: r.cfg.BackendSecretKey,
	})
	if err != nil {
		r.failWithLog(parent, run, sink, "生成后端配置失败: "+err.Error())
		return err
	}

	fmt.Fprintf(sink, "== terraform init\n")
	if code, err := tf.run(ctx, "init", "-input=false", "-no-color", "-backend-config="+beFile); err != nil || code != 0 {
		msg := fmt.Sprintf("terraform init 失败（exit %d）", code)
		if err != nil {
			msg += ": " + err.Error()
		}
		r.failWithLog(parent, run, sink, msg)
		return err
	}
	// 最贵的一种静默错误：仓库里没有 backend 块，init 会退回本地 state。
	// 表面上 plan/apply 都成功，但 state 在 Pod 里，重启即丢 ——
	// 下一次 apply 会把线上所有资源当废弃资源重建。
	if got := backendType(workDir); got != "s3" {
		msg := fmt.Sprintf("代码里没有 backend \"s3\" {} 块（当前后端：%s）。"+
			"state 会写到 Pod 本地，重启后丢失并导致资源被重复创建", orEmpty(got))
		r.failWithLog(parent, run, sink, msg)
		return fmt.Errorf("%s", msg)
	}

	planFile := filepath.Join(work, "tfplan")
	switch run.Kind {
	case iac.KindApply:
		if err := r.applyExisting(ctx, tf, sink, run, planRun, ws.Name, planFile); err != nil {
			return err
		}
	case iac.KindDestroy:
		if err := r.runPlan(ctx, tf, sink, planFile, true, varFiles); err != nil {
			r.failWithLog(parent, run, sink, err.Error())
			return err
		}
		_ = r.cfg.Store.StartPhase(parent, run.ID, iac.StateApplying)
		if err := r.applyPlanFile(ctx, tf, sink, planFile); err != nil {
			r.failWithLog(parent, run, sink, err.Error())
			return err
		}
	case iac.KindDrift:
		return r.detectDrift(ctx, tf, sink, run, ws, sha, filepath.Join(work, "drift.tfplan"), logKey)
	default: // plan
		if err := r.runPlan(ctx, tf, sink, planFile, false, varFiles); err != nil {
			r.failWithLog(parent, run, sink, err.Error())
			return err
		}
		return r.finishPlan(ctx, tf, sink, run, ws, sha, planFile, logKey)
	}

	sum, _ := r.planFacts(ctx, tf, sink, planFile)
	if err := r.cfg.Store.FinishApply(parent, run.ID, ws.ID, sha, sum, logKey, iac.StateSucceeded, 0); err != nil {
		log.Printf("写入 apply 结果失败: %v", err)
	}
	r.snapshotResources(ctx, tf, sink, run, ws, acct)
	return nil
}

// resolveTarget 决定这次跑哪个提交，并把 apply 的依据读出来。
//
// 三种情况：
//   - drift：跑 last_applied_sha（不是 HEAD，否则「已合并未部署」会被算成漂移）；
//   - apply：跑 plan 当时的 commit，且必须与 plan 文件同一份代码；
//   - 其余：跑请求里指定的 ref。
func (r *Runner) resolveTarget(ctx context.Context, run iac.Run, ws iac.Workspace, ref *string) (string, *iac.Run, error) {
	switch run.Kind {
	case iac.KindDrift:
		if ws.LastAppliedSHA == "" {
			return "", nil, fmt.Errorf("没有成功 apply 记录，无法判定漂移")
		}
		return ws.LastAppliedSHA, nil, nil
	case iac.KindApply:
		if run.PlanRunID == "" {
			return "", nil, fmt.Errorf("apply 没有引用 plan，拒绝执行")
		}
		pr, err := r.cfg.Store.Run(ctx, run.PlanRunID)
		if err != nil {
			return "", nil, fmt.Errorf("读取 plan 失败: %w", err)
		}
		if pr.State != iac.StatePlanned {
			return "", nil, fmt.Errorf("引用的 plan 状态是 %s，不能应用", pr.State)
		}
		if pr.CommitSHA == "" {
			return "", nil, fmt.Errorf("引用的 plan 没有记录 commit，无法保证代码一致")
		}
		return pr.CommitSHA, &pr, nil
	}
	return "", nil, nil
}

// applyExisting 应用一份已存在的 plan 产物。
//
// 这是整套方案的核心约束：不重新 plan，只认那份文件。Terraform 自己会校验
// state serial；我们先比一次，是为了把错误说成「计划已过期，请重跑」，
// 而不是把 terraform 的原文抛给用户。
func (r *Runner) applyExisting(ctx context.Context, tf *tfRunner, sink io.Writer,
	run iac.Run, planRun *iac.Run, wsName, planFile string) error {
	planKey := "_plans/" + wsName + "/" + run.PlanRunID + ".tfplan"
	if err := r.fetchArtifact(ctx, planKey, planFile); err != nil {
		msg := "取不到 plan 文件（可能已超过 24 小时被清理），请重新计划"
		r.failWithLog(ctx, run, sink, msg)
		return err
	}

	if planRun.StateSerial != nil {
		cur := int64(0)
		if st, err := tf.output(ctx, "state", "pull"); err == nil {
			cur = iac.StateSerial(st)
		}
		if cur != *planRun.StateSerial {
			msg := "计划已过期：state 在计划之后被改动过，请重新计划"
			_ = r.cfg.Store.Fail(ctx, run.ID, iac.StateStale, msg, nil)
			return fmt.Errorf("%s", msg)
		}
	}

	_ = r.cfg.Store.StartPhase(ctx, run.ID, iac.StateApplying)
	if err := r.applyPlanFile(ctx, tf, sink, planFile); err != nil {
		// 必须落库：之前这里直接 return，DB 里状态永远停在 applying，
		// 界面上看起来「还在跑」，其实进程早退出了。
		r.failWithLog(ctx, run, sink, err.Error())
		return err
	}
	return nil
}

func (r *Runner) finishPlan(ctx context.Context, tf *tfRunner, sink io.Writer,
	run iac.Run, ws iac.Workspace, sha, planFile, logKey string) error {
	sum, serial := r.planFacts(ctx, tf, sink, planFile)
	// plan 单独放 _plans/ 前缀：它含明文敏感值，要能按前缀单独设短生命周期，
	// 而日志需要留得久一点（排查历史运行）。
	planKey := "_plans/" + ws.Name + "/" + run.ID + ".tfplan"
	if err := r.savePlan(ctx, planFile, planKey); err != nil {
		log.Printf("保存 plan 失败: %v", err)
	}
	if err := r.cfg.Store.FinishPlan(ctx, run.ID, sha, serial, sum, planKey, logKey, iac.StatePlanned, 0); err != nil {
		log.Printf("写入 plan 结果失败: %v", err)
	}
	return nil
}

// detectDrift 只做检测：refresh-only 的计划，不产出可 apply 的产物。
//
// 为什么不用普通 plan：
//   - 普通 plan 会算出「要 create/update/delete 什么」，那是**修复方案**；
//   - 我们只想回答「现实和 state 是否一致」。一旦生成了计划文件，
//     就有人会去 apply 它 —— 而漂移的原因是「有人在控制台手改了东西」，
//     直接 apply 等于把对方的改动覆盖掉，这种决定必须人来做。
//
// 退出码语义（-detailed-exitcode）：
//
//	0 = 无漂移，2 = 有漂移，1 = 出错（错不等于漂移，绝不能标 drifted）。
func (r *Runner) detectDrift(ctx context.Context, tf *tfRunner, sink io.Writer,
	run iac.Run, ws iac.Workspace, sha, driftFile, logKey string) error {
	fmt.Fprintf(sink, "\n== 漂移检测（refresh-only，不生成计划）\n")

	code, err := tf.run(ctx, "plan", "-input=false", "-no-color", "-lock=false",
		"-refresh-only", "-detailed-exitcode", "-out="+driftFile)
	if err != nil {
		return r.failWithLog(ctx, run, sink, err.Error())
	}

	var changes []iac.Change
	switch code {
	case 0:
		fmt.Fprintf(sink, "\n没有漂移。\n")
	case 2:
		raw, err := tf.output(ctx, "show", "-json", driftFile)
		if err != nil {
			return r.failWithLog(ctx, run, sink, "解析漂移失败: "+err.Error())
		}
		changes, err = iac.ParseDrift(raw)
		if err != nil {
			return r.failWithLog(ctx, run, sink, "解析漂移失败: "+err.Error())
		}
		fmt.Fprintf(sink, "\n发现 %d 处漂移。\n", len(changes))
		for _, c := range changes {
			fmt.Fprintf(sink, "  %s %s\n", c.Actions, c.Address)
		}
	default:
		// 检测失败不是漂移：保持原 drift_state 不变，只把这次 run 标失败。
		return r.failWithLog(ctx, run, sink, fmt.Sprintf("漂移检测失败（terraform exit %d），详见日志", code))
	}

	// 计划文件用完即删：它只用于解析 resource_drift，不该留在桶里被人 apply
	_ = os.Remove(driftFile)

	sum := summarizeChanges(changes)
	st := iac.DriftClean
	if len(changes) > 0 {
		st = iac.DriftDrifted
	}
	if err := r.cfg.Store.SetDriftResult(ctx, ws.ID, st, changes); err != nil {
		log.Printf("写入漂移结果失败: %v", err)
	}
	_ = r.cfg.Store.FinishDrift(ctx, run.ID, sha, logKey, sum)
	return nil
}

func summarizeChanges(cs []iac.Change) iac.Summary {
	var s iac.Summary
	for _, c := range cs {
		switch c.Actions {
		case "create":
			s.Add++
		case "delete":
			s.Destroy++
		default:
			s.Change++
		}
	}
	s.Changes = cs
	return s
}

func (r *Runner) runPlan(ctx context.Context, tf *tfRunner, sink io.Writer, planFile string,
	destroy bool, varFiles []string) error {
	args := []string{"plan", "-input=false", "-no-color", "-lock=false", "-detailed-exitcode",
		"-out=" + planFile}
	if destroy {
		args = append(args, "-destroy")
	}
	for _, f := range varFiles {
		args = append(args, "-var-file="+f)
	}
	fmt.Fprintf(sink, "\n== terraform plan（destroy=%v）\n", destroy)
	code, err := tf.run(ctx, args...)
	if err != nil {
		return err
	}
	switch code {
	case 0, 2: // 0=无变更，2=有变更，都算跑成功
		return nil
	default:
		return fmt.Errorf("terraform plan 失败（exit %d），详见日志", code)
	}
}

func (r *Runner) applyPlanFile(ctx context.Context, tf *tfRunner, sink io.Writer, planFile string) error {
	fmt.Fprintf(sink, "\n== terraform apply\n")
	code, err := tf.run(ctx, "apply", "-input=false", "-no-color", planFile)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("terraform apply 失败（exit %d），详见日志", code)
	}
	return nil
}

// planFacts 取摘要与 state serial。
func (r *Runner) planFacts(ctx context.Context, tf *tfRunner, sink io.Writer, planFile string) (iac.Summary, int64) {
	out, err := tf.output(ctx, "show", "-json", planFile)
	if err != nil {
		fmt.Fprintf(sink, "（解析 plan 摘要失败：%v）\n", err)
		return iac.Summary{}, 0
	}
	sum, err := iac.ParseSummary(out)
	if err != nil {
		fmt.Fprintf(sink, "（解析 plan 摘要失败：%v）\n", err)
		return iac.Summary{}, 0
	}
	var serial int64
	if st, err := tf.output(ctx, "state", "pull"); err == nil {
		serial = iac.StateSerial(st)
	}
	return sum, serial
}

func (r *Runner) snapshotResources(ctx context.Context, tf *tfRunner, sink io.Writer,
	run iac.Run, ws iac.Workspace, acct iac.Account) {
	out, err := tf.output(ctx, "show", "-json")
	if err != nil {
		fmt.Fprintf(sink, "（读取 state 失败，资源清单未刷新：%v）\n", err)
		return
	}
	rs, err := iac.ParseResources(out)
	if err != nil {
		return
	}
	for i := range rs {
		rs[i].WorkspaceID = ws.ID
		rs[i].Provider = acct.Provider
	}
	if err := r.cfg.Store.ReplaceResources(context.Background(), ws.ID, run.ID, acct.Provider, rs); err != nil {
		log.Printf("写入资源快照失败: %v", err)
	}
}

func (r *Runner) savePlan(ctx context.Context, planFile, key string) error {
	f, err := os.Open(planFile)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	return r.cfg.Artifacts.Put(ctx, key, f, st.Size(), "application/octet-stream")
}

func (r *Runner) fetchArtifact(ctx context.Context, key, dst string) error {
	rc, err := r.cfg.Artifacts.Get(ctx, key)
	if err != nil {
		return err
	}
	defer rc.Close()
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, rc); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// writeVars 把非敏感变量与密钥写成两份 tfvars（都在临时目录里，不进仓库目录）。
// 返回绝对路径，由 plan 通过 -var-file 传入。
func (r *Runner) writeVars(dir string, ws iac.Workspace) ([]string, error) {
	var out []string
	if len(ws.Vars) > 0 {
		b, _ := json.MarshalIndent(ws.Vars, "", "  ")
		p := filepath.Join(dir, "vars.tfvars.json")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			return nil, fmt.Errorf("写变量失败: %w", err)
		}
		out = append(out, p)
	}
	if len(ws.SecretRefs) == 0 {
		return out, nil
	}
	secrets := map[string]string{}
	var missing []string
	for name, envKey := range ws.SecretRefs {
		v := os.Getenv(envKey)
		if v == "" {
			missing = append(missing, fmt.Sprintf("%s（环境变量 %s）", name, envKey))
			continue
		}
		secrets[name] = v
	}
	if len(missing) > 0 {
		// 不能静默跳过：少一个密码，plan 可能"成功"但建出一个空密码的资源
		return nil, fmt.Errorf("缺少密钥：%s。检查 runner 的 Secret 挂载", strings.Join(missing, "、"))
	}
	b, _ := json.MarshalIndent(secrets, "", "  ")
	p := filepath.Join(dir, "secrets.tfvars.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return nil, fmt.Errorf("写密钥失败: %w", err)
	}
	return append(out, p), nil
}

// tfEnv 只注入「身份」：凭证与 HOME/TMPDIR。
// region、账号这些决策留在 Git 里 —— 平台注入会让同一份代码在本地和平台结果不同。
func (r *Runner) tfEnv(ctx context.Context, work string, acct iac.Account) ([]string, error) {
	home := filepath.Join(work, "home")
	tmp := filepath.Join(work, "tmp")
	_ = os.MkdirAll(home, 0o700)
	_ = os.MkdirAll(tmp, 0o700)

	env := append(os.Environ(),
		"TF_IN_AUTOMATION=1",
		"TF_INPUT=0",
		"CHECKPOINT_DISABLE=1",
		"HOME="+home,
		"TMPDIR="+tmp,
	)
	if acct.CredMode != "oidc" || acct.RoleARN == "" {
		return env, nil
	}

	switch acct.Provider {
	case "aliyun":
		env = append(env, "ALIBABA_CLOUD_ROLE_ARN="+acct.RoleARN)
		if r.cfg.OIDCTokenURL == "" {
			// 没有自建 OIDC 时按 RRSA 处理：token 文件由集群注入（仅 ACK 有效）。
			return env, nil
		}
		if r.cfg.OIDCProviderARN == "" {
			return nil, errors.New("配置了 OIDC_TOKEN_URL 但缺少 OIDC_PROVIDER_ARN：无法兑换阿里云角色")
		}
		if r.cfg.OIDCClientSecret == "" {
			return nil, errors.New("缺少 OIDC 客户端密钥：检查 Secret 是否挂载")
		}
		ex := r.oidcExchange()
		if ex == nil {
			return nil, errors.New("OIDC 兑换器未初始化")
		}
		creds, err := ex.credentials(ctx, acct.RoleARN)
		if err != nil {
			return nil, fmt.Errorf("换云角色失败: %w", err)
		}
		// alicloud provider 1.x 不认 role_arn / oidc_token，只认 AK + STS token，
		// 所以这里注入的是换来的临时凭证（1 小时），不是长期密钥。
		env = append(env,
			"ALIBABA_CLOUD_ACCESS_KEY_ID="+creds.AccessKeyID,
			"ALIBABA_CLOUD_ACCESS_KEY_SECRET="+creds.AccessKeySecret,
			"ALIBABA_CLOUD_SECURITY_TOKEN="+creds.SecurityToken,
		)
	case "aws":
		env = append(env, "AWS_ROLE_ARN="+acct.RoleARN)
		if acct.DefaultRegion != "" {
			env = append(env, "AWS_REGION="+acct.DefaultRegion)
		}
	}
	return env, nil
}

func (r *Runner) oidcTokens() *tokenSource {
	r.tokenOnce.Do(func() {
		r.tokens = newTokenSource(r.cfg.OIDCTokenURL, r.cfg.OIDCClientID, r.cfg.OIDCClientSecret)
		r.exchange = newOIDCExchange(r.tokens, r.cfg.OIDCProviderARN)
	})
	return r.tokens
}

func (r *Runner) oidcExchange() *oidcExchange {
	_ = r.oidcTokens() // 惰性初始化 tokens 与 exchange
	return r.exchange
}

func (r *Runner) failWithLog(ctx context.Context, run iac.Run, sink io.Writer, msg string) error {
	// 超时与「terraform 报错」在界面上必须是两句话：一个调参数，一个查日志。
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		msg = "执行超时已中止（详见日志；state 可能已部分变更，重跑前先 plan 确认）"
	}
	fmt.Fprintf(sink, "\n!! %s\n", msg)
	state := iac.StateFailed
	// 用户取消与超时都表现为 ctx 被取消，但对使用者是两件事：
	// 一个是「我停的」，一个是「它卡住了」。
	if v, err := r.cfg.Store.CancelRequested(context.Background(), run.ID); err == nil && v {
		state = iac.StateCanceled
	}
	// 不能拿失败的 ctx 写库：超时/取消时它已经 done，UPDATE 会直接被拒，
	// 结果就是「进程退出了、界面上还显示运行中」。
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.cfg.Store.Fail(dctx, run.ID, state, msg, nil); err != nil {
		// 吞掉这个错误就会留下「进程退出了但状态还在运行中」的记录，
		// 而这条日志是唯一的线索。
		log.Printf("写入失败状态失败（run=%s，目标状态=%s）: %v", run.ID, state, err)
	}
	return fmt.Errorf("%s", msg)
}

func (r *Runner) fail(_ context.Context, runID, msg string) {
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = r.cfg.Store.Fail(dctx, runID, iac.StateFailed, msg, nil)
}

// backendType 读 terraform init 写下的后端元数据。
// 不读代码：代码里可能有多层模块，靠文本匹配判断「有没有 backend 块」会误判。
func backendType(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, ".terraform", "terraform.tfstate"))
	if err != nil {
		return ""
	}
	var meta struct {
		Backend struct {
			Type string `json:"type"`
		} `json:"backend"`
	}
	if json.Unmarshal(b, &meta) != nil {
		return ""
	}
	return meta.Backend.Type
}

func orEmpty(s string) string {
	if s == "" {
		return "未知"
	}
	return s
}

func orRoot(p string) string {
	if p == "" {
		return "."
	}
	return p
}
