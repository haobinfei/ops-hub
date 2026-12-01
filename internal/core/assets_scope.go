package core

// 资产域的数据隔离。
//
// 平台早就有 visibleGroups（告警、工单都在用），但资产/服务这边当初写接口时
// 只判了 asset:read 就直接返回全量 —— 等于有查看权限就能看全公司所有团队的服务。
// 这里补上，和告警/工单保持同一套语义。

import (
	"net/http"

	"github.com/haobinfei/ops-hub/internal/core/authz"
)

// assetScope 描述"这个人能看到哪些团队的东西"。
type assetScope struct {
	global bool            // 全局 asset:read —— 不按团队限制
	teams  map[string]bool // 否则只算这些团队
}

// scoped 判断某条记录（按它的归属团队）是否可见。
//
// 多团队的服务：只要有一个团队可看就能看（服务本来就是跨团队的东西）。
// 没有归属团队的记录：只给全局权限的人看 —— 否则「谁都能看见未归属的新应用」，
// 等于把隔离绕开了。
func (sc assetScope) scoped(teams []string) bool {
	if sc.global {
		return true
	}
	if len(teams) == 0 {
		return false
	}
	for _, t := range teams {
		if sc.teams[t] {
			return true
		}
	}
	return false
}

// assetScopeOf 解析当前用户的可见范围。
func (s *Server) assetScopeOf(r *http.Request, id *Identity) (assetScope, error) {
	if id.Can(authz.AssetRead) {
		return assetScope{global: true}, nil
	}
	allowed, err := s.visibleGroups(r, id, authz.AssetRead)
	if err != nil {
		return assetScope{}, err
	}
	set := make(map[string]bool, len(allowed))
	for _, g := range allowed {
		set[g] = true
	}
	return assetScope{teams: set}, nil
}
