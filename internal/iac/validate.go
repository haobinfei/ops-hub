package iac

// 校验只写纯函数：不碰 DB、不碰时钟（时间从参数传进来），这样能被单测直接覆盖。
//
// 这些规则里的每一条都对应一次真实事故类型，不是风格偏好：
//   - 名字改一个字 → state 路径变了 → 全量重建（最贵的那种事故）
//   - 允许任意 terraform 版本 → 同一份代码在不同版本下行为不同，差异只在日志一行
//   - apply 不绑定 plan → 批的和跑的不是一份（整套方案的前提）
//   - 变量名不当成环境变量/变量名校验 → 注入到 tfvars 里的键会污染其他变量

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	nameRe   = regexp.MustCompile(`^[a-z][a-z0-9-]{1,40}$`)
	varRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	envVarRe = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)
)

// providers 是支持的云。不在表里的直接拒，避免「加了个 provider 但 runner 里
// 没有对应的凭据注入方式」这种运行期才发现的错误。
var providers = map[string]bool{"aliyun": true, "tencent": true, "aws": true}

// tflVersions 是允许的 terraform 版本白名单。
//
// 不给「任意版本」：provider 与 terraform 的兼容矩阵很窄，让用户自己填版本
// 等于把升级风险散到每个工作区。加版本是一次有意识的评审动作。
var tfVersions = map[string]bool{"1.9": true, "1.10": true, "1.11": true, "1.12": true}

var envs = map[string]bool{"prod": true, "staging": true, "dev": true}

var runKinds = map[string]bool{
	KindPlan: true, KindApply: true, KindDestroy: true, KindDrift: true, KindImport: true,
}

// PlanTTL 是 plan 的有效期。超过之后必须重跑 —— 世界变了，那份计划不再代表现实。
const PlanTTL = 24 * time.Hour

// ValidateAccount 校验云账号。
func ValidateAccount(a Account) error {
	if !providers[a.Provider] {
		return fmt.Errorf("不支持的云厂商 %q（只支持 aliyun / tencent / aws）", a.Provider)
	}
	if !nameRe.MatchString(a.Name) {
		return errors.New("账号名要小写字母开头，只含小写字母、数字和连字符，2~41 位")
	}
	switch a.CredMode {
	case "oidc":
		if strings.TrimSpace(a.RoleARN) == "" {
			return errors.New("oidc 模式必须填角色 ARN：没有它 runner 拿不到任何凭证")
		}
	case "static":
		if strings.TrimSpace(a.SecretRef) == "" {
			return errors.New("static 模式必须填 Secret 名：平台上不存密钥本身")
		}
	default:
		return fmt.Errorf("未知的凭据模式 %q（oidc | static）", a.CredMode)
	}
	if a.MaxParallel < 1 || a.MaxParallel > 8 {
		return errors.New("并发上限要在 1~8 之间：再高会先把云 API 打到限流")
	}
	return nil
}

// ValidateWorkspace 校验工作区。
func ValidateWorkspace(w Workspace) error {
	if !nameRe.MatchString(w.Name) {
		return errors.New("工作区名要小写字母开头，只含小写字母、数字和连字符，2~41 位")
	}
	if !strings.HasPrefix(w.RepoURL, "https://") && !strings.HasPrefix(w.RepoURL, "http://") {
		return errors.New("仓库地址必须是 http(s)：runner 用令牌拉代码，不支持 SSH 私钥")
	}
	if strings.ContainsAny(w.RepoURL, " \t\n") {
		return errors.New("仓库地址里不能有空白字符")
	}
	if err := validatePath(w.Path); err != nil {
		return err
	}
	if !envs[w.Env] {
		return fmt.Errorf("未知环境 %q（prod | staging | dev）", w.Env)
	}
	if !tfVersions[w.TFVersion] {
		return fmt.Errorf("terraform %q 不在白名单内（%s）", w.TFVersion, versionList())
	}
	if w.AccountID == "" {
		return errors.New("必须选一个云账号")
	}
	if w.OwnerTeam == "" {
		return errors.New("必须填归属团队：没有归属的变更事后找不到人")
	}
	if len(w.Vars) > 100 {
		return errors.New("变量超过 100 个：把不常改的写进 tfvars 文件")
	}
	for k := range w.Vars {
		if !varRe.MatchString(k) {
			return fmt.Errorf("变量名 %q 不合法（需能作为 Terraform 变量名）", k)
		}
	}
	for k, v := range w.SecretRefs {
		if !varRe.MatchString(k) {
			return fmt.Errorf("变量名 %q 不合法", k)
		}
		if !envVarRe.MatchString(v) {
			return fmt.Errorf("密钥引用 %q 必须是 runner 里的环境变量名（大写字母/数字/下划线）", v)
		}
	}
	if w.AutoPlan != "" && len(strings.Fields(w.AutoPlan)) != 5 {
		return errors.New("自动计划要写 5 段 cron（分 时 日 月 周），留空表示不定时")
	}
	return nil
}

func validatePath(p string) error {
	if p == "" {
		return nil
	}
	if strings.HasPrefix(p, "/") {
		return errors.New("目录要写成仓库内的相对路径，不要以 / 开头")
	}
	if strings.Contains(p, "\\") {
		return errors.New("目录用 / 分隔")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("目录里不能有空段、. 或 ..：它决定 runner 在哪个目录跑 plan")
		}
	}
	return nil
}

// BackendKey 推导 state 路径。由 name 唯一决定，创建后不可改。
func BackendKey(provider, env, name string) string {
	return provider + "/" + env + "/" + name
}

// ValidateRun 校验一次发起。
//
// 这里只做「能不能入队」的判定；真正的 state serial 与 commit 比对在执行时做，
// 因为排队期间世界还会变 —— 入队时校验通过不代表 apply 时仍然成立。
func ValidateRun(kind string, ws Workspace, plan *Run, now time.Time) error {
	if !runKinds[kind] {
		return fmt.Errorf("未知的运行类型 %q", kind)
	}
	if !ws.Enabled {
		return errors.New("工作区已停用")
	}
	switch kind {
	case KindApply:
		if plan == nil {
			return errors.New("apply 必须引用一份具体的 plan：不接受「重新 plan 再 apply」")
		}
		if plan.WorkspaceID != ws.ID {
			return errors.New("引用的 plan 不属于这个工作区")
		}
		if plan.Kind != KindPlan {
			return errors.New("只接受 kind=plan 的运行作为 apply 的依据")
		}
		if plan.State != StatePlanned {
			return errors.New("这份 plan 不是 planned 状态，不能应用")
		}
		if plan.FinishedAt == nil {
			return errors.New("这份 plan 还没跑完")
		}
		if now.Sub(*plan.FinishedAt) > PlanTTL {
			return fmt.Errorf("这份 plan 已超过 %d 小时，请重新计划", int(PlanTTL.Hours()))
		}
	case KindDestroy:
		if !ws.AllowDestroy {
			return errors.New("该工作区未开启 destroy（这是保护，不是配置项）")
		}
		// destroy 不引用 plan_run_id：执行器自己先 plan -destroy 落盘、再 apply 那份
		// 文件，仍然是「只 apply plan 产物」，只是不需要人先点一次 plan。
	}
	return nil
}

func versionList() string {
	return "1.9 / 1.10 / 1.11 / 1.12"
}
