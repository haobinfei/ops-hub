// Package release 是发布域的领域模型与纯逻辑（PRD docs/prd/07-Kargo发布集成-PRD.md）。
//
// 领域边界（GLOSSARY 发布域术语）：
//   - 发布应用 release_apps：一套 gitops 仓库（repoURL + branch + 生效文件）+ 两侧 key 与
//     Argo CD 应用 + 一组组件；页面 4 步向导登记。
//   - 发布单 release_orders：一次发布；locked 一组版本锁在一张单，independent 每组件独立链。
//   - 一次提交、两次同步（ADR 0007）：start 一次 commit 写 next+main 两侧 key，
//     平台持 ARGOCD_SYNC_TOKEN 调两次 Argo CD sync（先小流量侧，放行后主侧）。
//   - 回滚 = 一次回滚 commit 恢复本单写过的 key + 只 sync 已同步过的侧。
//
// 本文件只放类型与常量；状态机、加密、仓库文件过滤、commit message 在各自文件里，
// 都是不碰 IO 的纯函数（便于单测）。持久层与 HTTP 见同包 store.go 与 core 的 release_api.go。
package release

import "strings"

// 版本模式：只有两种（不要用 shape: single|multi 把两种维度混成一个枚举）。
const (
	VersionModeLocked      = "locked"      // 一组组件版本锁在一张单（含单组件退化）
	VersionModeIndependent = "independent" // 每组件独立 key、独立进度
)

// 仓库凭据的认证方式（v0.10：SSH 为默认；HTTPS token/basic 留给内网 https 仓）。
const (
	AuthModeSSH   = "ssh"
	AuthModeToken = "token"
	AuthModeBasic = "basic"
)

// 凭据来源：db = 加密入库（release_app_credentials）；env = out-of-band 环境变量引用；
// platform = 平台固定 key（RELEASE_GITOPS_SSH_KEY / RELEASE_GITOPS_TOKEN 兜底，v0.14）。
const (
	CredSourceDB       = "db"
	CredSourceEnv      = "env"
	CredSourcePlatform = "platform"
)

// L4 准出判据结论。
const (
	VerdictPass         = "PASS"
	VerdictFail         = "FAIL"
	VerdictInconclusive = "INCONCLUSIVE"
)

// 发布单当前所在的一侧。
const (
	LegNext = "next"
	LegMain = "main"
)

// 生效文件的解析上限（§11-15）：单文件 ≤ 1MB，候选上限 200，整体解析超时由调用方控制（15s）。
const (
	MaxRepoFileBytes = 1 << 20 // 1MB
	MaxRepoFiles     = 200
)

// RepoAuth 是 release_apps.repo.auth：只存引用，不存明文/密文。
type RepoAuth struct {
	Mode     string `json:"mode"`               // ssh | token | basic
	Username string `json:"username,omitempty"` // basic / token 的用户名
	Source   string `json:"source,omitempty"`   // db | env
	EnvRef   string `json:"envRef,omitempty"`   // source=env 时的环境变量名
	// Secret 仅在「保存/连接仓库」的请求草稿里出现（一次性明文）；绝不落库、绝不回显。
	Secret string `json:"secret,omitempty"`
}

// Repo 是应用级 gitops 仓库 + 生效文件。
type Repo struct {
	URL    string   `json:"url"`
	Branch string   `json:"branch"`
	File   string   `json:"file"` // 生效文件（必须是 repo-files 返回过的路径）
	Auth   RepoAuth `json:"auth"`
}

// VersionSource 是组件的版本源（发现器按它去扫版本）。
type VersionSource struct {
	Type       string `json:"type"`       // helm | image | git
	Chart      string `json:"chart"`      // chart 名 / 镜像 repo / git 仓库
	Constraint string `json:"constraint"` // semver 约束（可空）
}

// Component 是发布应用里的一个组件。
type Component struct {
	ID            string        `json:"id"`
	VersionSource VersionSource `json:"versionSource"`
}

// SideTarget 是一侧的落点：生效 key 与 Argo CD 应用名。
type SideTarget struct {
	Key     string `json:"key"`
	ArgoApp string `json:"argoApp"`
}

// Sides 是 locked 应用的两侧落点（多组件时 key 为带 <component> 的模板）。
type Sides struct {
	Next SideTarget `json:"next"`
	Main SideTarget `json:"main"`
}

// IsSingleSide 报告该应用是否「无 next 侧（单侧）」（ADR 0008）。
// 判定只看锁定的两侧落点：versionMode=locked 且 sides.next 两个字段都为空 = 单侧。
// 半填（只填 key 或只填 argoApp）不算单侧，体现在落地检查里判 bad。
// 扫描器按 values 文件里有没有 chartVersion.next 键决定 NextKey 是否为空，向导据此留空。
func IsSingleSide(app *ReleaseApp) bool {
	if app == nil || app.VersionMode != VersionModeLocked {
		return false
	}
	return strings.TrimSpace(app.Sides.Next.Key) == "" && strings.TrimSpace(app.Sides.Next.ArgoApp) == ""
}

// ComponentSide 是 independent 应用里一个组件的两侧落点（按组件 id 对应）。
type ComponentSide struct {
	Component string     `json:"component"`
	Next      SideTarget `json:"next"`
	Main      SideTarget `json:"main"`
}

// AppChecks 是最近一次落地检查结果（ok | warn | bad）。
// 9 项：gitops 仓库 / 仓库可访问 / 生效文件 / 仓库凭据 / 应用 id / 组件 / Argo CD 应用 /
// 两侧 key / 归属团队。
type AppChecks struct {
	Repo  string `json:"repo,omitempty"`
	Conn  string `json:"conn,omitempty"`
	File  string `json:"file,omitempty"`
	Auth  string `json:"auth,omitempty"`
	ID    string `json:"id,omitempty"`
	Comps string `json:"comps,omitempty"`
	Argo  string `json:"argo,omitempty"`
	Keys  string `json:"keys,omitempty"`
	Owner string `json:"owner,omitempty"`
}

// ReleaseApp 是 release_apps 一行（列表/编辑用；永不带凭据明文或密文）。
type ReleaseApp struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Owner         string          `json:"owner,omitempty"`
	VersionMode   string          `json:"versionMode"`
	Repo          Repo            `json:"repo"`
	Components    []Component     `json:"components"`
	Sides         Sides           `json:"sides,omitempty"`
	SideList      []ComponentSide `json:"componentSides,omitempty"`
	Checks        AppChecks       `json:"checks,omitempty"`
	HasCredential bool            `json:"hasCredential"`
	Enabled       bool            `json:"enabled"`
	CreatedBy     string          `json:"createdBy,omitempty"`
	CreatedAt     string          `json:"createdAt,omitempty"`
	UpdatedAt     string          `json:"updatedAt,omitempty"`
}

// OrderComponent 是 release_orders.components 的一个元素（建单时快照的版本组合）。
type OrderComponent struct {
	Component string `json:"component"`
	Version   string `json:"version"`
	Digest    string `json:"digest,omitempty"`
	State     string `json:"state,omitempty"`  // 复用发布单状态（independent 每组件独立）
	Commit    string `json:"commit,omitempty"` // independent：该组件最近一次 commit
}

// Order 是 release_orders 一行。
type Order struct {
	ID             string           `json:"id"`
	AppID          string           `json:"appId"`
	VersionMode    string           `json:"versionMode"`
	Components     []OrderComponent `json:"components"`
	VersionLabel   string           `json:"versionLabel"`
	State          string           `json:"state"`
	CurrentLeg     string           `json:"currentLeg,omitempty"` // next | main
	CommitSHA      string           `json:"commitSha,omitempty"`
	RollbackCommit string           `json:"rollbackCommit,omitempty"`
	ObservingUntil string           `json:"observingUntil,omitempty"`
	Verdict        string           `json:"verdict,omitempty"`
	CreatedBy      string           `json:"createdBy"`
	ApprovedBy     string           `json:"approvedBy,omitempty"`
	CreatedAt      string           `json:"createdAt,omitempty"`
	UpdatedAt      string           `json:"updatedAt,omitempty"`
}

// Execution 是 release_executions 一行。
type Execution struct {
	ID           int64  `json:"id"`
	OrderID      string `json:"orderId"`
	Component    string `json:"component,omitempty"`
	Action       string `json:"action"` // next | main | rollback
	CommitBefore string `json:"commitBefore,omitempty"`
	CommitSHA    string `json:"commitSha,omitempty"`
	ArgoApp      string `json:"argoApp"`
	ArgoRevision string `json:"argoRevision,omitempty"`
	ArgoHealth   string `json:"argoHealth,omitempty"`
	Status       string `json:"status"` // running | succeeded | failed
	Message      string `json:"message,omitempty"`
	StartedAt    string `json:"startedAt,omitempty"`
	FinishedAt   string `json:"finishedAt,omitempty"`
}

// Event 是 release_events 一行。
type Event struct {
	ID        int64          `json:"id"`
	OrderID   string         `json:"orderId"`
	Component string         `json:"component,omitempty"`
	Action    string         `json:"action"`
	Actor     string         `json:"actor"`
	Comment   string         `json:"comment,omitempty"`
	CommitSHA string         `json:"commitSha,omitempty"`
	Detail    map[string]any `json:"detail,omitempty"`
	At        string         `json:"at,omitempty"`
}

// Version 是 release_versions 一行（版本发现器结果）。
type Version struct {
	AppID        string `json:"appId"`
	Component    string `json:"component"`
	Version      string `json:"version"`
	Digest       string `json:"digest,omitempty"`
	Source       string `json:"source,omitempty"`    // helm | image | git
	SourceRef    string `json:"sourceRef,omitempty"` // chart 名 / 镜像 repo:tag / git tag
	DiscoveredAt string `json:"discoveredAt,omitempty"`
	FirstSeenAt  string `json:"firstSeenAt,omitempty"`
}

// ValidAppID 校验发布应用 id：小写字母 / 数字 / 中划线，非空，≤32 字符。
// 全局唯一，不做前缀匹配（与 Argo CD platform.io/release-unit 同名同值）。
func ValidAppID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			continue
		}
		return false
	}
	return id[0] != '-' && id[len(id)-1] != '-'
}

// ValidVersionMode 只认 locked / independent。
func ValidVersionMode(m string) bool {
	return m == VersionModeLocked || m == VersionModeIndependent
}

// ValidAuthMode 只认 ssh / token / basic。
func ValidAuthMode(m string) bool {
	return m == AuthModeSSH || m == AuthModeToken || m == AuthModeBasic
}
