package release

import "testing"

func goodLockedApp() ReleaseApp {
	return ReleaseApp{
		ID: "serving", Name: "社区主站", Owner: "serving-team", VersionMode: VersionModeLocked,
		Repo: Repo{URL: "github.com/haobinfei/gitops", Branch: "master", File: "values.yaml",
			Auth: RepoAuth{Mode: AuthModeSSH, Source: CredSourceDB}},
		Components: []Component{{ID: "serving", VersionSource: VersionSource{Type: "helm", Chart: "serving"}}},
		Sides: Sides{
			Next: SideTarget{Key: "serving.chartVersion.next", ArgoApp: "test-serving-next"},
			Main: SideTarget{Key: "serving.chartVersion.main", ArgoApp: "test-serving"},
		},
	}
}

func TestEvaluateAppChecksAllOK(t *testing.T) {
	c := EvaluateAppChecks(goodLockedApp(), true)
	for _, kv := range [][2]string{
		{"repo", c.Repo}, {"file", c.File}, {"auth", c.Auth}, {"id", c.ID},
		{"comps", c.Comps}, {"argo", c.Argo}, {"keys", c.Keys}, {"owner", c.Owner},
	} {
		if kv[1] != "ok" {
			t.Errorf("%s 应 ok，实际 %q", kv[0], kv[1])
		}
	}
	if !ChecksPass(c) {
		t.Fatal("全 ok 应通过")
	}
	c.Conn = "bad"
	if ChecksPass(c) {
		t.Fatal("conn=bad 不应通过")
	}
	c.Conn = "ok"
	if !ChecksPass(c) {
		t.Fatal("conn=ok 应通过")
	}
}

func TestEvaluateAppChecksMultiNeedsTemplate(t *testing.T) {
	app := goodLockedApp()
	app.ID = "zhulong"
	app.Components = []Component{{ID: "api"}, {ID: "web"}}
	app.Sides = Sides{
		Next: SideTarget{Key: "zhulong.chartVersion.next.api", ArgoApp: "zhulong-next"}, // 缺 <component>
		Main: SideTarget{Key: "zhulong.chartVersion.main.<component>", ArgoApp: "zhulong"},
	}
	c := EvaluateAppChecks(app, true)
	if c.Keys != "bad" {
		t.Fatalf("多组件缺占位符应 keys=bad，实际 %s", c.Keys)
	}
	app.Sides.Next.Key = "zhulong.chartVersion.next.<component>"
	if c := EvaluateAppChecks(app, true); c.Keys != "ok" {
		t.Fatalf("补齐占位符应 keys=ok，实际 %s", c.Keys)
	}
}

func TestEvaluateAppChecksIndependent(t *testing.T) {
	app := ReleaseApp{
		ID: "platform", Owner: "", VersionMode: VersionModeIndependent,
		Repo:       Repo{URL: "u", Branch: "b", File: "values.yaml"},
		Components: []Component{{ID: "a"}, {ID: "b"}},
		SideList: []ComponentSide{
			{Component: "a", Next: SideTarget{Key: "platform.a.chartVersion.next", ArgoApp: "platform-a-next"},
				Main: SideTarget{Key: "platform.a.chartVersion.main", ArgoApp: "platform-a"}},
			// b 缺落点
		},
	}
	c := EvaluateAppChecks(app, true)
	if c.Argo != "bad" || c.Keys != "bad" {
		t.Fatalf("缺组件落点应 bad：argo=%s keys=%s", c.Argo, c.Keys)
	}
	if c.Owner != "warn" {
		t.Fatalf("owner 空只是 warn：%s", c.Owner)
	}
	if c.Auth != "ok" {
		t.Fatalf("hasCredential=true 应 auth=ok：%s", c.Auth)
	}
	app.SideList = append(app.SideList, ComponentSide{Component: "b",
		Next: SideTarget{Key: "platform.b.chartVersion.next", ArgoApp: "platform-b-next"},
		Main: SideTarget{Key: "platform.b.chartVersion.main", ArgoApp: "platform-b"}})
	if c := EvaluateAppChecks(app, true); c.Argo != "ok" || c.Keys != "ok" {
		t.Fatalf("补齐后应 ok：argo=%s keys=%s", c.Argo, c.Keys)
	}
}

func TestEvaluateAppChecksEmpty(t *testing.T) {
	c := EvaluateAppChecks(ReleaseApp{}, false)
	for _, kv := range [][2]string{
		{"repo", c.Repo}, {"file", c.File}, {"auth", c.Auth}, {"id", c.ID},
		{"comps", c.Comps}, {"argo", c.Argo}, {"keys", c.Keys},
	} {
		if kv[1] != "bad" {
			t.Errorf("空草稿 %s 应 bad，实际 %q", kv[0], kv[1])
		}
	}
	if c.Owner != "warn" {
		t.Errorf("空 owner 应 warn：%s", c.Owner)
	}
}

// 单侧应用（无 next 侧，ADR 0008）：next 两字段全空 → 只校验 main，argo/keys 都应 ok。
func TestEvaluateAppChecksSingleSide(t *testing.T) {
	app := goodLockedApp()
	app.Sides.Next = SideTarget{} // 无 next 侧
	c := EvaluateAppChecks(app, true)
	if c.Argo != "ok" || c.Keys != "ok" {
		t.Fatalf("单侧应用应 argo/keys=ok：argo=%s keys=%s", c.Argo, c.Keys)
	}
	if !ChecksPass(c) {
		t.Fatal("单侧应用全 ok 应通过")
	}
	// next 半填（只填 key / 只填 argoApp）→ bad
	for _, next := range []SideTarget{
		{Key: "serving.chartVersion.next"},
		{ArgoApp: "test-serving-next"},
	} {
		app2 := goodLockedApp()
		app2.Sides.Next = next
		c2 := EvaluateAppChecks(app2, true)
		if c2.Argo != "bad" || c2.Keys != "bad" {
			t.Fatalf("next 半填 %+v 应 bad：argo=%s keys=%s", next, c2.Argo, c2.Keys)
		}
	}
	// 单侧但缺 main 侧 → bad
	app3 := goodLockedApp()
	app3.Sides = Sides{Next: SideTarget{}, Main: SideTarget{}}
	if c := EvaluateAppChecks(app3, true); c.Argo != "bad" || c.Keys != "bad" {
		t.Fatalf("单侧缺 main 应 bad：argo=%s keys=%s", c.Argo, c.Keys)
	}
	// 多组件单侧：main key 仍要求 <component> 占位符，next 为空不要求
	app4 := goodLockedApp()
	app4.Components = []Component{{ID: "server"}, {ID: "web"}}
	app4.Sides = Sides{
		Next: SideTarget{},
		Main: SideTarget{Key: "authsphere.chartVersion.main.<component>", ArgoApp: "authsphere"},
	}
	if c := EvaluateAppChecks(app4, true); c.Argo != "ok" || c.Keys != "ok" {
		t.Fatalf("多组件单侧应 ok：argo=%s keys=%s", c.Argo, c.Keys)
	}
	app4.Sides.Main.Key = "authsphere.chartVersion.main.server" // 缺占位符
	if c := EvaluateAppChecks(app4, true); c.Keys != "bad" {
		t.Fatalf("多组件单侧缺占位符应 bad：%s", c.Keys)
	}
}
