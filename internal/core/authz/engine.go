package authz

import (
	"context"
	_ "embed"
	"fmt"

	"gopkg.in/yaml.v3"
)

//go:embed roles.yaml
var rolesYAML []byte

type Role struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Caps        []string `yaml:"caps"`
}

type Roles struct{ m map[string]Role }

// LoadRoles 解析并校验 roles.yaml：出现 caps.go 里没有的能力名直接报错。
// 这条校验是刻意的 —— 拼错一个 cap 会让角色静默少一个权限，线上没人发现。
func LoadRoles() (*Roles, error) {
	var doc struct {
		Roles map[string]Role `yaml:"roles"`
	}
	if err := yaml.Unmarshal(rolesYAML, &doc); err != nil {
		return nil, fmt.Errorf("解析 roles.yaml: %w", err)
	}
	for name, r := range doc.Roles {
		for _, c := range r.Caps {
			if c == Wildcard {
				continue
			}
			if _, ok := All[c]; !ok {
				return nil, fmt.Errorf("角色 %s 引用了未定义的能力 %q", name, c)
			}
		}
	}
	if len(doc.Roles) == 0 {
		return nil, fmt.Errorf("roles.yaml 里没有任何角色")
	}
	return &Roles{m: doc.Roles}, nil
}

func (r *Roles) Get(name string) (Role, bool) {
	role, ok := r.m[name]
	return role, ok
}

// All 返回角色表，供管理界面渲染矩阵。
func (r *Roles) All() map[string]Role { return r.m }

// Engine 把「绑定」翻译成「能力」。判定分两步：先看全局，再看资源所属的团队。
type Engine struct {
	Roles *Roles
	Store *Store
}

func NewEngine(store *Store) (*Engine, error) {
	roles, err := LoadRoles()
	if err != nil {
		return nil, err
	}
	return &Engine{Roles: roles, Store: store}, nil
}

// Subject 是被判定的主体：用户（登录后）或组（未来接 LDAP/企微时用）。
type Subject struct {
	Type string // user | group
	ID   string
}

// Scope 是判定结果里的可见范围，前端据此决定显示哪些。
// Scope 一条作用域内的授权。
//
// ⚠️ 命名历史：Type 的 "team" 是 0016 迁移之前的叫法。那时「业务组」和
// 「团队」是两套并行概念，0016 已经合并成一套 —— 团队（groups）是唯一身份，
// 这里指的是**团队**作用域。值本身不改：工单/告警/规则/绑定里存的全是这个
// 字符串，改了要全量迁移，且外部调用方会断。
type Scope struct {
	Type  string   `json:"type"` // global | team_name（= 团队作用域，见上）
	ID    string   `json:"id"`   // 团队 id，global 时为空
	Caps  []string `json:"caps"`
	Roles []string `json:"roles"`
}

// Resolve 算出这个主体在各级范围里拥有的能力。
// 返回值第一项是全局能力（用于导航、页面可见性），第二项是按团队细分的能力。
func (e *Engine) Resolve(ctx context.Context, s Subject) ([]string, []Scope, error) {
	bindings, err := e.Store.BindingsFor(ctx, s.Type, s.ID)
	if err != nil {
		return nil, nil, err
	}

	global := map[string]struct{}{}
	byGroup := map[string]map[string]struct{}{}

	for _, b := range bindings {
		role, ok := e.Roles.Get(b.Role)
		if !ok {
			continue // 未知角色（配置里删了但绑定还在）静默跳过，日志在管理页可见
		}
		target := global
		if b.ScopeType == "team" {
			if byGroup[b.ScopeID] == nil {
				byGroup[b.ScopeID] = map[string]struct{}{}
			}
			target = byGroup[b.ScopeID]
		}
		for _, c := range role.Caps {
			target[c] = struct{}{}
		}
	}

	out := make([]Scope, 0, len(byGroup))
	for gid, caps := range byGroup {
		out = append(out, Scope{Type: "team", ID: gid, Caps: expand(caps)})
	}
	return expand(global), out, nil
}

// Can 判定「这个主体能不能在 (cluster, namespace) 上做 cap 这件事」。
// namespace 为空表示全局动作（比如查看审批收件箱本身）。
// 资源作用域按集群划分：先精确匹配 (cluster, namespace)，没有时回退 cluster='*' 的通配行。
func (e *Engine) Can(ctx context.Context, s Subject, cap, cluster, namespace string) (bool, error) {
	global, scopes, err := e.Resolve(ctx, s)
	if err != nil {
		return false, err
	}
	if namespace == "" {
		return matchScope(global, scopes, "", cap), nil
	}
	teamName, err := e.Store.TeamOfNamespace(ctx, cluster, namespace)
	if err != nil {
		return false, err
	}
	return matchScope(global, scopes, teamName, cap), nil
}

// CanGroup 判定「能不能对某个团队做这件事」。
// 工单这类资源自带归属组，不需要再经过 namespace 反查。
func (e *Engine) CanGroup(ctx context.Context, s Subject, cap, teamName string) (bool, error) {
	global, scopes, err := e.Resolve(ctx, s)
	if err != nil {
		return false, err
	}
	return matchScope(global, scopes, teamName, cap), nil
}

// matchScope 是纯函数，方便单测：全局能力直接放行，否则看资源所属团队。
func matchScope(global []string, scopes []Scope, groupID, cap string) bool {
	if contains(global, Wildcard) || contains(global, cap) {
		return true
	}
	if groupID == "" {
		return false
	}
	for _, sc := range scopes {
		if sc.ID == groupID && (contains(sc.Caps, Wildcard) || contains(sc.Caps, cap)) {
			return true
		}
	}
	return false
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func expand(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	return out
}
