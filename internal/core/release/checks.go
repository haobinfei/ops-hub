package release

// 落地检查（PRD §2A.3 向导第 4 步 / v0.8）：9 项 ok | warn | bad。
//
// 纯函数版本（不查网络）：仓库可访问（conn）由 repo-files 接口回填；
// 其余 8 项由应用草稿本身即可判定，向导边填边算。

import "strings"

// EvaluateAppChecks 计算 8 项本地落地检查（conn 留给「连接仓库」结果回填）。
func EvaluateAppChecks(app ReleaseApp, hasCredential bool) AppChecks {
	var c AppChecks
	// gitops 仓库
	if strings.TrimSpace(app.Repo.URL) != "" && strings.TrimSpace(app.Repo.Branch) != "" {
		c.Repo = "ok"
	} else {
		c.Repo = "bad"
	}
	// 生效文件
	if strings.TrimSpace(app.Repo.File) != "" {
		c.File = "ok"
	} else {
		c.File = "bad"
	}
	// 仓库凭据：已加密保存 / 本次带明文 / 环境变量引用
	if hasCredential || strings.TrimSpace(app.Repo.Auth.Secret) != "" || strings.TrimSpace(app.Repo.Auth.EnvRef) != "" {
		c.Auth = "ok"
	} else {
		c.Auth = "bad"
	}
	// 应用 id
	if ValidAppID(app.ID) {
		c.ID = "ok"
	} else {
		c.ID = "bad"
	}
	// 组件
	compsOK := len(app.Components) > 0
	for _, comp := range app.Components {
		if strings.TrimSpace(comp.ID) == "" {
			compsOK = false
		}
	}
	if compsOK {
		c.Comps = "ok"
	} else {
		c.Comps = "bad"
	}

	// 两侧落点：Argo CD 应用 + key
	// locked 支持「无 next 侧（单侧发布，ADR 0008）」：next 两字段全空 = 单侧，
	// 只校验 main 的 argoApp / key 非空（多组件仍要求 main key 含 <component>）；
	// next 只填一个（半填）→ argo/keys 判 bad，必须两格全空或全填。
	argoOK := true
	keysOK := true
	if app.VersionMode == VersionModeIndependent {
		byComp := map[string]ComponentSide{}
		for _, cs := range app.SideList {
			byComp[cs.Component] = cs
		}
		for _, comp := range app.Components {
			cs, ok := byComp[comp.ID]
			if !ok || cs.Next.ArgoApp == "" || cs.Main.ArgoApp == "" {
				argoOK = false
			}
			if !ok || cs.Next.Key == "" || cs.Main.Key == "" {
				keysOK = false
			}
		}
	} else {
		nextKey := strings.TrimSpace(app.Sides.Next.Key)
		nextApp := strings.TrimSpace(app.Sides.Next.ArgoApp)
		mainKey := strings.TrimSpace(app.Sides.Main.Key)
		mainApp := strings.TrimSpace(app.Sides.Main.ArgoApp)
		nextEmpty := nextKey == "" && nextApp == ""
		nextFull := nextKey != "" && nextApp != ""
		// 两侧：main 必填；next 只能全空（单侧）或全填，不接半填
		if mainApp == "" || !(nextEmpty || nextFull) {
			argoOK = false
		}
		if mainKey == "" || !(nextEmpty || nextFull) {
			keysOK = false
		}
		if NeedsComponentTemplate(len(app.Components)) {
			if !strings.Contains(mainKey, ComponentPlaceholder) {
				keysOK = false
			}
			if nextFull && !strings.Contains(nextKey, ComponentPlaceholder) {
				keysOK = false
			}
		}
	}
	if argoOK {
		c.Argo = "ok"
	} else {
		c.Argo = "bad"
	}
	if keysOK {
		c.Keys = "ok"
	} else {
		c.Keys = "bad"
	}
	// 归属团队：不填只是 warn（仅全局权限可见）
	if strings.TrimSpace(app.Owner) != "" {
		c.Owner = "ok"
	} else {
		c.Owner = "warn"
	}
	return c
}

// ChecksPass 报告保存前必须 ok 的项（除 Owner 外全 ok）。
// 注意 Conn 不在本地判定：向导保存前要求 connected（由前端/接口状态决定）。
func ChecksPass(c AppChecks) bool {
	if c.Repo != "ok" || c.File != "ok" || c.Auth != "ok" || c.ID != "ok" ||
		c.Comps != "ok" || c.Argo != "ok" || c.Keys != "ok" {
		return false
	}
	if c.Conn != "" && c.Conn != "ok" {
		return false
	}
	return true
}
