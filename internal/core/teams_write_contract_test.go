package core

// 建团队写入口统一到 authd 的契约（issue #4）。
//
// groups 表是 OIDC groups claim 的唯一身份源，团队/成员的写入都归 authd；
// core 只做能力检查与审计，建团队经 forwardToAuth 转发 authd 的 POST /api/v1/groups。
// 这里用源码级断言钉住三件事，防止将来又有人把写入拉回 core 直连库：
//
//  1. core 的 handleCreateTeam 走转发，不再直写 groups 表（authz.CreateTeam 已删）；
//  2. authd 有严格创建端点且挂了 requireAdmin；
//  3. core authz 只保留 seed 用的幂等 EnsureTeam。
//
// 参照 shadow_test.go / resume_test.go 的源码断言风格：本地无 Docker/Postgres，
// 关键行为用「源里必须有/不能有」来钉。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateTeamWritePathIsAuthd(t *testing.T) {
	root := repoRoot(t)

	coreSrc, err := os.ReadFile(filepath.Join(root, "internal/core/access.go"))
	if err != nil {
		t.Fatalf("读 access.go 失败：%v", err)
	}
	access := string(coreSrc)
	for _, want := range []string{
		// 转发到 authd 的严格创建端点
		`s.forwardToAuth(w, r, http.MethodPost, "/api/v1/groups", payload)`,
		// 转发成功（201）才写审计，审计动作名不变
		`"team.create"`,
		// 重名/错误响应原样透传（409 内联展示依赖 error 消息原文）
		`w.WriteHeader(code)`,
	} {
		if !strings.Contains(access, want) {
			t.Errorf("access.go 的 handleCreateTeam 缺少 %s —— 建团队必须转发 authd 且保留审计", want)
		}
	}
	if strings.Contains(access, "s.groups.CreateTeam") {
		t.Error("access.go 仍在直写 groups 表（s.groups.CreateTeam）—— 建团队写入口已统一到 authd，不许直连库")
	}

	authTeams, err := os.ReadFile(filepath.Join(root, "internal/auth/teams.go"))
	if err != nil {
		t.Fatalf("读 internal/auth/teams.go 失败：%v", err)
	}
	teams := string(authTeams)
	for _, want := range []string{
		"func (s *Store) CreateTeam(", // 严格创建（重名 ErrTeamExists）
		"ErrTeamExists",
		"func (s *Server) handleCreateTeam(",
		"func validTeamName(", // authd 侧自己校验，规则与 core/前端同口径
	} {
		if !strings.Contains(teams, want) {
			t.Errorf("internal/auth/teams.go 缺少 %s —— authd 是建团队的唯一写入口", want)
		}
	}

	authSvc, err := os.ReadFile(filepath.Join(root, "internal/auth/service.go"))
	if err != nil {
		t.Fatalf("读 internal/auth/service.go 失败：%v", err)
	}
	if !strings.Contains(string(authSvc), `s.mux.HandleFunc("POST /api/v1/groups", s.requireAdmin(s.handleCreateTeam))`) {
		t.Error("internal/auth/service.go 没有注册 POST /api/v1/groups（requireAdmin）—— authd 建团队端点缺失")
	}

	authzStore, err := os.ReadFile(filepath.Join(root, "internal/core/authz/store.go"))
	if err != nil {
		t.Fatalf("读 internal/core/authz/store.go 失败：%v", err)
	}
	store := string(authzStore)
	if strings.Contains(store, "func (s *Store) CreateTeam(ctx") {
		t.Error("authz/store.go 仍有 CreateTeam 直写 —— 应删除，建团队统一走 authd")
	}
	if !strings.Contains(store, "func (s *Store) EnsureTeam(") {
		t.Error("authz/store.go 缺少 EnsureTeam —— cored 启动期 seed 还依赖它，不能误删")
	}
}
